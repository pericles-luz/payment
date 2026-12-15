package sicoob

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

const (
	refreshSkew      = 30 * time.Second
	fallbackTokenTTL = 60 * time.Second
	tokenMaxRetries  = 2
)

// cachedToken is a bearer minted for one (tenant, scope). clientID travels with it
// because every API call repeats it in the client_id header.
type cachedToken struct {
	accessToken string
	clientID    string
	scope       string
	expiresAt   time.Time
}

type tokenState struct {
	mu  sync.Mutex
	tok cachedToken
}

// tokenManager mints and caches client_credentials tokens per (tenant, scope).
// There is no client secret: the token endpoint authenticates the client by the
// platform mTLS certificate on httpc.
type tokenManager struct {
	creds    ports.CredentialStore
	tokenURL string
	httpc    *http.Client
	now      func() time.Time
	sleep    sleepFunc

	mu      sync.Mutex
	entries map[string]*tokenState // key: tenantID + "\x00" + scope
}

func newTokenManager(creds ports.CredentialStore, tokenURL string, httpc *http.Client, now func() time.Time) *tokenManager {
	return &tokenManager{
		creds: creds, tokenURL: tokenURL, httpc: httpc, now: now, sleep: realSleep,
		entries: make(map[string]*tokenState),
	}
}

func tokenKey(tenantID, scope string) string { return tenantID + "\x00" + scope }

func (m *tokenManager) stateFor(tenantID, scope string) *tokenState {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := tokenKey(tenantID, scope)
	st, ok := m.entries[k]
	if !ok {
		st = &tokenState{}
		m.entries[k] = st
	}
	return st
}

// token returns a valid token for (tenant, scope), minting one when the cache is
// empty or within refreshSkew of expiry. A tenant without a Sicoob credential
// surfaces the store's error (shared.ErrNotFound).
func (m *tokenManager) token(ctx context.Context, tenantID, scope string) (cachedToken, error) {
	st := m.stateFor(tenantID, scope)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.tok.accessToken != "" && m.now().Before(st.tok.expiresAt.Add(-refreshSkew)) {
		return st.tok, nil
	}
	cred, err := m.creds.GetBankCredential(ctx, tenantID, ports.BankIDSicoob)
	if err != nil {
		return cachedToken{}, err
	}
	clientID := strings.TrimSpace(cred.ClientID)
	if clientID == "" {
		return cachedToken{}, shared.ErrNotFound
	}
	tok, err := m.fetch(ctx, clientID, scope)
	if err != nil {
		return cachedToken{}, err
	}
	st.tok = tok
	return tok, nil
}

// invalidate drops every cached token of the tenant.
func (m *tokenManager) invalidate(tenantID string) {
	prefix := tenantID + "\x00"
	m.mu.Lock()
	var states []*tokenState
	for k, st := range m.entries {
		if strings.HasPrefix(k, prefix) {
			states = append(states, st)
		}
	}
	m.mu.Unlock()
	for _, st := range states {
		st.mu.Lock()
		st.tok = cachedToken{}
		st.mu.Unlock()
	}
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	Scope       string `json:"scope"`
}

func (m *tokenManager) fetch(ctx context.Context, clientID, scope string) (cachedToken, error) {
	form := url.Values{
		"grant_type": {"client_credentials"},
		"client_id":  {clientID},
	}
	if scope != "" {
		form.Set("scope", scope)
	}
	encoded := form.Encode()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.tokenURL, strings.NewReader(encoded))
		if err != nil {
			return cachedToken{}, transportError("token")
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		resp, err := m.httpc.Do(req)
		if err != nil {
			return cachedToken{}, transportError("token")
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		status := resp.StatusCode
		_ = resp.Body.Close()
		if status/100 == 2 {
			var tr tokenResponse
			if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
				return cachedToken{}, &Error{Op: "token", StatusCode: status, sentinel: shared.ErrUnavailable}
			}
			ttl := time.Duration(tr.ExpiresIn) * time.Second
			if ttl <= 0 {
				ttl = fallbackTokenTTL
			}
			granted := tr.Scope
			if granted == "" {
				granted = scope
			}
			return cachedToken{accessToken: tr.AccessToken, clientID: clientID, scope: granted, expiresAt: m.now().Add(ttl)}, nil
		}
		e := mapError("token", status, body)
		if status/100 != 5 || attempt >= tokenMaxRetries {
			return cachedToken{}, e
		}
		if err := m.sleep(ctx, 250*time.Millisecond<<attempt); err != nil {
			return cachedToken{}, e
		}
	}
}
