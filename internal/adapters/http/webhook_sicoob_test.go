package http_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/ia-dev-sindireceita/payment/internal/adapters/bank"
	httpadapter "github.com/ia-dev-sindireceita/payment/internal/adapters/http"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/messaging/inmemory"
	persistence "github.com/ia-dev-sindireceita/payment/internal/adapters/persistence/inmemory"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/secret"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/system"
	"github.com/ia-dev-sindireceita/payment/internal/app"
	"github.com/ia-dev-sindireceita/payment/internal/platform/bankctx"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// bankSpy records which bank each reconcile was routed to.
type bankSpy struct {
	*bank.StubProvider
	mu    sync.Mutex
	banks []string
}

func (b *bankSpy) GetCharge(ctx context.Context, tenantID, txID string) (ports.ChargeResult, error) {
	b.mu.Lock()
	b.banks = append(b.banks, bankctx.FromContext(ctx))
	b.mu.Unlock()
	return b.StubProvider.GetCharge(ctx, tenantID, txID)
}

func (b *bankSpy) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.banks...)
}

type sicoobFixture struct {
	handler  http.Handler
	tenantID string
	spy      *bankSpy
}

func newSicoobFixture(t *testing.T) *sicoobFixture {
	t.Helper()
	return newSicoobFixtureOpts(t, false, false)
}

// newSicoobFixtureOpts optionally wires the bank resolver (as production does) and
// gives the tenant a Sicoob credential.
func newSicoobFixtureOpts(t *testing.T, withResolver, sicoobCred bool) *sicoobFixture {
	t.Helper()
	store := persistence.NewStore()
	creds := secret.NewStore(nil)
	spy := &bankSpy{StubProvider: bank.NewStubProvider(creds)}
	deps := app.Deps{
		Payments: store, Tenants: store, Pricing: store, Ledger: store, Processed: store,
		Bus: inmemory.NewBus(), Bank: spy, Boleto: spy.StubProvider, Credentials: creds,
		UoW: store, Clock: system.Clock{}, IDs: system.IDProvider{},
	}
	admin := app.NewAdminService(deps)
	tn, err := admin.CreateTenant(context.Background(), "Coop")
	if err != nil {
		t.Fatal(err)
	}
	creds.Set(tn.ID(), ports.BankCredential{ClientID: tenantClientID, Secret: "s"})
	if _, err := admin.SetEndpointPrice(context.Background(), tn.ID(), "pix.create", 50); err != nil {
		t.Fatal(err)
	}
	if sicoobCred {
		if err := creds.SetBankCredential(context.Background(), tn.ID(), ports.BankIDSicoob, "app-coop", ""); err != nil {
			t.Fatal(err)
		}
	}
	auth := httpadapter.NewStaticTokenAuth(map[string]string{tenantToken: tn.ID()}, nil,
		map[string]httpadapter.WebhookIdentity{webhookRef: {TenantID: tn.ID()}})
	cfg := httpadapter.Config{
		Charges: app.NewChargeService(deps), Admin: admin, Webhooks: app.NewWebhookService(deps),
		TenantAuth: auth, AdminAuth: auth, WebhookAuth: auth,
	}
	if withResolver {
		cfg.BankResolver = httpadapter.NewBankResolver([]string{ports.BankIDC6, ports.BankIDSicoob}, creds)
	}
	srv := httpadapter.NewServer(cfg)
	return &sicoobFixture{handler: srv.Router(), tenantID: tn.ID(), spy: spy}
}

func (f *sicoobFixture) seed(t *testing.T, idem string) (id, txID string) {
	t.Helper()
	rec := do(t, f.handler, http.MethodPost, "/v1/charges", tenantToken, map[string]string{"Idempotency-Key": idem},
		map[string]any{"endpoint": "pix.create", "amount_cents": 2500, "currency": "BRL"})
	var pv struct {
		ID   string `json:"id"`
		TxID string `json:"tx_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pv)
	if pv.ID == "" || pv.TxID == "" {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	return pv.ID, pv.TxID
}

func (f *sicoobFixture) status(t *testing.T, id string) string {
	t.Helper()
	rec := do(t, f.handler, http.MethodGet, "/v1/charges/"+id, tenantToken, nil, nil)
	var got struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	return got.Status
}

// A notificação BACEN do Sicoob liquida a cobrança, relendo-a NO SICOOB — nos dois
// caminhos: a URL cadastrada e a mesma com o "/pix" que o BACEN acrescenta.
func TestSicoobWebhookLiquidaRelendoNoSicoob(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"", "/pix"} {
		suffix := suffix
		t.Run("sufixo="+suffix, func(t *testing.T) {
			t.Parallel()
			f := newSicoobFixture(t)
			id, txID := f.seed(t, "k1")
			f.spy.MarkSettled(f.tenantID, txID)
			body := []byte(`{"pix":[{"endToEndId":"E7509108920261215AAAA","txid":"` + txID +
				`","valor":"25.00","chave":"chave","horario":"2026-12-15T10:00:00.000Z"}]}`)
			rec := postRaw(t, f.handler, "/webhooks/sicoob/"+webhookRef+suffix, body)
			if rec.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", rec.Code, rec.Body.String())
			}
			if got := f.status(t, id); got != "paid" {
				t.Fatalf("status = %s, quer paid", got)
			}
			seen := f.spy.seen()
			if len(seen) == 0 || seen[len(seen)-1] != ports.BankIDSicoob {
				t.Fatalf("releitura roteada para %v, quer sicoob", seen)
			}
		})
	}
}

// Várias cobranças numa notificação: cada txid é liquidado; um Pix sem txid (direto
// na chave) não tem o que conciliar e não impede o resto.
func TestSicoobWebhookVariosPix(t *testing.T) {
	t.Parallel()
	f := newSicoobFixture(t)
	id1, tx1 := f.seed(t, "k1")
	id2, tx2 := f.seed(t, "k2")
	f.spy.MarkSettled(f.tenantID, tx1)
	f.spy.MarkSettled(f.tenantID, tx2)
	body := []byte(`{"pix":[{"endToEndId":"E1","txid":"` + tx1 + `"},{"endToEndId":"E9"},` +
		`{"endToEndId":"E2","txid":"` + tx2 + `"},{"endToEndId":"E1","txid":"` + tx1 + `"}]}`)
	if rec := postRaw(t, f.handler, "/webhooks/sicoob/"+webhookRef, body); rec.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", rec.Code, rec.Body.String())
	}
	if f.status(t, id1) != "paid" || f.status(t, id2) != "paid" {
		t.Fatalf("status = %s/%s", f.status(t, id1), f.status(t, id2))
	}
}

// Só Pix sem txid: reconhecido (200), nada a liquidar — senão o Sicoob reentrega para
// sempre.
func TestSicoobWebhookSemTxid(t *testing.T) {
	t.Parallel()
	f := newSicoobFixture(t)
	rec := postRaw(t, f.handler, "/webhooks/sicoob/"+webhookRef, []byte(`{"pix":[{"endToEndId":"E9","valor":"1.00"}]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	if len(f.spy.seen()) != 0 {
		t.Fatalf("não devia reler nada: %v", f.spy.seen())
	}
}

// Cobrança ainda não paga no banco: o aviso de liquidação não confirmado é erro, para
// o Sicoob reentregar.
func TestSicoobWebhookLiquidacaoNaoConfirmadaPedeReentrega(t *testing.T) {
	t.Parallel()
	f := newSicoobFixture(t)
	id, txID := f.seed(t, "k1")
	rec := postRaw(t, f.handler, "/webhooks/sicoob/"+webhookRef, []byte(`{"pix":[{"endToEndId":"E1","txid":"`+txID+`"}]}`))
	if rec.Code/100 == 2 {
		t.Fatalf("code = %d, quer não-2xx", rec.Code)
	}
	if f.status(t, id) == "paid" {
		t.Fatal("não podia liquidar")
	}
}

func TestSicoobWebhookRejeicoes(t *testing.T) {
	t.Parallel()
	f := newSicoobFixture(t)
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"ref desconhecido", "/webhooks/sicoob/" + webhookRefUnknown, `{"pix":[{"txid":"x"}]}`, http.StatusUnauthorized},
		{"ref malformado", "/webhooks/sicoob/curto", `{"pix":[{"txid":"x"}]}`, http.StatusUnauthorized},
		{"json inválido", "/webhooks/sicoob/" + webhookRef, `{"pix":`, http.StatusBadRequest},
		{"lixo depois", "/webhooks/sicoob/" + webhookRef, `{"pix":[{"txid":"x"}]} {}`, http.StatusBadRequest},
		{"sem pix", "/webhooks/sicoob/" + webhookRef, `{"service":"PIX"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		if rec := postRaw(t, f.handler, tc.path, []byte(tc.body)); rec.Code != tc.want {
			t.Errorf("%s: code = %d, quer %d", tc.name, rec.Code, tc.want)
		}
	}
}

// Uma cobrança que o gateway não criou (feita pelo cooperado no app do Sicoob, na
// mesma chave) não trava as outras do mesmo aviso, e é reconhecida: senão o Sicoob
// reentregaria o lote até desistir.
func TestSicoobWebhookCobrancaAlheiaNaoTravaOLote(t *testing.T) {
	t.Parallel()
	f := newSicoobFixture(t)
	id, tx := f.seed(t, "k1")
	f.spy.MarkSettled(f.tenantID, tx)
	body := []byte(`{"pix":[{"endToEndId":"E0","txid":"cobrancafeitanoappdosicoob0001"},` +
		`{"endToEndId":"E1","txid":"` + tx + `"}]}`)
	rec := postRaw(t, f.handler, "/webhooks/sicoob/"+webhookRef, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := f.status(t, id); got != "paid" {
		t.Fatalf("status = %s, quer paid", got)
	}
}

// Uma falha real (liquidação ainda não visível) não impede as outras de liquidar, e o
// lote volta não-2xx para o Sicoob reentregar.
func TestSicoobWebhookFalhaNaoImpedeOsOutros(t *testing.T) {
	t.Parallel()
	f := newSicoobFixture(t)
	idLag, txLag := f.seed(t, "k1")
	idOk, txOk := f.seed(t, "k2")
	f.spy.MarkSettled(f.tenantID, txOk)
	body := []byte(`{"pix":[{"endToEndId":"E1","txid":"` + txLag + `"},{"endToEndId":"E2","txid":"` + txOk + `"}]}`)
	rec := postRaw(t, f.handler, "/webhooks/sicoob/"+webhookRef, body)
	if rec.Code/100 == 2 {
		t.Fatalf("code = %d, quer não-2xx", rec.Code)
	}
	if got := f.status(t, idOk); got != "paid" {
		t.Fatalf("a segunda cobrança devia liquidar: %s", got)
	}
	if got := f.status(t, idLag); got == "paid" {
		t.Fatal("a primeira não podia liquidar")
	}
}

// O ref é por tenant: um tenant que não recebe pelo Sicoob leva o mesmo 401 de um ref
// desconhecido; com a credencial Sicoob, passa.
func TestSicoobWebhookTenantSemSicoob(t *testing.T) {
	t.Parallel()
	semSicoob := newSicoobFixtureOpts(t, true, false)
	body := []byte(`{"pix":[{"endToEndId":"E1","txid":"qualquer"}]}`)
	if rec := postRaw(t, semSicoob.handler, "/webhooks/sicoob/"+webhookRef, body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("sem Sicoob: code = %d, quer 401", rec.Code)
	}
	if len(semSicoob.spy.seen()) != 0 {
		t.Fatal("não devia reler nada")
	}

	comSicoob := newSicoobFixtureOpts(t, true, true)
	id, tx := comSicoob.seed(t, "k1")
	comSicoob.spy.MarkSettled(comSicoob.tenantID, tx)
	if rec := postRaw(t, comSicoob.handler, "/webhooks/sicoob/"+webhookRef,
		[]byte(`{"pix":[{"endToEndId":"E1","txid":"`+tx+`"}]}`)); rec.Code != http.StatusOK {
		t.Fatalf("com Sicoob: code = %d (%s)", rec.Code, rec.Body.String())
	}
	if comSicoob.status(t, id) != "paid" {
		t.Fatal("com Sicoob: devia liquidar")
	}
}
