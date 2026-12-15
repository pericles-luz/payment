package sicoob_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/adapters/bank/sicoob"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/secret"
	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

const (
	tenantID   = "t-coop"
	clientID   = "app-do-cooperado"
	pixKeyCoop = "1d51764d-9d44-44ef-a0af-aded229a5ee4"
)

// fakeSicoob stands in for both the token endpoint and the Pix API.
type fakeSicoob struct {
	mu          sync.Mutex
	tokenForms  []url.Values
	apiRequests []*http.Request
	apiBodies   []string
	grantScope  string
	api         func(w http.ResponseWriter, r *http.Request, body string)
}

func (f *fakeSicoob) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/token" {
			form, _ := url.ParseQuery(string(body))
			f.mu.Lock()
			f.tokenForms = append(f.tokenForms, form)
			scope := f.grantScope
			f.mu.Unlock()
			if scope == "" {
				scope = form.Get("scope")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-" + form.Get("client_id"), "expires_in": 300, "scope": scope})
			return
		}
		f.mu.Lock()
		f.apiRequests = append(f.apiRequests, r)
		f.apiBodies = append(f.apiBodies, string(body))
		api := f.api
		f.mu.Unlock()
		api(w, r, string(body))
	})
}

type fixture struct {
	fake  *fakeSicoob
	prov  *sicoob.Provider
	creds *secret.Store
}

func newFixture(t *testing.T, api func(w http.ResponseWriter, r *http.Request, body string)) *fixture {
	t.Helper()
	fake := &fakeSicoob{api: api}
	srv := httptest.NewTLSServer(fake.handler())
	t.Cleanup(srv.Close)
	creds := secret.NewStore(nil)
	if err := creds.SetBankCredential(context.Background(), tenantID, ports.BankIDSicoob, clientID, ""); err != nil {
		t.Fatal(err)
	}
	if err := creds.SetCreditorKey(context.Background(), tenantID, ports.BankIDSicoob, pixKeyCoop); err != nil {
		t.Fatal(err)
	}
	prov, err := sicoob.New(sicoob.Config{
		BaseURL: srv.URL, TokenURL: srv.URL + "/token", HTTPClient: srv.Client(),
		RateLimitPerSecond: 1000, RateLimitBurst: 1000,
	}, creds)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{fake: fake, prov: prov, creds: creds}
}

func cobJSON(txid, status, original string, pagos ...string) string {
	pix := make([]map[string]string, 0, len(pagos))
	for _, v := range pagos {
		pix = append(pix, map[string]string{"valor": v})
	}
	b, _ := json.Marshal(map[string]any{
		"txid": txid, "status": status,
		"calendario":         map[string]any{"criacao": "2026-12-14T10:00:00Z", "expiracao": 3600},
		"valor":              map[string]string{"original": original},
		"location":           "pix.sicoob.com.br/qr/v2/abc",
		"brcode":             "00020101021226930014br.gov.bcb.pix",
		"pix":                pix,
		"chave":              pixKeyCoop,
		"revisao":            0,
		"solicitacaoPagador": "",
	})
	return string(b)
}

// O token é pedido SEM client_secret (o cliente se autentica pelo certificado da
// plataforma), com o client_id do cooperado e os escopos da API Pix; cada chamada
// leva o Bearer e o header client_id.
func TestCreateImmediateCharge_TokenSemSecretEHeaders(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, cobJSON(strings.TrimPrefix(r.URL.Path, "/pix/api/v2/cob/"), "ATIVA", "12.34"))
	})
	res, err := f.prov.CreateImmediateCharge(context.Background(), tenantID,
		ports.ChargeRequest{IdempotencyKey: "pedido-1", AmountCents: 1234, DebtorTaxID: "11144477735", DebtorName: "Fulano"}, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.fake.tokenForms) != 1 {
		t.Fatalf("token requests = %d", len(f.fake.tokenForms))
	}
	form := f.fake.tokenForms[0]
	if form.Get("client_id") != clientID || form.Get("grant_type") != "client_credentials" || form.Has("client_secret") {
		t.Fatalf("token form = %v", form)
	}
	if form.Get("scope") != sicoob.DefaultPixScope {
		t.Fatalf("scope = %q", form.Get("scope"))
	}
	req := f.fake.apiRequests[0]
	if req.Method != http.MethodPut || !strings.HasPrefix(req.URL.Path, "/pix/api/v2/cob/") || len(strings.TrimPrefix(req.URL.Path, "/pix/api/v2/cob/")) != 32 {
		t.Fatalf("request = %s %s", req.Method, req.URL.Path)
	}
	if req.Header.Get("Authorization") != "Bearer tok-"+clientID || req.Header.Get("client_id") != clientID {
		t.Fatalf("headers = %v", req.Header)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(f.fake.apiBodies[0]), &body)
	if body["chave"] != pixKeyCoop || body["valor"].(map[string]any)["original"] != "12.34" ||
		body["calendario"].(map[string]any)["expiracao"].(float64) != 900 ||
		body["devedor"].(map[string]any)["cpf"] != "11144477735" {
		t.Fatalf("body = %s", f.fake.apiBodies[0])
	}
	if res.Status != "ATIVA" || res.ExpectedAmountCents != 1234 || res.QRCodePayload == "" || res.QRCodeLocation == "" ||
		!res.ExpiresAt.Equal(time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("result = %+v", res)
	}
}

// A mesma intenção de negócio (chave de idempotência) cai no MESMO txid, e o token
// fica em cache entre chamadas.
func TestCreateImmediateCharge_IdempotenteETokenEmCache(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		_, _ = io.WriteString(w, cobJSON("x", "ATIVA", "1.00"))
	})
	req := ports.ChargeRequest{IdempotencyKey: "pedido-2", AmountCents: 100}
	for range 2 {
		if _, err := f.prov.CreateImmediateCharge(context.Background(), tenantID, req, 0); err != nil {
			t.Fatal(err)
		}
	}
	if f.fake.apiRequests[0].URL.Path != f.fake.apiRequests[1].URL.Path {
		t.Fatal("a mesma chave de idempotência deveria gerar o mesmo txid")
	}
	if len(f.fake.tokenForms) != 1 {
		t.Fatalf("token deveria ficar em cache: %d pedidos", len(f.fake.tokenForms))
	}
	f.prov.InvalidateToken(tenantID)
	if _, err := f.prov.CreateImmediateCharge(context.Background(), tenantID, req, 0); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.tokenForms) != 2 {
		t.Fatal("InvalidateToken deveria forçar um token novo")
	}
}

// Sem chave PIX do recebedor não há cobrança, e nada vai ao banco.
func TestCreateImmediateCharge_SemChave(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		t.Error("não deveria chamar a API")
	})
	if err := f.creds.SetBankCredential(context.Background(), "t-sem-chave", ports.BankIDSicoob, "outro-app", ""); err != nil {
		t.Fatal(err)
	}
	_, err := f.prov.CreateImmediateCharge(context.Background(), "t-sem-chave", ports.ChargeRequest{IdempotencyKey: "k", AmountCents: 100}, 0)
	if !errors.Is(err, shared.ErrValidation) {
		t.Fatalf("err = %v", err)
	}
}

// Tenant sem credencial Sicoob: não-encontrado, sem pedir token.
func TestSemCredencialSicoob(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {})
	_, err := f.prov.GetImmediateCharge(context.Background(), "t-outro", "abc")
	if !errors.Is(err, shared.ErrNotFound) || len(f.fake.tokenForms) != 0 {
		t.Fatalf("err = %v, tokens = %d", err, len(f.fake.tokenForms))
	}
}

// A leitura soma os pix recebidos: é ela que decide a liquidação.
func TestGetImmediateCharge_Recebido(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if r.Method != http.MethodGet || r.URL.Path != "/pix/api/v2/cob/tx1" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, cobJSON("tx1", "CONCLUIDA", "5.00", "5.00"))
	})
	res, err := f.prov.GetImmediateCharge(context.Background(), tenantID, "tx1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "CONCLUIDA" || !res.AmountReconciled() {
		t.Fatalf("result = %+v", res)
	}
	gen, err := f.prov.GetCharge(context.Background(), tenantID, "tx1")
	if err != nil || gen.ReceivedAmountCents != 500 || !gen.AmountReconciled() {
		t.Fatalf("generic = %+v (%v)", gen, err)
	}
}

// O WAF do Sicoob responde 200 com uma página HTML: isso não pode virar sucesso.
func TestWAFRejeicaoNaoEhSucesso(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><head><title>Request Rejected</title></head></html>")
	})
	_, err := f.prov.GetImmediateCharge(context.Background(), tenantID, "tx1")
	if !errors.Is(err, shared.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestMapeamentoDeErros(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusBadRequest:   shared.ErrValidation,
		http.StatusUnauthorized: shared.ErrUnauthorized,
		http.StatusNotFound:     shared.ErrNotFound,
		http.StatusConflict:     shared.ErrConflict,
		http.StatusBadGateway:   shared.ErrUnavailable,
	} {
		f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"type":"https://pix.bcb.gov.br/api/v2/error/CobNaoEncontrado","title":"x"}`)
		})
		if _, err := f.prov.GetImmediateCharge(context.Background(), tenantID, "tx1"); !errors.Is(err, want) {
			t.Errorf("status %d: err = %v, want %v", status, err, want)
		}
	}
}

// 429 é repetido dentro do orçamento (respeitando Retry-After).
func TestRepete429(t *testing.T) {
	var n int
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		n++
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, cobJSON("tx1", "ATIVA", "1.00"))
	})
	if _, err := f.prov.GetImmediateCharge(context.Background(), tenantID, "tx1"); err != nil || n != 2 {
		t.Fatalf("err = %v, tentativas = %d", err, n)
	}
}

func TestListImmediateCharges(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if r.URL.Query().Get("inicio") == "" || r.URL.Query().Get("paginacao.paginaAtual") != "1" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"parametros":{"paginacao":{"paginaAtual":1,"itensPorPagina":100,"quantidadeDePaginas":1,"quantidadeTotalDeItens":1}},"cobs":[`+cobJSON("tx1", "ATIVA", "2.50")+`]}`)
	})
	now := time.Now()
	list, err := f.prov.ListImmediateCharges(context.Background(), tenantID, ports.PixListFilter{Start: now.Add(-time.Hour), End: now, Page: 1})
	if err != nil || len(list.Charges) != 1 || list.Charges[0].ExpectedAmountCents != 250 || list.TotalItems != 1 {
		t.Fatalf("list = %+v (%v)", list, err)
	}
	if _, err := f.prov.ListImmediateCharges(context.Background(), tenantID, ports.PixListFilter{}); !errors.Is(err, shared.ErrValidation) {
		t.Fatalf("janela vazia: %v", err)
	}
}

func TestBankCapabilities(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {})
	caps, err := f.prov.BankCapabilities(context.Background(), tenantID)
	if err != nil || !caps.PIX || caps.Card || caps.Boleto != ports.CapabilityDenied {
		t.Fatalf("caps = %+v (%v)", caps, err)
	}
	f2 := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {})
	f2.fake.grantScope = "cob.read pix.read"
	caps, err = f2.prov.BankCapabilities(context.Background(), tenantID)
	if err != nil || caps.PIX {
		t.Fatalf("sem cob.write o PIX não é autorizado: %+v (%v)", caps, err)
	}
}

func TestNewExigeHTTPSECliente(t *testing.T) {
	creds := secret.NewStore(nil)
	if _, err := sicoob.New(sicoob.Config{BaseURL: "http://x", HTTPClient: http.DefaultClient}, creds); err == nil {
		t.Error("base http deveria ser recusada")
	}
	if _, err := sicoob.New(sicoob.Config{}, creds); err == nil {
		t.Error("sem cliente mTLS deveria ser recusado")
	}
	if _, err := sicoob.New(sicoob.Config{HTTPClient: http.DefaultClient}, nil); err == nil {
		t.Error("sem credential store deveria ser recusado")
	}
	if _, err := sicoob.New(sicoob.Config{HTTPClient: http.DefaultClient}, creds); err != nil {
		t.Errorf("defaults de produção deveriam valer: %v", err)
	}
}

func writeCert(t *testing.T, notBefore, notAfter time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "VERZ TESTE"}, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	cp, kp := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	_ = os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600)
	return cp, kp
}

func TestPlatformMTLSClient(t *testing.T) {
	now := time.Now()
	cp, kp := writeCert(t, now.Add(-time.Hour), now.Add(time.Hour))
	c, err := sicoob.PlatformMTLSClient(cp, kp, 0, nil)
	if err != nil || c == nil {
		t.Fatalf("certificado válido: %v", err)
	}
	if c.CheckRedirect == nil {
		t.Error("redirect deveria ser bloqueado")
	}
	cp2, kp2 := writeCert(t, now.Add(-2*time.Hour), now.Add(-time.Hour))
	if _, err := sicoob.PlatformMTLSClient(cp2, kp2, 0, nil); err == nil {
		t.Error("certificado vencido deveria ser recusado")
	}
	if _, err := sicoob.PlatformMTLSClient("", "", 0, nil); err == nil {
		t.Error("sem certificado deveria ser recusado")
	}
	if _, err := sicoob.PlatformMTLSClient(cp, cp, 0, nil); err == nil {
		t.Error("chave inválida deveria ser recusada")
	}
}
