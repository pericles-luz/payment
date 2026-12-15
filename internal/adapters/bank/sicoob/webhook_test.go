package sicoob_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
)

const callbackURL = "https://payment.example/webhooks/sicoob/REF"

// O cadastro é o PUT do BACEN por chave, com a URL no corpo; a releitura devolve a
// URL cadastrada.
func TestRegisterAndGetWebhook(t *testing.T) {
	registered := ""
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if r.URL.Path != "/pix/api/v2/webhook/"+pixKeyCoop {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("client_id") != clientID || r.Header.Get("Authorization") != "Bearer tok-"+clientID {
			t.Errorf("headers = %v", r.Header)
		}
		switch r.Method {
		case http.MethodPut:
			var in map[string]string
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				t.Errorf("body: %v", err)
			}
			registered = in["webhookUrl"]
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			if registered == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"type":"https://pix.bcb.gov.br/api/v2/error/WebhookNaoEncontrado","status":404}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"webhookUrl": registered, "chave": pixKeyCoop, "criacao": "2026-12-15T10:00:00Z"})
		case http.MethodDelete:
			registered = ""
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()
	if _, err := f.prov.GetWebhook(ctx, tenantID, pixKeyCoop); !errors.Is(err, shared.ErrNotFound) {
		t.Fatalf("antes do cadastro: err = %v, quer ErrNotFound", err)
	}
	if err := f.prov.RegisterWebhook(ctx, tenantID, pixKeyCoop, callbackURL); err != nil {
		t.Fatal(err)
	}
	reg, err := f.prov.GetWebhook(ctx, tenantID, pixKeyCoop)
	if err != nil || reg.WebhookURL != callbackURL || reg.CreatedAt.IsZero() {
		t.Fatalf("GetWebhook = %+v (%v)", reg, err)
	}
	if err := f.prov.DeleteWebhook(ctx, tenantID, pixKeyCoop); err != nil {
		t.Fatal(err)
	}
	if _, err := f.prov.GetWebhook(ctx, tenantID, pixKeyCoop); !errors.Is(err, shared.ErrNotFound) {
		t.Fatalf("depois de remover: err = %v", err)
	}
}

// URL sem https ou chave vazia não saem do processo.
func TestRegisterWebhook_Validacao(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		t.Errorf("não devia chamar o Sicoob: %s %s", r.Method, r.URL.Path)
	})
	ctx := context.Background()
	for _, tc := range []struct{ key, url string }{
		{pixKeyCoop, "http://payment.example/webhooks/sicoob/REF"},
		{pixKeyCoop, "::"},
		{"", callbackURL},
	} {
		if err := f.prov.RegisterWebhook(ctx, tenantID, tc.key, tc.url); !errors.Is(err, shared.ErrValidation) {
			t.Errorf("RegisterWebhook(%q, %q) = %v, quer ErrValidation", tc.key, tc.url, err)
		}
	}
	if _, err := f.prov.GetWebhook(ctx, tenantID, " "); !errors.Is(err, shared.ErrValidation) {
		t.Errorf("GetWebhook sem chave = %v", err)
	}
	if err := f.prov.DeleteWebhook(ctx, tenantID, ""); !errors.Is(err, shared.ErrValidation) {
		t.Errorf("DeleteWebhook sem chave = %v", err)
	}
}

// Um 2xx sem URL é "nada cadastrado".
func TestGetWebhook_SemURL(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request, body string) {
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := f.prov.GetWebhook(context.Background(), tenantID, pixKeyCoop); !errors.Is(err, shared.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}
