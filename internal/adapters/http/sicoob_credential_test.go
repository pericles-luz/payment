package http_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// No Sicoob a credencial do cooperado é só o client_id: o cliente OAuth2 se
// autentica com o certificado da PLATAFORMA (mTLS), então não há secret nem
// certificado por empresa. A empresa-cliente faz o próprio onboarding pela mesma
// rota de autosserviço do C6.
func TestSelfServeSicoobCredentialSemSecret(t *testing.T) {
	t.Parallel()
	f := newPixKeyFixture(t, true)

	rec := do(t, f.handler, http.MethodPut, "/v1/bank-credential", f.tokenA, nil,
		map[string]any{"bank": "sicoob", "client_id": "app-do-cooperado"})
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	cred, err := f.creds.GetBankCredential(context.Background(), f.tenantA, ports.BankIDSicoob)
	if err != nil || cred.ClientID != "app-do-cooperado" || cred.Secret != "" {
		t.Fatalf("credencial sicoob = %+v (%v)", cred, err)
	}
	// A credencial C6 semeada pelo fixture continua intacta.
	if c6, err := f.creds.GetBankCredential(context.Background(), f.tenantA, ports.BankIDC6); err != nil || c6.ClientID != "cid-a" {
		t.Fatalf("credencial c6 mexida: %+v (%v)", c6, err)
	}
}

// Um secret enviado para o Sicoob seria uma cópia sem uso de algo que o operador
// acredita estar valendo: recusa, sem eco do valor.
func TestSelfServeSicoobCredentialRecusaSecret(t *testing.T) {
	t.Parallel()
	f := newPixKeyFixture(t, true)

	rec := do(t, f.handler, http.MethodPut, "/v1/bank-credential", f.tokenA, nil,
		map[string]any{"bank": "sicoob", "client_id": "app", "secret": "nao-deveria-vir"})
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("want 4xx, got %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "nao-deveria-vir") {
		t.Fatalf("a resposta ecoou o secret: %s", rec.Body.String())
	}
	if _, err := f.creds.GetBankCredential(context.Background(), f.tenantA, ports.BankIDSicoob); err == nil {
		t.Fatal("credencial sicoob gravada apesar do secret recusado")
	}
}

// O C6 continua exigindo secret.
func TestSelfServeC6CredentialAindaExigeSecret(t *testing.T) {
	t.Parallel()
	f := newPixKeyFixture(t, true)

	rec := do(t, f.handler, http.MethodPut, "/v1/bank-credential", f.tokenA, nil,
		map[string]any{"bank": "c6", "client_id": "outro"})
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("want 4xx, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// O Sicoob usa o certificado da plataforma: upload de certificado por empresa é recusado.
func TestSelfServeSicoobRecusaCertificado(t *testing.T) {
	t.Parallel()
	f := newPixKeyFixture(t, true)

	rec := do(t, f.handler, http.MethodPut, "/v1/bank-certificate", f.tokenA, nil,
		map[string]any{"bank": "sicoob", "cert_pem": "x", "key_pem": "y"})
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("want 4xx, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// A chave PIX vai para a credencial do banco pedido; sem `bank`, continua no C6.
func TestSelfServePixKeyPorBanco(t *testing.T) {
	t.Parallel()
	f := newPixKeyFixture(t, true)
	ctx := context.Background()

	if rec := do(t, f.handler, http.MethodPut, "/v1/bank-credential", f.tokenA, nil,
		map[string]any{"bank": "sicoob", "client_id": "app-do-cooperado"}); rec.Code != http.StatusOK {
		t.Fatalf("credencial sicoob: %d (%s)", rec.Code, rec.Body.String())
	}
	const chaveSicoob = "1d51764d-9d44-44ef-a0af-aded229a5ee4"
	if rec := do(t, f.handler, http.MethodPut, pixKeyPath, f.tokenA, nil,
		map[string]any{"bank": "sicoob", "creditor_key": chaveSicoob}); rec.Code != http.StatusOK {
		t.Fatalf("chave sicoob: %d (%s)", rec.Code, rec.Body.String())
	}
	sicoob, _ := f.creds.GetBankCredential(ctx, f.tenantA, ports.BankIDSicoob)
	c6, _ := f.creds.GetBankCredential(ctx, f.tenantA, ports.BankIDC6)
	if sicoob.CreditorKey != chaveSicoob || c6.CreditorKey != "" {
		t.Fatalf("chave no banco errado: sicoob=%q c6=%q", sicoob.CreditorKey, c6.CreditorKey)
	}

	if rec := do(t, f.handler, http.MethodPut, pixKeyPath, f.tokenA, nil,
		map[string]any{"bank": "nubank", "creditor_key": chaveSicoob}); rec.Code != http.StatusBadRequest {
		t.Fatalf("banco desconhecido: want 400, got %d", rec.Code)
	}
}

// Sem credencial Sicoob não há onde gravar a chave: não-encontrado, como no C6.
func TestSelfServePixKeySicoobSemCredencial(t *testing.T) {
	t.Parallel()
	f := newPixKeyFixture(t, true)

	rec := do(t, f.handler, http.MethodPut, pixKeyPath, f.tokenA, nil,
		map[string]any{"bank": "sicoob", "creditor_key": "1d51764d-9d44-44ef-a0af-aded229a5ee4"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// No console, o banco Sicoob não pede secret nem mostra o cartão de certificado, e
// a chave PIX é gravada na credencial dele.
func TestConsoleSicoobBankDetail(t *testing.T) {
	t.Parallel()
	f := newCreditorFixture(t)
	csrf := csrfToken(t, f.handler, adminToken)

	rec := consoleGet(t, f.handler, "/console/tenants/t1/banks/sicoob", adminToken)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Sicoob") || !strings.Contains(body, "Client ID") {
		t.Fatalf("detalhe sicoob = %d: %s", rec.Code, body)
	}
	if strings.Contains(body, `name="secret"`) || strings.Contains(body, `id="cert-card"`) {
		t.Fatalf("sicoob não deveria pedir secret nem certificado: %s", body)
	}

	rec = consolePost(t, f.handler, "/console/tenants/t1/banks/sicoob/credential", adminToken,
		url.Values{"client_id": {"app-do-cooperado"}}, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("credencial sicoob = %d: %s", rec.Code, rec.Body.String())
	}

	rec = consolePost(t, f.handler, "/console/tenants/t1/creditor-key", adminToken,
		url.Values{"bank": {"sicoob"}, "creditor_key": {"1d51764d-9d44-44ef-a0af-aded229a5ee4"}}, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("chave sicoob = %d: %s", rec.Code, rec.Body.String())
	}
	sicoob, err := f.creds.GetBankCredential(context.Background(), "t1", ports.BankIDSicoob)
	if err != nil || sicoob.ClientID != "app-do-cooperado" || sicoob.CreditorKey != "1d51764d-9d44-44ef-a0af-aded229a5ee4" {
		t.Fatalf("credencial sicoob = %+v (%v)", sicoob, err)
	}
	if c6, _ := f.creds.GetBankCredential(context.Background(), "t1", ports.BankIDC6); c6.CreditorKey != "" {
		t.Fatalf("chave caiu no c6: %q", c6.CreditorKey)
	}
}
