package sicoob

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// pixWebhookPath is the BACEN webhook-by-key resource. The Sicoob delivers each
// notification as a POST to the registered URL with "/pix" appended, as the BACEN
// contract says; the inbound router accepts both forms.
const pixWebhookPath = "/pix/api/v2/webhook"

var (
	_ ports.PixWebhookRegistrar = (*Provider)(nil)
)

type webhookBody struct {
	WebhookURL string `json:"webhookUrl"`
	Chave      string `json:"chave,omitempty"`
	Criacao    string `json:"criacao,omitempty"`
}

func (p *Provider) webhookEndpoint(pixKey string) string {
	return p.baseURL + pixWebhookPath + "/" + url.PathEscape(pixKey)
}

// RegisterWebhook PUTs the callback URL for the recebedor key. Re-running with the
// same URL replaces the registration (it is keyed by the key at the PSP).
//
// SECURITY: webhookURL carries the tenant's capability ref. It is sent to the Sicoob
// and nowhere else: never logged, never placed in an error.
func (p *Provider) RegisterWebhook(ctx context.Context, tenantID, pixKey, webhookURL string) error {
	const op = "register_webhook"
	if strings.TrimSpace(pixKey) == "" {
		return validationError(op)
	}
	u, err := url.Parse(webhookURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return validationError(op)
	}
	payload, err := json.Marshal(webhookBody{WebhookURL: webhookURL})
	if err != nil {
		return validationError(op)
	}
	req, err := p.request(ctx, tenantID, p.pixScope, op, http.MethodPut, p.webhookEndpoint(pixKey), payload)
	if err != nil {
		return err
	}
	return p.do(req, op, nil)
}

// GetWebhook reads the callback registered for the key. An unregistered key is
// shared.ErrNotFound (the Sicoob answers 404).
func (p *Provider) GetWebhook(ctx context.Context, tenantID, pixKey string) (ports.WebhookRegistration, error) {
	const op = "get_webhook"
	if strings.TrimSpace(pixKey) == "" {
		return ports.WebhookRegistration{}, validationError(op)
	}
	req, err := p.request(ctx, tenantID, p.pixScope, op, http.MethodGet, p.webhookEndpoint(pixKey), nil)
	if err != nil {
		return ports.WebhookRegistration{}, err
	}
	var out webhookBody
	if err := p.do(req, op, &out); err != nil {
		return ports.WebhookRegistration{}, err
	}
	if strings.TrimSpace(out.WebhookURL) == "" {
		// A 2xx with no URL is "nothing registered", not a registration to an empty URL.
		return ports.WebhookRegistration{}, &Error{Op: op, sentinel: shared.ErrNotFound}
	}
	reg := ports.WebhookRegistration{WebhookURL: out.WebhookURL}
	if t, err := time.Parse(time.RFC3339, out.Criacao); err == nil {
		reg.CreatedAt = t
	}
	return reg, nil
}

// DeleteWebhook removes the callback registered for the key. An absent
// registration is shared.ErrNotFound, which a caller may treat as done.
func (p *Provider) DeleteWebhook(ctx context.Context, tenantID, pixKey string) error {
	const op = "delete_webhook"
	if strings.TrimSpace(pixKey) == "" {
		return validationError(op)
	}
	req, err := p.request(ctx, tenantID, p.pixScope, op, http.MethodDelete, p.webhookEndpoint(pixKey), nil)
	if err != nil {
		return err
	}
	return p.do(req, op, nil)
}
