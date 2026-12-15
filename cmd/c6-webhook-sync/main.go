// Command c6-webhook-sync converges ALL of a tenant's C6 notification channels onto a
// SINGLE live callback ref, in one pass.
//
// Why it exists. A tenant's callback URL is /webhooks/c6/{ref}, and one ref serves every
// channel — the PSP routes by the service discriminator in the notification body, not by
// the URL. But the ref store keeps only sha256(ref): the plaintext is unrecoverable after
// mint, so whoever registers must be the one who minted. The in-flow path (SIN-69560)
// mints and registers the immediate-PIX channel ONLY, which leaves the recurrence and
// proprietary channels pointing at whatever ref was current when they were last written —
// and a later mint supersedes that ref, silently killing them. This command closes that
// gap operationally: mint once, register every channel with that same ref, confirm each.
//
// It deliberately registers the PIX channel too, even when already registered. That keeps
// the API's in-flow gate satisfied (it sees an ACTIVE ref of this tenant) so the reconcile
// sweep does not immediately mint a competing ref and strand the other channels again.
//
// It runs on the receiver VPS, as the payment user, with the service environment sourced:
// the mTLS client certificate never leaves that host (threat C1), and the credential plus
// the PIX creditor key are read from the SAME durable vault the API charges with.
//
// Secrets: the ref and the full callback URL are NEVER printed — only which channel was
// registered and confirmed, plus a masked PIX key.
//
//	c6-webhook-sync <tenantID> [--dry-run]
package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/ia-dev-sindireceita/payment/internal/adapters/bank/c6"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/bank/sicoob"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/secret"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/system"
	"github.com/ia-dev-sindireceita/payment/internal/app"
	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/platform/config"
	"github.com/ia-dev-sindireceita/payment/internal/platform/persistence"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

const callbackPathPrefix = "/webhooks/c6/"

// sicoobCallbackPathPrefix is the Sicoob inbound prefix (cmd/api mounts the same).
const sicoobCallbackPathPrefix = "/webhooks/sicoob/"

// defaultCallbackBaseURL mirrors cmd/api and cmd/register-webhook; overridable with
// PAYMENT_WEBHOOK_BASE_URL so staging and production agree with the running service.
const defaultCallbackBaseURL = "https://payment.lmhost.com.br"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "\nc6-webhook-sync: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: c6-webhook-sync <tenantID> [--dry-run]")
	}
	tenantID := strings.TrimSpace(os.Args[1])
	dryRun := len(os.Args) > 2 && os.Args[2] == "--dry-run"

	cfg := config.FromEnv()
	if cfg.C6.BaseURL == "" || cfg.C6.TokenURL == "" {
		return errors.New("PAYMENT_C6_BASE_URL and PAYMENT_C6_TOKEN_URL are required (refusing to run against the stub)")
	}
	if cfg.BankVaultKey == "" {
		return errors.New("PAYMENT_BANK_VAULT_KEY is required: the credential, the PIX key and the ref store all live in the durable vault")
	}

	ctx := context.Background()
	key, err := hex.DecodeString(cfg.BankVaultKey)
	if err != nil {
		return errors.New("PAYMENT_BANK_VAULT_KEY is not valid hex")
	}
	cipher, err := secret.NewCipher(key)
	if err != nil {
		return fmt.Errorf("PAYMENT_BANK_VAULT_KEY invalid: %w", err)
	}
	db, err := persistence.Open(ctx, cfg.DBDSN, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()

	clock := system.Clock{}
	credVault := db.CredentialVault(cipher, clock)
	certVault := db.CertificateVault(cipher, clock)
	refStore := db.WebhookRefStore(clock)

	cred, err := credVault.GetBankCredential(ctx, tenantID, ports.BankIDC6)
	if err != nil {
		return fmt.Errorf("resolve credential from vault: %w", err)
	}
	chave := strings.TrimSpace(cred.CreditorKey)
	fmt.Printf("tenant       : %s\n", tenantID)
	fmt.Printf("client_id    : %s\n", cred.ClientID)
	fmt.Printf("chave PIX    : %s\n", maskKey(chave))

	// The live transport picks the tenant's certificate per request via an unexported
	// context key; from outside the adapter package we bind it directly instead, so the
	// handshake presents the same identity the API uses for this tenant.
	httpc, err := c6.MTLSHTTPClient(cfg.C6.ClientCertPath, cfg.C6.ClientKeyPath, cfg.C6.Timeout)
	if err != nil {
		return fmt.Errorf("build mTLS client: %w", err)
	}
	if tenantCert, cerr := certVault.LoadTLSCertificate(ctx, tenantID, ports.BankIDC6); cerr == nil {
		httpc.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{*tenantCert}
		fmt.Println("cert mTLS    : do cofre (por-tenant)")
	} else {
		fmt.Printf("cert mTLS    : do arquivo §8 (tenant sem cert no cofre: %v)\n", cerr)
	}

	provider, err := c6.New(c6.Config{
		BaseURL:    cfg.C6.BaseURL,
		TokenURL:   cfg.C6.TokenURL,
		Scope:      cfg.C6.Scope,
		Timeout:    cfg.C6.Timeout,
		HTTPClient: httpc,
	}, credVault)
	if err != nil {
		return fmt.Errorf("build C6 provider: %w", err)
	}

	base := strings.TrimRight(strings.TrimSpace(os.Getenv("PAYMENT_WEBHOOK_BASE_URL")), "/")
	if base == "" {
		base = defaultCallbackBaseURL
	}

	// The ref store keeps ONE active ref per tenant: the mint below revokes the ref the
	// tenant's Sicoob webhook carries. So a tenant that also receives by Sicoob has its
	// Sicoob callback re-registered here too — and without the Sicoob configured, the
	// tool refuses to mint rather than silently cut that bank off.
	sicoobKey, sicoobProv, err := sicoobChannel(ctx, cfg.Sicoob, credVault, tenantID)
	if err != nil {
		return err
	}
	if sicoobKey != "" {
		fmt.Printf("chave Sicoob : %s (recadastrada junto)\n", maskKey(sicoobKey))
	}

	if dryRun {
		fmt.Println("\n-- dry-run: nada sera mintado nem registrado --")
		reportCurrent(ctx, provider, refStore, base, tenantID, chave)
		if sicoobKey != "" {
			reg, gerr := sicoobProv.GetWebhook(ctx, tenantID, sicoobKey)
			switch {
			case errors.Is(gerr, shared.ErrNotFound):
				fmt.Printf("  %-38s %s\n", "Sicoob PIX", app.RegistrationHealthAbsent)
			case gerr != nil:
				fmt.Printf("  %-38s erro: %v\n", "Sicoob PIX", gerr)
			default:
				fmt.Printf("  %-38s %s\n", "Sicoob PIX",
					app.ClassifyBankWebhookRegistration(ctx, refStore, base, sicoobCallbackPathPrefix, tenantID, reg.WebhookURL))
			}
		}
		return nil
	}

	// ONE mint for every channel. Minting supersedes this tenant's previous active ref,
	// so the channels must all be re-registered below — which is exactly the point.
	ref, err := app.NewWebhookRefMintService(refStore).MintWebhookRef(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("mint webhook ref: %w", err)
	}
	callback := base + callbackPathPrefix + ref
	fmt.Printf("\nref mintada  : (nao exibida) — callback sob %s%s\n", base, callbackPathPrefix)

	type channel struct {
		name     string
		register func() error
		confirm  func() (ports.WebhookRegistration, error)
		skip     string
		callback string // empty = the C6 callback
	}
	channels := []channel{
		{
			name:     "PIX imediato (liquidacao)",
			register: func() error { return provider.RegisterWebhook(ctx, tenantID, chave, callback) },
			confirm:  func() (ports.WebhookRegistration, error) { return provider.GetWebhook(ctx, tenantID, chave) },
			skip:     skipIfNoKey(chave),
		},
		{
			name:     "recorrencia: mandato (webhookrec)",
			register: func() error { return provider.RegisterRecWebhook(ctx, tenantID, callback) },
			confirm:  func() (ports.WebhookRegistration, error) { return provider.GetRecWebhook(ctx, tenantID) },
		},
		{
			name:     "recorrencia: cobranca (webhookcobr)",
			register: func() error { return provider.RegisterCobRWebhook(ctx, tenantID, callback) },
			confirm:  func() (ports.WebhookRegistration, error) { return provider.GetCobRWebhook(ctx, tenantID) },
		},
		{
			name:     "checkout (superficie propria)",
			register: func() error { return provider.RegisterServiceWebhook(ctx, tenantID, c6.ServiceCheckout, callback) },
			confirm: func() (ports.WebhookRegistration, error) {
				return provider.GetServiceWebhook(ctx, tenantID, c6.ServiceCheckout)
			},
		},
		// Os dois canais de boleto. Precisam estar AQUI e nao so no cmd/api: a varredura de
		// renovacao esta desligada, entao esta ferramenta e a unica coisa que converge um
		// tenant que ja existe. Deixar a lista fora de passo com a do cmd/api significa um
		// tenant convergido "com sucesso" e ainda sem receber aviso de boleto pago.
		{
			name:     "boleto (superficie propria)",
			register: func() error { return provider.RegisterServiceWebhook(ctx, tenantID, c6.ServiceBankSlip, callback) },
			confirm: func() (ports.WebhookRegistration, error) {
				return provider.GetServiceWebhook(ctx, tenantID, c6.ServiceBankSlip)
			},
		},
		{
			name:     "bolepix (superficie propria)",
			register: func() error { return provider.RegisterServiceWebhook(ctx, tenantID, c6.ServiceBankSlipPix, callback) },
			confirm: func() (ports.WebhookRegistration, error) {
				return provider.GetServiceWebhook(ctx, tenantID, c6.ServiceBankSlipPix)
			},
		},
	}

	if sicoobKey != "" {
		sicoobCallback := base + sicoobCallbackPathPrefix + ref
		channels = append(channels, channel{
			name:     "Sicoob PIX (liquidacao)",
			register: func() error { return sicoobProv.RegisterWebhook(ctx, tenantID, sicoobKey, sicoobCallback) },
			confirm:  func() (ports.WebhookRegistration, error) { return sicoobProv.GetWebhook(ctx, tenantID, sicoobKey) },
			callback: sicoobCallback,
		})
	}

	var failures int
	for _, ch := range channels {
		if ch.skip != "" {
			fmt.Printf("  [PULADO ] %-38s %s\n", ch.name, ch.skip)
			continue
		}
		if err := ch.register(); err != nil {
			fmt.Printf("  [FALHOU ] %-38s registrar: %v\n", ch.name, err)
			failures++
			continue
		}
		want := callback
		if ch.callback != "" {
			want = ch.callback
		}
		got, err := ch.confirm()
		switch {
		case err != nil:
			fmt.Printf("  [PARCIAL] %-38s registrado, confirmacao falhou: %v\n", ch.name, err)
			failures++
		case got.WebhookURL != want:
			// Never print either URL: both embed the secret ref.
			fmt.Printf("  [DIVERGE] %-38s PSP guarda URL diferente da enviada\n", ch.name)
			failures++
		default:
			fmt.Printf("  [OK     ] %-38s registrado e confirmado\n", ch.name)
		}
	}
	if failures > 0 {
		// Spell out the state this leaves behind. The mint already revoked the tenant's
		// previous ref, so a channel this run did not re-register is not "unchanged" — it is
		// DEAD, and it was working a moment ago. Reporting only a failure count invites the
		// reading that nothing happened.
		fmt.Printf("\nATENCAO: %d de %d canais falharam, e a ref anterior JA foi revogada pelo mint.\n", failures, len(channels))
		fmt.Println("Os canais que nao confirmaram estao OBSOLETOS agora: avisos por eles levam 401.")
		fmt.Println("Rode de novo (o comando e reexecutavel) e confira com --dry-run que todos estao 'viva'.")
		return fmt.Errorf("%d de %d canais falharam", failures, len(channels))
	}
	fmt.Println("\ntodos os canais convergidos para a mesma ref viva")
	return nil
}

// reportCurrent prints what the PSP holds today, without printing any URL.
//
// It reports REACHABILITY, not mere presence, and the difference is the whole point. A
// channel can hold a URL whose ref has been revoked — which happens to every channel the
// moment a mint supersedes the tenant's ref, and stays that way for any channel a
// half-finished sync never got to re-register. Reporting that as "registrado" told an
// operator the channel worked while callbacks through it were being answered 401, so a sync
// that died midway looked identical to one that succeeded. Measured on 15/09/2026: a run
// interrupted after the first channel left five channels dead and this report called all six
// registered.
//
// The verdict comes from app.ClassifyWebhookRegistration — the same function the in-flow
// idempotency gate uses — so the tool and the service can never disagree about what
// "reachable" means.
func reportCurrent(ctx context.Context, p *c6.Provider, refs app.WebhookRefLookup, baseURL, tenantID, chave string) {
	var stale, unknown int
	show := func(name string, get func() (ports.WebhookRegistration, error)) {
		reg, err := get()
		switch {
		case errors.Is(err, shared.ErrNotFound):
			fmt.Printf("  %-38s %s\n", name, app.RegistrationHealthAbsent)
		case err != nil:
			fmt.Printf("  %-38s erro: %v\n", name, err)
			unknown++
		default:
			health := app.ClassifyWebhookRegistration(ctx, refs, baseURL, tenantID, reg.WebhookURL)
			fmt.Printf("  %-38s %s\n", name, health)
			switch health {
			case app.RegistrationHealthStale:
				stale++
			case app.RegistrationHealthUnknown:
				unknown++
			}
		}
	}
	// Printed after every channel, because a single "obsoleta" buried in a six-line list is
	// exactly what gets skimmed past.
	defer func() {
		switch {
		case stale > 0:
			fmt.Printf("\n  ATENCAO: %d canal(is) OBSOLETO(s) — o C6 tem uma URL cuja ref nao autentica mais.\n", stale)
			fmt.Println("  Avisos por esses canais levam 401. Rode este comando sem --dry-run para reconvergir.")
		case unknown > 0:
			fmt.Printf("\n  ATENCAO: %d canal(is) INDETERMINADO(s) — o cofre de refs nao respondeu.\n", unknown)
			fmt.Println("  Nao conclua nada: reconverger no escuro pode trocar a ref sem necessidade.")
		}
	}()
	if chave != "" {
		show("PIX imediato", func() (ports.WebhookRegistration, error) { return p.GetWebhook(ctx, tenantID, chave) })
	}
	show("recorrencia: mandato", func() (ports.WebhookRegistration, error) { return p.GetRecWebhook(ctx, tenantID) })
	show("recorrencia: cobranca", func() (ports.WebhookRegistration, error) { return p.GetCobRWebhook(ctx, tenantID) })
	show("checkout", func() (ports.WebhookRegistration, error) {
		return p.GetServiceWebhook(ctx, tenantID, c6.ServiceCheckout)
	})
	show("boleto", func() (ports.WebhookRegistration, error) {
		return p.GetServiceWebhook(ctx, tenantID, c6.ServiceBankSlip)
	})
	show("bolepix", func() (ports.WebhookRegistration, error) {
		return p.GetServiceWebhook(ctx, tenantID, c6.ServiceBankSlipPix)
	})
}

func skipIfNoKey(chave string) string {
	if chave == "" {
		return "tenant sem chave PIX do recebedor"
	}
	return ""
}

// maskKey renders the PIX key without exposing the full fund-routing value.
func maskKey(k string) string {
	if len(k) <= 4 {
		return "****"
	}
	return k[:1] + "***" + k[len(k)-1:]
}

// sicoobChannel returns the tenant's Sicoob creditor key and a Sicoob provider when
// the tenant receives PIX by Sicoob. ("", nil, nil) when it does not. It refuses
// (error) when the tenant has a Sicoob key but the Sicoob is not configured: minting
// without re-registering it would leave the Sicoob holding a revoked ref.
func sicoobChannel(ctx context.Context, cfg config.SicoobConfig, creds ports.CredentialStore, tenantID string) (string, *sicoob.Provider, error) {
	cred, err := creds.GetBankCredential(ctx, tenantID, ports.BankIDSicoob)
	if errors.Is(err, shared.ErrNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("resolve Sicoob credential from vault: %w", err)
	}
	key := strings.TrimSpace(cred.CreditorKey)
	if key == "" {
		return "", nil, nil
	}
	if !cfg.Enabled() {
		return "", nil, errors.New("o tenant recebe PIX pelo Sicoob, mas PAYMENT_SICOOB_CLIENT_CERT/KEY nao estao configurados: " +
			"o mint revogaria a ref do webhook Sicoob sem recadastra-lo. Configure o Sicoob e rode de novo")
	}
	httpc, err := sicoob.PlatformMTLSClient(cfg.ClientCertPath, cfg.ClientKeyPath, cfg.Timeout, nil)
	if err != nil {
		return "", nil, fmt.Errorf("build Sicoob mTLS client: %w", err)
	}
	p, err := sicoob.New(sicoob.Config{
		BaseURL: cfg.BaseURL, TokenURL: cfg.TokenURL, PixScope: cfg.PixScope,
		HTTPClient: httpc, Timeout: cfg.Timeout,
		RateLimitPerSecond: cfg.RateLimitRPS, RateLimitBurst: cfg.RateLimitBurst, MaxRetries: cfg.MaxRetries,
	}, creds)
	if err != nil {
		return "", nil, fmt.Errorf("build Sicoob provider: %w", err)
	}
	return key, p, nil
}
