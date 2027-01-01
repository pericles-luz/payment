package adn

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/nfse"
	"github.com/ia-dev-sindireceita/payment/internal/nfse/custody"
)

// throwawayClientCert mints an ephemeral self-signed cert+key to present for
// mTLS in the transport-parsing tests. The custody LocalTestSigner's delegating
// signer intentionally refuses the TLS CertificateVerify signing scheme (that
// broader scheme negotiation is GA / KMS-adapter scope per ADR-0008), so a real
// handshake here uses a throwaway key. The production wiring — that the client
// pulls its cert from FiscalSigner.ClientCertificate — is proven separately by
// TestMTLSTransportPresentsCustodiedCert.
func throwawayClientCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-client"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("createcert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
}

// newMTLSClient builds a *Client whose HTTP client presents a client
// certificate for mTLS against ts and trusts ts's server cert.
func newMTLSClient(t *testing.T, ts *httptest.Server, signer custody.FiscalSigner, companyID string) *Client {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	clientCert := throwawayClientCert(t)
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs: pool,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &clientCert, nil
				},
			},
		},
	}
	return NewClient(ts.URL, signer, WithHTTPClient(httpClient), WithTimeout(10*time.Second))
}

// provisionSigner returns a LocalTestSigner holding a cert for companyID.
func provisionSigner(t *testing.T, companyID string) *custody.LocalTestSigner {
	t.Helper()
	s := custody.NewLocalTestSigner()
	if _, _, err := s.Provision(companyID, "47064135000184", time.Hour); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	return s
}

// startADN starts a TLS server that requires (but does not verify a CA for) a
// client certificate — proving the mTLS handshake presents the custodied cert —
// and invokes handler for the request.
func startADN(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

// TestWithTimeoutAppliesToDefaultClient pins the SIN-67535 minor fix: WithTimeout
// must take effect even without WithHTTPClient and regardless of option order.
// Previously the option ran before NewClient built the default client, so it was
// a silent no-op and the mTLS transport always used defaultTimeout.
func TestWithTimeoutAppliesToDefaultClient(t *testing.T) {
	signer := provisionSigner(t, "tenant-A")

	// No injected client — the option must still be honoured.
	c := NewClient("https://adn.example", signer, WithTimeout(3*time.Second))
	if c.http.Timeout != 3*time.Second {
		t.Errorf("default client timeout = %v, want 3s", c.http.Timeout)
	}
	// The per-tenant mTLS transport inherits it.
	hc := c.mtlsTransport(context.Background(), "tenant-A")
	if hc.Timeout != 3*time.Second {
		t.Errorf("mtls transport timeout = %v, want 3s", hc.Timeout)
	}

	// Unset — falls back to the default.
	d := NewClient("https://adn.example", signer)
	if d.http.Timeout != defaultTimeout {
		t.Errorf("default timeout = %v, want %v", d.http.Timeout, defaultTimeout)
	}
}

// TestTransmitSuccess pins the Sefin Nacional contract (OpenAPI
// SefinNacional/swagger/docs/v1): POST /nfse with the DPS gzipped in
// dpsXmlGZipB64; 201 with chaveAcesso, idDps and the NFS-e gzipped in
// nfseXmlGZipB64, whose infNFSe/nNFSe is the NFS-e number.
func TestTransmitSuccess(t *testing.T) {
	const nfseXML = `<NFSe xmlns="http://www.sped.fazenda.gov.br/nfse"><infNFSe Id="NFS1"><nNFSe>1001</nNFSe></infNFSe></NFSe>`
	var gotClientCert bool
	var gotBody []byte
	var gotPath string
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		gotClientCert = len(r.TLS.PeerCertificates) > 0
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"chaveAcesso":    "35260647064135000184550010000010011234567890",
			"idDps":          "DPS355030824706413500018400001000000000000042",
			"nfseXmlGZipB64": gzipB64(t, nfseXML),
		})
	})
	signer := provisionSigner(t, "tenant-A")
	c := newMTLSClient(t, ts, signer, "tenant-A")

	rec, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	if err != nil {
		t.Fatalf("Transmit: %v", err)
	}
	if !gotClientCert {
		t.Error("server did not receive a client certificate (mTLS not presented)")
	}
	if gotPath != "/nfse" {
		t.Errorf("path = %q, want /nfse", gotPath)
	}
	if rec.ChaveAcesso == "" || rec.NFSeNumber != "1001" {
		t.Errorf("receipt not parsed: %+v", rec)
	}
	if string(rec.XML) != nfseXML {
		t.Errorf("nfse xml = %q", rec.XML)
	}
	// The request body must carry the gzipped, base64 signed DPS.
	var req map[string]string
	if err := json.Unmarshal(gotBody, &req); err != nil {
		t.Fatalf("server got non-JSON body: %v", err)
	}
	if dec := gunzipB64Test(t, req["dpsXmlGZipB64"]); dec != "<DPS/>" {
		t.Errorf("dps not transmitted gzipped in dpsXmlGZipB64: %q (body %s)", dec, gotBody)
	}
}

// TestTransmitSingleErroEnvelope: ResponseErro carries one "erro" object, and
// the complemento (where the Sefin puts the schema detail) reaches the message.
func TestTransmitSingleErroEnvelope(t *testing.T) {
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"erro": map[string]string{"codigo": "E1235", "descricao": "Falha no esquema XML do DF-e.", "complemento": "The 'Id' attribute is invalid"},
		})
	})
	signer := provisionSigner(t, "tenant-A")
	c := newMTLSClient(t, ts, signer, "tenant-A")
	_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	be, ok := nfse.AsBusinessError(err)
	if !ok || len(be.Items) != 1 || be.Items[0].Code != "E1235" || !strings.Contains(be.Items[0].Message, "Id' attribute") {
		t.Fatalf("err = %v, want E1235 with complemento", err)
	}
}

// TestMTLSTransportAllowsRenegotiation: the Sefin front end requests the client
// certificate through a server-initiated TLS 1.2 renegotiation; without this
// every emission fails with "tls: no renegotiation".
func TestMTLSTransportAllowsRenegotiation(t *testing.T) {
	c := NewClient("https://sefin.example", provisionSigner(t, "tenant-A"))
	tr, ok := c.mtlsTransport(context.Background(), "tenant-A").Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil {
		t.Fatal("mTLS transport has no TLS config")
	}
	if tr.TLSClientConfig.Renegotiation != tls.RenegotiateOnceAsClient {
		t.Errorf("Renegotiation = %v, want RenegotiateOnceAsClient", tr.TLSClientConfig.Renegotiation)
	}
}

func gzipB64(t *testing.T, s string) string {
	t.Helper()
	gz, err := gzipBytes([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(gz)
}

func gunzipB64Test(t *testing.T, s string) string {
	t.Helper()
	b, err := gunzipB64(s)
	if err != nil {
		t.Fatalf("not gzip+base64: %v", err)
	}
	return string(b)
}

func TestTransmitBusinessErrorNon2xx(t *testing.T) {
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"erros": []map[string]string{{"codigo": "E101", "descricao": "DPS duplicada"}},
		})
	})
	signer := provisionSigner(t, "tenant-A")
	c := newMTLSClient(t, ts, signer, "tenant-A")

	_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	be, ok := nfse.AsBusinessError(err)
	if !ok {
		t.Fatalf("err = %v, want BusinessError", err)
	}
	if be.HTTPStatus != 422 || len(be.Items) != 1 || be.Items[0].Code != "E101" {
		t.Errorf("business error = %+v", be)
	}
}

func TestTransmit2xxWithErrosIsBusinessError(t *testing.T) {
	// The DASN lesson: a 200 that carries an error envelope must NOT be a
	// silent success.
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"erros": []map[string]string{{"codigo": "E200", "descricao": "IM inválida"}},
		})
	})
	signer := provisionSigner(t, "tenant-A")
	c := newMTLSClient(t, ts, signer, "tenant-A")
	_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	if be, ok := nfse.AsBusinessError(err); !ok || be.Items[0].Code != "E200" {
		t.Fatalf("err = %v, want business error E200", err)
	}
}

func TestTransmitNonJSON200IsTransportError(t *testing.T) {
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>Bad Gateway</html>"))
	})
	signer := provisionSigner(t, "tenant-A")
	c := newMTLSClient(t, ts, signer, "tenant-A")
	_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	var te *nfse.TransportError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want TransportError", err)
	}
}

func TestTransmit2xxEmptyReceiptIsTransportError(t *testing.T) {
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})
	signer := provisionSigner(t, "tenant-A")
	c := newMTLSClient(t, ts, signer, "tenant-A")
	_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	var te *nfse.TransportError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want TransportError for empty receipt", err)
	}
}

func TestTransmitConnectionErrorIsTransportError(t *testing.T) {
	signer := provisionSigner(t, "tenant-A")
	// Point at a closed port; the Do() will fail.
	c := NewClient("https://127.0.0.1:1", signer, WithHTTPClient(&http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{},
	}))
	_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
	var te *nfse.TransportError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want TransportError", err)
	}
}

// TestMTLSTransportPresentsCustodiedCert exercises the default-transport path:
// the client builds its own mTLS *http.Client from the signer, whose
// GetClientCertificate returns the custodied certificate. White-box so it does
// not depend on TLS trust of the httptest server.
func TestMTLSTransportPresentsCustodiedCert(t *testing.T) {
	signer := provisionSigner(t, "tenant-A")
	c := NewClient("https://adn.example", signer)
	hc := c.mtlsTransport(context.Background(), "tenant-A")
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.GetClientCertificate == nil {
		t.Fatalf("mtlsTransport did not wire GetClientCertificate")
	}
	cert, err := tr.TLSClientConfig.GetClientCertificate(&tls.CertificateRequestInfo{})
	if err != nil {
		t.Fatalf("GetClientCertificate: %v", err)
	}
	if cert == nil || len(cert.Certificate) == 0 || cert.PrivateKey == nil {
		t.Fatalf("custodied cert not returned: %+v", cert)
	}

	// An unprovisioned tenant fails closed through the same callback.
	hc2 := c.mtlsTransport(context.Background(), "tenant-unknown")
	tr2 := hc2.Transport.(*http.Transport)
	if _, err := tr2.TLSClientConfig.GetClientCertificate(&tls.CertificateRequestInfo{}); err == nil {
		t.Error("unprovisioned tenant should fail to produce a client cert")
	}
}

func TestTransmitUnclearRefusalIsTransportError(t *testing.T) {
	const items = `{"erros":[{"codigo":"E999","descricao":"falha"}]}`
	for name, tc := range map[string]struct {
		status int
		body   string
	}{"500": {500, items}, "408": {408, items}, "429": {429, items}, "400 of a gateway": {400, `{"message":"gateway"}`}} {
		t.Run(name, func(t *testing.T) {
			ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			c := newMTLSClient(t, ts, provisionSigner(t, "tenant-A"), "tenant-A")
			_, err := c.Transmit(context.Background(), "tenant-A", []byte("<DPS/>"))
			var te *nfse.TransportError
			if _, business := nfse.AsBusinessError(err); business || !errors.As(err, &te) {
				t.Fatalf("err = %v, want TransportError", err)
			}
		})
	}
}

func TestFind(t *testing.T) {
	const id = "DPS250750726841748300016800001000000000000001"
	const chave = "250750722684174830001680000000000001261200900ECRS6"
	gz, err := gzipBytes([]byte(`<NFSe><infNFSe><nNFSe>12</nNFSe></infNFSe></NFSe>`))
	if err != nil {
		t.Fatal(err)
	}
	found := fmt.Sprintf(`{"idDps":%q,"chaveAcesso":%q}`, id, chave)
	doc := fmt.Sprintf(`{"chaveAcesso":%q,"nfseXmlGZipB64":%q}`, chave, base64.StdEncoding.EncodeToString(gz))
	cases := map[string]struct {
		dpsStatus, nfseStatus int
		dps, nfse, ctype      string
		want                  string // "ok", "none" or "transport"
	}{
		"issued":            {200, 200, found, doc, "application/json", "ok"},
		"not issued":        {404, 200, `{"erro":{"codigo":"E1"}}`, doc, "application/json", "none"},
		"404 of a proxy":    {404, 200, `<html>`, doc, "text/html", "transport"},
		"failure":           {500, 200, `{}`, doc, "application/json", "transport"},
		"no key":            {200, 200, `{}`, doc, "application/json", "transport"},
		"document missing":  {200, 404, found, `{}`, "application/json", "transport"},
		"document no bytes": {200, 200, found, `{}`, "application/json", "transport"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/dps/"+strings.TrimPrefix(id, "DPS")):
					w.WriteHeader(tc.dpsStatus)
					_, _ = w.Write([]byte(tc.dps))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/nfse/"+chave):
					w.WriteHeader(tc.nfseStatus)
					_, _ = w.Write([]byte(tc.nfse))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			c := newMTLSClient(t, ts, provisionSigner(t, "tenant-A"), "tenant-A")
			got, err := c.Find(context.Background(), "tenant-A", id)
			var te *nfse.TransportError
			switch tc.want {
			case "ok":
				if err != nil || got.ChaveAcesso != chave || got.NFSeNumber != "12" {
					t.Errorf("got %+v, %v", got, err)
				}
			case "none":
				if !errors.Is(err, nfse.ErrNotFound) {
					t.Errorf("err = %v, want ErrNotFound", err)
				}
			default:
				if !errors.As(err, &te) {
					t.Errorf("err = %v, want TransportError", err)
				}
			}
		})
	}
	c := NewClient("https://unused.invalid", provisionSigner(t, "tenant-A"))
	if _, err := c.Find(context.Background(), "tenant-A", "../x"); err == nil {
		t.Error("malformed id accepted")
	}
}

const eventChave = "35503081247064135000184000000000000126110000000017"

func TestSendAndFindEvent(t *testing.T) {
	var gotPath, gotBody string
	ts := startADN(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"eventoXmlGZipB64": gzipB64(t, "<evento/>")})
	})
	c := newMTLSClient(t, ts, provisionSigner(t, "tenant-A"), "tenant-A")

	event, err := c.SendEvent(context.Background(), "tenant-A", eventChave, []byte("<pedRegEvento/>"))
	if err != nil || string(event) != "<evento/>" || gotPath != "POST /nfse/"+eventChave+"/eventos" {
		t.Fatalf("SendEvent = %q, %v, path %s", event, err, gotPath)
	}
	var req map[string]string
	if err := json.Unmarshal([]byte(gotBody), &req); err != nil {
		t.Fatal(err)
	}
	if dec := gunzipB64Test(t, req["pedidoRegistroEventoXmlGZipB64"]); dec != "<pedRegEvento/>" {
		t.Errorf("request body = %s", gotBody)
	}
	event, err = c.FindEvent(context.Background(), "tenant-A", eventChave, nfse.CancelEvent)
	if err != nil || string(event) != "<evento/>" || gotPath != "GET /nfse/"+eventChave+"/eventos/101101/1" {
		t.Fatalf("FindEvent = %q, %v, path %s", event, err, gotPath)
	}
	for _, chave := range []string{"", "../x", eventChave[:49]} {
		var te *nfse.TransportError
		if _, err := c.SendEvent(context.Background(), "tenant-A", chave, nil); !errors.As(err, &te) {
			t.Errorf("SendEvent(%q) = %v", chave, err)
		}
		if _, err := c.FindEvent(context.Background(), "tenant-A", chave, nfse.CancelEvent); !errors.As(err, &te) {
			t.Errorf("FindEvent(%q) = %v", chave, err)
		}
	}
}

func TestEventErrors(t *testing.T) {
	status, body := 0, ""
	ts := startADN(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	c := newMTLSClient(t, ts, provisionSigner(t, "tenant-A"), "tenant-A")
	refusal := `{"erros":[{"codigo":"E0822","descricao":"prazo"}]}`
	for _, tc := range []struct {
		status  int
		body    string
		refused bool
	}{{400, refusal, true}, {200, refusal, true}, {500, refusal, false}, {429, refusal, false}, {400, `{}`, false}, {200, `{}`, false}, {201, `{"eventoXmlGZipB64":"x"}`, false}} {
		status, body = tc.status, tc.body
		_, err := c.SendEvent(context.Background(), "tenant-A", eventChave, []byte("x"))
		be, refused := nfse.AsBusinessError(err)
		if err == nil || refused != tc.refused || (refused && be.Items[0].Code != "E0822") {
			t.Errorf("%d %s: %v", tc.status, tc.body, err)
		}
	}
	status, body = 404, `{}`
	if _, err := c.FindEvent(context.Background(), "tenant-A", eventChave, nfse.CancelEvent); !errors.Is(err, nfse.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	status, body = 200, `{}`
	if _, err := c.FindEvent(context.Background(), "tenant-A", eventChave, nfse.CancelEvent); err == nil || errors.Is(err, nfse.ErrNotFound) {
		t.Errorf("empty 200: %v", err)
	}
}
