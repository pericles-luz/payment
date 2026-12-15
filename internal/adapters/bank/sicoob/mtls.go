package sicoob

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"time"
)

// PlatformMTLSClient builds the single HTTP client every Sicoob call goes through,
// presenting the PLATFORM certificate (the software house's e-CNPJ) on the TLS
// handshake. Both paths are required: without the certificate the token endpoint
// refuses the client, so failing at boot is better than failing on the first charge.
//
// The certificate must be valid now; an expired one is rejected here for the same
// reason. Redirects are not followed (a redirect would replay the bearer elsewhere).
func PlatformMTLSClient(certPath, keyPath string, timeout time.Duration, now func() time.Time) (*http.Client, error) {
	if certPath == "" || keyPath == "" {
		return nil, fmt.Errorf("sicoob: platform client certificate and key are required")
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("sicoob: load platform certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("sicoob: parse platform certificate: %w", err)
	}
	if now == nil {
		now = time.Now
	}
	if t := now(); t.After(leaf.NotAfter) || t.Before(leaf.NotBefore) {
		return nil, fmt.Errorf("sicoob: platform certificate is outside its validity window (%s – %s)",
			leaf.NotBefore.Format(time.DateOnly), leaf.NotAfter.Format(time.DateOnly))
	}
	pair.Leaf = leaf
	return newClient(platformTLSConfig([]tls.Certificate{pair}), timeout), nil
}

func newClient(tlsCfg *tls.Config, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			TLSClientConfig:     tlsCfg,
			MaxIdleConns:        50,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		},
	}
}
