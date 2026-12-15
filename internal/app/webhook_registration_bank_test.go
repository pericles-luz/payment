package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

const sicoobPrefix = "/webhooks/sicoob/"

// bankCreds answers GetBankCredential per bank.
type bankCreds map[string]struct {
	cred ports.BankCredential
	err  error
}

func (b bankCreds) GetBankCredential(_ context.Context, _ string, bankID string) (ports.BankCredential, error) {
	e, ok := b[bankID]
	if !ok {
		return ports.BankCredential{}, shared.ErrNotFound
	}
	return e.cred, e.err
}

// statefulRegistrar keeps the URL registered per key, like the PSP does.
type statefulRegistrar struct {
	mu   sync.Mutex
	urls map[string]string
	puts []string
}

func (r *statefulRegistrar) RegisterWebhook(_ context.Context, _, pixKey, url string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.urls == nil {
		r.urls = map[string]string{}
	}
	r.urls[pixKey] = url
	r.puts = append(r.puts, url)
	return nil
}

func (r *statefulRegistrar) GetWebhook(_ context.Context, _, pixKey string) (ports.WebhookRegistration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.urls[pixKey]
	if !ok {
		return ports.WebhookRegistration{}, shared.ErrNotFound
	}
	return ports.WebhookRegistration{WebhookURL: u}, nil
}

func sicoobCred(key string) struct {
	cred ports.BankCredential
	err  error
} {
	return struct {
		cred ports.BankCredential
		err  error
	}{cred: ports.BankCredential{BankID: ports.BankIDSicoob, ClientID: "app", CreditorKey: key}}
}

// Um tenant só com Sicoob tem o webhook cadastrado no Sicoob, sob /webhooks/sicoob/,
// sem tocar no C6.
func TestTryRegister_SoSicoob(t *testing.T) {
	t.Parallel()
	creds := bankCreds{ports.BankIDSicoob: sicoobCred("chave-sicoob")}
	c6 := &statefulRegistrar{}
	sc := &statefulRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("S", 43)}
	logger, buf := newBufLogger()
	s := NewWebhookRegistrationService(creds, c6, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 1 || len(c6.puts) != 0 {
		t.Fatalf("mints=%d c6 puts=%v", minter.mints, c6.puts)
	}
	want := testBaseURL + sicoobPrefix + minter.ref
	if len(sc.puts) != 1 || sc.puts[0] != want {
		t.Fatalf("sicoob puts = %v, want [%s]", sc.puts, want)
	}
	if !strings.Contains(buf.String(), "registered and confirmed") {
		t.Fatalf("log = %s", buf.String())
	}
	assertNoSecretLeak(t, buf.String(), minter.ref)

	// Segunda vez: o Sicoob já tem a URL viva (sem ref store, vale o prefixo), nada muda.
	s.TryRegister(context.Background(), "t1")
	if minter.mints != 1 || len(sc.puts) != 1 {
		t.Fatalf("segunda chamada: mints=%d puts=%v", minter.mints, sc.puts)
	}
}

// Tenant com os dois bancos: UM ref, cadastrado nos dois, cada um com o seu prefixo.
// Se o Sicoob precisa de cadastro, o C6 é recadastrado junto — o ref novo revoga o
// antigo.
func TestTryRegister_DoisBancosMesmoRef(t *testing.T) {
	t.Parallel()
	creds := bankCreds{
		ports.BankIDC6:     {cred: completeCred()},
		ports.BankIDSicoob: sicoobCred("chave-sicoob"),
	}
	c6 := &statefulRegistrar{urls: map[string]string{
		completeCred().CreditorKey: testBaseURL + webhookCallbackPathPrefix + strings.Repeat("O", 43),
	}}
	sc := &statefulRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("N", 43)}
	logger, _ := newBufLogger()
	s := NewWebhookRegistrationService(creds, c6, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 1 {
		t.Fatalf("mints = %d", minter.mints)
	}
	if len(c6.puts) != 1 || c6.puts[0] != testBaseURL+webhookCallbackPathPrefix+minter.ref {
		t.Fatalf("c6 puts = %v", c6.puts)
	}
	if len(sc.puts) != 1 || sc.puts[0] != testBaseURL+sicoobPrefix+minter.ref {
		t.Fatalf("sicoob puts = %v", sc.puts)
	}
}

// Erro de cofre em QUALQUER banco aborta antes de cunhar: um ref novo revogaria o
// que o outro banco tem cadastrado, e ele não seria recadastrado.
func TestTryRegister_ErroDeCofreNoSicoobNaoCunha(t *testing.T) {
	t.Parallel()
	creds := bankCreds{
		ports.BankIDC6:     {cred: completeCred()},
		ports.BankIDSicoob: {err: errors.New("vault down")},
	}
	c6 := &statefulRegistrar{}
	sc := &statefulRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("X", 43)}
	logger, buf := newBufLogger()
	s := NewWebhookRegistrationService(creds, c6, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 0 || len(c6.puts)+len(sc.puts) != 0 {
		t.Fatalf("mints=%d c6=%v sicoob=%v", minter.mints, c6.puts, sc.puts)
	}
	if !strings.Contains(buf.String(), "credential lookup failed") || !strings.Contains(buf.String(), "bank=sicoob") {
		t.Fatalf("log = %s", buf.String())
	}
}

// Sicoob sem chave Pix ainda: nada a cadastrar, silencioso.
func TestTryRegister_SicoobSemChave(t *testing.T) {
	t.Parallel()
	creds := bankCreds{ports.BankIDSicoob: sicoobCred("")}
	sc := &statefulRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("Z", 43)}
	logger, buf := newBufLogger()
	s := NewWebhookRegistrationService(creds, &statefulRegistrar{}, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 0 || len(sc.puts) != 0 || buf.Len() != 0 {
		t.Fatalf("mints=%d puts=%v log=%s", minter.mints, sc.puts, buf.String())
	}
}

// Registrar nil (Sicoob não ligado) não acrescenta canal.
func TestWithBankPixRegistrar_NilIgnorado(t *testing.T) {
	t.Parallel()
	s := NewWebhookRegistrationService(bankCreds{}, &statefulRegistrar{}, &fakeMinter{}, testBaseURL, nil).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, nil)
	if len(s.banks) != 0 {
		t.Fatalf("banks = %v", s.banks)
	}
	var nilSvc *WebhookRegistrationService
	if nilSvc.WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, &statefulRegistrar{}) != nil {
		t.Fatal("nil receiver must stay nil")
	}
}

// failingGetRegistrar answers every GetWebhook with an error (bank down, token
// without webhook.read) but still accepts registrations.
type failingGetRegistrar struct{ statefulRegistrar }

func (f *failingGetRegistrar) GetWebhook(context.Context, string, string) (ports.WebhookRegistration, error) {
	return ports.WebhookRegistration{}, errors.New("sicoob 503")
}

// O Sicoob sem responder não segura o C6: o C6 obsoleto é recadastrado mesmo assim, e
// o Sicoob vai junto (best-effort) com o ref novo.
func TestTryRegister_FalhaDeLeituraNoSicoobNaoTravaOC6(t *testing.T) {
	t.Parallel()
	creds := bankCreds{
		ports.BankIDC6:     {cred: completeCred()},
		ports.BankIDSicoob: sicoobCred("chave-sicoob"),
	}
	c6 := &statefulRegistrar{}
	sc := &failingGetRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("F", 43)}
	logger, buf := newBufLogger()
	s := NewWebhookRegistrationService(creds, c6, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 1 || len(c6.puts) != 1 {
		t.Fatalf("o C6 devia ser cadastrado: mints=%d c6=%v", minter.mints, c6.puts)
	}
	if len(sc.puts) != 1 || sc.puts[0] != testBaseURL+sicoobPrefix+minter.ref {
		t.Fatalf("sicoob puts = %v", sc.puts)
	}
	if !strings.Contains(buf.String(), "not blocking the others") {
		t.Fatalf("log = %s", buf.String())
	}
}

// Só o Sicoob sem responder, C6 vivo: nada a fazer (não cunha às cegas).
func TestTryRegister_FalhaDeLeituraNoSicoobComC6Vivo(t *testing.T) {
	t.Parallel()
	creds := bankCreds{
		ports.BankIDC6:     {cred: completeCred()},
		ports.BankIDSicoob: sicoobCred("chave-sicoob"),
	}
	c6 := &statefulRegistrar{urls: map[string]string{
		completeCred().CreditorKey: testBaseURL + webhookCallbackPathPrefix + strings.Repeat("V", 43),
	}}
	sc := &failingGetRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("G", 43)}
	logger, _ := newBufLogger()
	s := NewWebhookRegistrationService(creds, c6, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 0 || len(c6.puts)+len(sc.puts) != 0 {
		t.Fatalf("mints=%d c6=%v sicoob=%v", minter.mints, c6.puts, sc.puts)
	}
}

// Sem o C6 ligado (registrar nil), o Sicoob continua sendo cadastrado.
func TestTryRegister_SemC6Ligado(t *testing.T) {
	t.Parallel()
	creds := bankCreds{
		ports.BankIDC6:     {cred: completeCred()},
		ports.BankIDSicoob: sicoobCred("chave-sicoob"),
	}
	sc := &statefulRegistrar{}
	minter := &fakeMinter{ref: strings.Repeat("H", 43)}
	logger, _ := newBufLogger()
	s := NewWebhookRegistrationService(creds, nil, minter, testBaseURL, logger).
		WithBankPixRegistrar(ports.BankIDSicoob, sicoobPrefix, sc)

	s.TryRegister(context.Background(), "t1")

	if minter.mints != 1 || len(sc.puts) != 1 {
		t.Fatalf("mints=%d sicoob=%v", minter.mints, sc.puts)
	}
}

func TestClassifyBankWebhookRegistration(t *testing.T) {
	t.Parallel()
	url := testBaseURL + sicoobPrefix + strings.Repeat("A", 43)
	if got := ClassifyBankWebhookRegistration(context.Background(), nil, testBaseURL, sicoobPrefix, "t1", url); got != RegistrationHealthLive {
		t.Fatalf("got %v", got)
	}
	if got := ClassifyBankWebhookRegistration(context.Background(), nil, testBaseURL, webhookCallbackPathPrefix, "t1", url); got != RegistrationHealthStale {
		t.Fatalf("prefixo de outro banco: got %v", got)
	}
}
