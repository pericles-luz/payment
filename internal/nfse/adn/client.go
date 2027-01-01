// Package adn is the transport adapter for the ADN / NFS-e Nacional REST API.
// It implements nfse.Transmitter: it presents the tenant's custodied
// certificate for mTLS client authentication (via custody.FiscalSigner), POSTs
// the signed DPS as JSON, and parses the response into a nfse.Receipt or a
// typed nfse error. It never treats a non-JSON 200 as success — the DASN "200
// OK com HTML de erro" regression on master is the reason business rejections
// are surfaced as *nfse.BusinessError, not swallowed.
package adn

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/nfse"
	"github.com/ia-dev-sindireceita/payment/internal/nfse/custody"
)

// defaultTimeout bounds a single ADN transmission. The ADN emits synchronously,
// so a request that hangs past this is a transport failure.
const defaultTimeout = 30 * time.Second

// Client is the ADN REST transport. Construct it with NewClient; it is safe for
// concurrent use.
type Client struct {
	baseURL string
	signer  custody.FiscalSigner
	http    *http.Client
	timeout time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient overrides the underlying *http.Client. When set, the caller
// owns the TLS config; NewClient will not build its own mTLS transport. Used by
// tests to point at an httptest TLS server.
func WithHTTPClient(c *http.Client) Option {
	return func(cl *Client) { cl.http = c }
}

// WithTimeout overrides the per-request timeout. It applies whether or not
// WithHTTPClient is used and regardless of option order: the value is recorded
// and applied to the default client at construction, and also propagated to an
// already-injected client here so an explicit WithHTTPClient still honours it.
func WithTimeout(d time.Duration) Option {
	return func(cl *Client) {
		cl.timeout = d
		if cl.http != nil {
			cl.http.Timeout = d
		}
	}
}

// NewClient builds an ADN client for baseURL (e.g. the homologation base
// "https://sefin.producaorestrita.nfse.gov.br/SefinNacional"). signer supplies the mTLS client
// certificate per tenant via GetClientCertificate — the private key stays
// inside the custody adapter; the TLS stack only ever holds a delegating
// crypto.Signer.
func NewClient(baseURL string, signer custody.FiscalSigner, opts ...Option) *Client {
	c := &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		signer:  signer,
		timeout: defaultTimeout,
	}
	for _, o := range opts {
		o(c)
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: c.timeout}
	}
	return c
}

// mtlsTransport builds an *http.Client whose TLS handshake presents companyID's
// custodied certificate. It is used when the caller did not inject an
// http.Client. GetClientCertificate is per-handshake so a long-lived Client can
// serve many tenants without rebuilding transports.
func (c *Client) mtlsTransport(ctx context.Context, companyID string) *http.Client {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The Sefin Nacional front end asks for the client certificate in a
		// server-initiated TLS 1.2 renegotiation after the request is sent;
		// Go refuses renegotiation by default ("tls: no renegotiation").
		Renegotiation: tls.RenegotiateOnceAsClient,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := c.signer.ClientCertificate(ctx, companyID)
			if err != nil {
				return nil, err
			}
			return &cert, nil
		},
	}
	return &http.Client{
		Timeout:   c.http.Timeout,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}
}

// adnRequest is the JSON envelope POSTed to the ADN. The ADN expects the DPS
// XML gzipped+base64; this MVP sends base64 of the raw XML under an explicit
// field name and marks the encoding so the (homologation) server can branch.
// The gzip step is a one-line change here when the real endpoint requires it.
type adnRequest struct {
	DPSXMLGZipB64 string `json:"dpsXmlGZipB64"`
}

// adnResponse covers both envelopes of POST /nfse in the Sefin Nacional
// OpenAPI (SefinNacional/swagger/docs/v1): NFSePostResponseSucesso (201:
// chaveAcesso, idDps, nfseXmlGZipB64) and NFSePostResponseErro (erros[]). Some
// failures use ResponseErro, with a single erro object instead of the array.
// The NFS-e number is not a response field — it lives in the NFS-e XML.
type adnResponse struct {
	ChaveAcesso    string        `json:"chaveAcesso"`
	IDDps          string        `json:"idDps"`
	NFSeXMLGZipB64 string        `json:"nfseXmlGZipB64"`
	Erros          []adnMensagem `json:"erros"`
	Erro           *adnMensagem  `json:"erro"`
}

// adnMensagem is MensagemProcessamento.
type adnMensagem struct {
	Codigo      string `json:"codigo"`
	Descricao   string `json:"descricao"`
	Complemento string `json:"complemento"`
}

func (r adnResponse) businessItems() []nfse.BusinessErrorItem {
	msgs := r.Erros
	if r.Erro != nil {
		msgs = append(msgs, *r.Erro)
	}
	items := make([]nfse.BusinessErrorItem, 0, len(msgs))
	for _, m := range msgs {
		msg := m.Descricao
		if m.Complemento != "" {
			msg += " — " + m.Complemento
		}
		items = append(items, nfse.BusinessErrorItem{Code: m.Codigo, Message: msg})
	}
	return items
}

// Transmit POSTs the signed DPS to the ADN over mTLS and parses the response.
// It satisfies nfse.Transmitter. Error mapping:
//   - 4xx carrying the Sefin's error items → *nfse.BusinessError
//   - any other non-2xx (5xx, 408, 429, an answer without items) →
//     *nfse.TransportError: it does not say the DPS was refused
//   - 2xx with an "erros" array → *nfse.BusinessError (never a silent success)
//   - 2xx that is not JSON (e.g. an HTML error page) → *nfse.TransportError
//   - connection/TLS/read failure → *nfse.TransportError
func (c *Client) Transmit(ctx context.Context, companyID string, signedDPS []byte) (nfse.Receipt, error) {
	httpClient := c.clientFor(ctx, companyID)

	gz, err := gzipBytes(signedDPS)
	if err != nil {
		return nfse.Receipt{}, &nfse.TransportError{Op: "gzip", Err: err}
	}
	body, err := json.Marshal(adnRequest{DPSXMLGZipB64: base64.StdEncoding.EncodeToString(gz)})
	if err != nil {
		return nfse.Receipt{}, &nfse.TransportError{Op: "marshal", Err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/nfse", bytes.NewReader(body))
	if err != nil {
		return nfse.Receipt{}, &nfse.TransportError{Op: "build_request", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nfse.Receipt{}, &nfse.TransportError{Op: "do", Err: err}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nfse.Receipt{}, &nfse.TransportError{Op: "read", Err: err}
	}

	// Guard the DASN lesson: a success status with a non-JSON body (HTML error
	// page, gateway notice) is a transport failure, not an authorised NFS-e.
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "json") {
		return nfse.Receipt{}, &nfse.TransportError{
			Op:  "content_type",
			Err: fmt.Errorf("expected JSON, got %q (status %d)", ct, resp.StatusCode),
		}
	}

	var parsed adnResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nfse.Receipt{}, &nfse.TransportError{Op: "unmarshal", Err: err}
	}

	if err := answerError(resp.StatusCode, parsed.businessItems()); err != nil {
		return nfse.Receipt{}, err
	}
	if parsed.ChaveAcesso == "" {
		// A 2xx JSON with neither a chave nor an erros array is unusable — fail
		// closed rather than persist an authorised record with no access key.
		return nfse.Receipt{}, &nfse.TransportError{Op: "empty_receipt", Err: fmt.Errorf("2xx response carried no chaveAcesso")}
	}

	nfseXML, err := gunzipB64(parsed.NFSeXMLGZipB64)
	if err != nil {
		// The NFS-e exists (it has a chave); keep the receipt rather than
		// failing an authorised emission over its XML copy.
		nfseXML = nil
	}
	return nfse.Receipt{
		ChaveAcesso: parsed.ChaveAcesso,
		NFSeNumber:  nfseNumberFromXML(nfseXML),
		XML:         nfseXML,
	}, nil
}

// Find looks up the NFS-e issued for a DPS Id: GET /dps/{id} gives the access
// key and GET /nfse/{chaveAcesso} the document. The path takes the 42 digits,
// without the "DPS" prefix the Id has in the XML (E2400 otherwise). Only a JSON 404 of the first is
// nfse.ErrNotFound; everything else is a *nfse.TransportError.
func (c *Client) Find(ctx context.Context, companyID, dpsID string) (nfse.Receipt, error) {
	if !dpsIDRe.MatchString(dpsID) {
		return nfse.Receipt{}, &nfse.TransportError{Op: "find_dps", Err: fmt.Errorf("malformed DPS id")}
	}
	httpClient := c.clientFor(ctx, companyID)
	var dps adnResponse
	status, err := getJSON(ctx, httpClient, c.baseURL+"/dps/"+strings.TrimPrefix(dpsID, "DPS"), &dps)
	if err != nil {
		return nfse.Receipt{}, err
	}
	if status == http.StatusNotFound {
		return nfse.Receipt{}, nfse.ErrNotFound
	}
	if status != http.StatusOK || !chaveRe.MatchString(dps.ChaveAcesso) {
		return nfse.Receipt{}, &nfse.TransportError{Op: "find_dps", Err: fmt.Errorf("unexpected answer (status %d)", status)}
	}
	var doc adnResponse
	status, err = getJSON(ctx, httpClient, c.baseURL+"/nfse/"+dps.ChaveAcesso, &doc)
	if err != nil {
		return nfse.Receipt{}, err
	}
	nfseXML, err := gunzipB64(doc.NFSeXMLGZipB64)
	if status != http.StatusOK || err != nil || len(nfseXML) == 0 {
		return nfse.Receipt{}, &nfse.TransportError{Op: "find_nfse", Err: fmt.Errorf("no document (status %d)", status)}
	}
	return nfse.Receipt{ChaveAcesso: dps.ChaveAcesso, NFSeNumber: nfseNumberFromXML(nfseXML), XML: nfseXML}, nil
}

// eventResponse covers POST /nfse/{chave}/eventos and its GET by type and
// sequence: the event document, or the errors.
type eventResponse struct {
	EventXMLGZipB64 string `json:"eventoXmlGZipB64"`
	adnResponse
}

// SendEvent implements nfse.EventClient: POST /nfse/{chaveAcesso}/eventos. The
// errors follow Transmit's mapping.
func (c *Client) SendEvent(ctx context.Context, companyID, chaveAcesso string, signedRequest []byte) ([]byte, error) {
	if !chaveRe.MatchString(chaveAcesso) {
		return nil, &nfse.TransportError{Op: "send_event", Err: fmt.Errorf("malformed access key")}
	}
	gz, err := gzipBytes(signedRequest)
	if err != nil {
		return nil, &nfse.TransportError{Op: "gzip", Err: err}
	}
	body, err := json.Marshal(map[string]string{"pedidoRegistroEventoXmlGZipB64": base64.StdEncoding.EncodeToString(gz)})
	if err != nil {
		return nil, &nfse.TransportError{Op: "marshal", Err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/nfse/"+chaveAcesso+"/eventos", bytes.NewReader(body))
	if err != nil {
		return nil, &nfse.TransportError{Op: "build_request", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	var out eventResponse
	status, err := doJSON(c.clientFor(ctx, companyID), req, &out)
	if err != nil {
		return nil, err
	}
	items := out.businessItems()
	if err := answerError(status, items); err != nil {
		return nil, err
	}
	// Fail closed, as Transmit does: without the event there is no proof that it
	// was registered, and a retry finds out (E0840/E0802).
	event, err := gunzipB64(out.EventXMLGZipB64)
	if err != nil || len(event) == 0 {
		return nil, &nfse.TransportError{Op: "empty_event", Err: fmt.Errorf("no event document (status %d)", status)}
	}
	return event, nil
}

// FindEvent implements nfse.EventClient. Only a JSON 404 is nfse.ErrNotFound.
func (c *Client) FindEvent(ctx context.Context, companyID, chaveAcesso, eventType string) ([]byte, error) {
	if !chaveRe.MatchString(chaveAcesso) {
		return nil, &nfse.TransportError{Op: "find_event", Err: fmt.Errorf("malformed access key")}
	}
	var out eventResponse
	status, err := getJSON(ctx, c.clientFor(ctx, companyID), c.baseURL+"/nfse/"+chaveAcesso+"/eventos/"+eventType+"/1", &out)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nfse.ErrNotFound
	}
	event, err := gunzipB64(out.EventXMLGZipB64)
	if status != http.StatusOK || err != nil || len(event) == 0 {
		return nil, &nfse.TransportError{Op: "find_event", Err: fmt.Errorf("no document (status %d)", status)}
	}
	return event, nil
}

// clientFor is the injected HTTP client, or one presenting companyID's
// certificate.
func (c *Client) clientFor(ctx context.Context, companyID string) *http.Client {
	if c.http.Transport == nil {
		return c.mtlsTransport(ctx, companyID)
	}
	return c.http
}

// answerError maps an answer that is not a success: a refusal (4xx with items,
// or items in a 2xx) is a *nfse.BusinessError, anything else says nothing about
// the document and is a *nfse.TransportError.
func answerError(status int, items []nfse.BusinessErrorItem) error {
	ok := status >= 200 && status < 300
	refused := status >= 400 && status < 500 && len(items) > 0 &&
		status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
	switch {
	case refused, ok && len(items) > 0:
		return &nfse.BusinessError{HTTPStatus: status, Items: items}
	case !ok:
		return &nfse.TransportError{Op: "status", Err: fmt.Errorf("ADN failed (status %d): %v", status, items)}
	}
	return nil
}

func getJSON(ctx context.Context, hc *http.Client, url string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, &nfse.TransportError{Op: "build_request", Err: err}
	}
	return doJSON(hc, req, out)
}

func doJSON(hc *http.Client, req *http.Request, out any) (int, error) {
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, &nfse.TransportError{Op: "do", Err: err}
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "json") {
		return 0, &nfse.TransportError{Op: "content_type", Err: fmt.Errorf("expected JSON, got %q (status %d)", ct, resp.StatusCode)}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
		return 0, &nfse.TransportError{Op: "unmarshal", Err: err}
	}
	return resp.StatusCode, nil
}

// chaveRe is the NFS-e access key: 50 positions, all digits until layout 1.02,
// which allows letters in the CNPJ and in the random code (TSChaveNFSe).
var chaveRe = regexp.MustCompile(`^[0-9]{9}[0-9A-Z]{14}[0-9]{22}[0-9A-Z]{4}[0-9]$`)

// dpsIDRe is TSIdDPS for a CNPJ emitter, whose registration may carry letters.
var dpsIDRe = regexp.MustCompile(`^DPS[0-9]{7}2[0-9A-Z]{14}[0-9]{20}$`)

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gunzipB64(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(io.LimitReader(zr, 8<<20))
}

// nfseNumberFromXML reads infNFSe/nNFSe from the authorised NFS-e XML.
func nfseNumberFromXML(x []byte) string {
	if len(x) == 0 {
		return ""
	}
	var doc struct {
		Inf struct {
			Num string `xml:"nNFSe"`
		} `xml:"infNFSe"`
	}
	if err := xml.Unmarshal(x, &doc); err != nil {
		return ""
	}
	return doc.Inf.Num
}
