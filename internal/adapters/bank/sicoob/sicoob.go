// Package sicoob is the Sicoob bank adapter.
//
// O modelo de credencial do Sicoob é diferente do C6, e é isso que molda o pacote:
//
//   - O cooperado (a empresa-cliente) cria no Portal Developers uma aplicação vinculada
//     à empresa parceira (a Verz, software house homologada) e nos passa só o
//     client_id. Não há client_secret.
//   - O cliente OAuth2 se autentica por mTLS com o certificado da PLATAFORMA (o e-CNPJ
//     da Verz), o mesmo para todos os cooperados. Por isso o transporte é um único
//     *http.Client com o certificado da Verz, e não um por tenant.
//   - Os escopos são pedidos no POST de token, por API. Cada chamada leva o Bearer E
//     o header client_id.
//   - O WAF do Sicoob às vezes responde 200 com uma página HTML ("Request Rejected").
//     Um 2xx que não é JSON é tratado como indisponibilidade, nunca como sucesso.
package sicoob

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

const (
	maxResponseBytes = 1 << 20 // 1 MiB
	defaultTimeout   = 15 * time.Second

	// DefaultBaseURL e DefaultTokenURL são os endereços de produção. O Sicoob não
	// tem ambiente de homologação com mTLS: o sandbox é só de mocks, com token fixo.
	DefaultBaseURL  = "https://api.sicoob.com.br"
	DefaultTokenURL = "https://auth.sicoob.com.br/auth/realms/cooperado/protocol/openid-connect/token"

	// DefaultPixScope são os escopos da API Pix Recebimentos (BACEN API Pix v2).
	DefaultPixScope = "cob.read cob.write cobv.read cobv.write pix.read pix.write webhook.read webhook.write"
)

// Config configures the adapter.
type Config struct {
	// BaseURL is the API host (production: DefaultBaseURL). Must be https.
	BaseURL string
	// TokenURL is the OAuth2 token endpoint. Must be https.
	TokenURL string
	// PixScope is the scope set requested for the Pix Recebimentos API.
	PixScope string
	// HTTPClient carries the platform mTLS certificate. Required in production
	// (PlatformMTLSClient); tests inject an httptest TLS client.
	HTTPClient *http.Client
	Timeout    time.Duration
	Now        func() time.Time
	// RateLimitPerSecond / RateLimitBurst throttle outbound calls. The Sicoob limit
	// for Pix is 5 req/s per application; the default stays under it.
	RateLimitPerSecond float64
	RateLimitBurst     int
	// MaxRetries bounds retries of 429/503 (0 = default, negative = none).
	MaxRetries int
}

// Provider is the Sicoob adapter. It is safe for concurrent use.
type Provider struct {
	baseURL    string
	pixScope   string
	httpc      *http.Client
	tokens     *tokenManager
	creds      ports.CredentialStore
	now        func() time.Time
	limiter    *tokenBucket
	maxRetries int
	sleep      sleepFunc
}

var (
	_ ports.BankProvider          = (*Provider)(nil)
	_ ports.CredentialInvalidator = (*Provider)(nil)
)

// New builds the adapter. Both URLs must be https and the credential store is
// required (it holds each cooperado's client_id).
func New(cfg Config, creds ports.CredentialStore) (*Provider, error) {
	if creds == nil {
		return nil, fmt.Errorf("sicoob: credential store is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = DefaultTokenURL
	}
	if err := requireHTTPS("base_url", cfg.BaseURL); err != nil {
		return nil, err
	}
	if err := requireHTTPS("token_url", cfg.TokenURL); err != nil {
		return nil, err
	}
	if cfg.HTTPClient == nil {
		return nil, fmt.Errorf("sicoob: http client with the platform mTLS certificate is required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	pixScope := strings.TrimSpace(cfg.PixScope)
	if pixScope == "" {
		pixScope = DefaultPixScope
	}
	rate := cfg.RateLimitPerSecond
	if rate <= 0 {
		rate = defaultRatePerSecond
	}
	burst := cfg.RateLimitBurst
	if burst <= 0 {
		burst = defaultBurst
	}
	maxRetries := cfg.MaxRetries
	switch {
	case maxRetries == 0:
		maxRetries = defaultMaxRetries
	case maxRetries < 0:
		maxRetries = 0
	}
	return &Provider{
		baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
		pixScope: pixScope,
		httpc:    cfg.HTTPClient,
		tokens:   newTokenManager(creds, cfg.TokenURL, cfg.HTTPClient, now),
		creds:    creds,
		now:      now,
		limiter: &tokenBucket{
			tokens: float64(burst), capacity: float64(burst), refillPerSec: rate, now: now,
		},
		maxRetries: maxRetries,
		sleep:      realSleep,
	}, nil
}

// InvalidateToken drops the tenant's cached tokens (every scope), so a credential
// rotation takes effect on the next call (ADR-0003).
func (p *Provider) InvalidateToken(tenantID string) { p.tokens.invalidate(tenantID) }

func requireHTTPS(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("sicoob: %s is not a valid URL", field)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("sicoob: %s must be https (got %q)", field, u.Scheme)
	}
	return nil
}

// request builds an authenticated JSON request: Bearer for scope + client_id header.
func (p *Provider) request(ctx context.Context, tenantID, scope, op, method, endpoint string, body []byte) (*http.Request, error) {
	tok, err := p.tokens.token(ctx, tenantID, scope)
	if err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return nil, transportError(op)
	}
	req.Header.Set("Authorization", "Bearer "+tok.accessToken)
	req.Header.Set("client_id", tok.clientID)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// do sends req (rate-limited, retrying 429/503 within the budget) and decodes a 2xx
// JSON body into dst. A 2xx that is not JSON — the WAF's HTML rejection page — is an
// unavailability, never a success.
func (p *Provider) do(req *http.Request, op string, dst any) error {
	ctx := req.Context()
	for attempt := 0; ; attempt++ {
		if attempt > 0 && req.GetBody != nil {
			b, err := req.GetBody()
			if err != nil {
				return transportError(op)
			}
			req.Body = b
		}
		if err := p.limiter.wait(ctx, p.sleep); err != nil {
			return transportError(op)
		}
		resp, err := p.httpc.Do(req)
		if err != nil {
			return transportError(op)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		status := resp.StatusCode
		retryAfter, hasRetryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), p.now())
		_ = resp.Body.Close()

		if status/100 == 2 {
			if dst == nil {
				return nil
			}
			if err := json.Unmarshal(body, dst); err != nil {
				return &Error{Op: op, StatusCode: status, detail: "resposta 2xx não é JSON (rejeição do WAF?)", sentinel: shared.ErrUnavailable}
			}
			return nil
		}
		if isRetryableStatus(status) && attempt < p.maxRetries {
			if err := p.sleep(ctx, retryDelay(attempt, retryAfter, hasRetryAfter)); err != nil {
				return transportError(op)
			}
			continue
		}
		return mapError(op, status, body)
	}
}

// platformTLSConfig is the TLS floor for every Sicoob connection.
func platformTLSConfig(certs []tls.Certificate) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: certs}
}
