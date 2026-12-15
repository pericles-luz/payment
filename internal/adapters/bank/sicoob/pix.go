package sicoob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// A API Pix Recebimentos do Sicoob é a API Pix v2 do BACEN sob /pix/api/v2.
const (
	pixCobPath       = "/pix/api/v2/cob"
	defaultPixExpiry = time.Hour
	pixTxIDLen       = 32 // BACEN: 26–35 caracteres alfanuméricos
	maxAmountReais   = 1_000_000_000_000
)

var _ ports.PixProvider = (*Provider)(nil)

type pixCalendario struct {
	Criacao   string `json:"criacao,omitempty"`
	Expiracao int64  `json:"expiracao"`
}

type pixValor struct {
	Original string `json:"original"`
}

type pixDevedor struct {
	CPF  string `json:"cpf,omitempty"`
	CNPJ string `json:"cnpj,omitempty"`
	Nome string `json:"nome,omitempty"`
}

type pixChargeRequestBody struct {
	Calendario pixCalendario `json:"calendario"`
	Devedor    *pixDevedor   `json:"devedor,omitempty"`
	Valor      pixValor      `json:"valor"`
	Chave      string        `json:"chave"`
}

type pixChargeResponseBody struct {
	TxID       string        `json:"txid"`
	Status     string        `json:"status"`
	Calendario pixCalendario `json:"calendario"`
	Valor      pixValor      `json:"valor"`
	Location   string        `json:"location"`
	Loc        struct {
		Location string `json:"location"`
	} `json:"loc"`
	Brcode        string `json:"brcode"`
	PixCopiaECola string `json:"pixCopiaECola"`
	Pix           []struct {
		Valor string `json:"valor"`
	} `json:"pix"`
}

func idempotencyKey(req ports.ChargeRequest) string {
	if req.IdempotencyKey != "" {
		return req.IdempotencyKey
	}
	return req.PaymentID
}

// pixTxID derives the txid from the idempotency key, so a retried create lands on
// the SAME charge (PUT /cob/{txid} is create-or-conflict) instead of a duplicate.
func pixTxID(req ports.ChargeRequest) string {
	sum := sha256.Sum256([]byte(idempotencyKey(req)))
	return hex.EncodeToString(sum[:])[:pixTxIDLen]
}

func buildDevedor(taxID, name string) *pixDevedor {
	taxID, name = strings.TrimSpace(taxID), strings.TrimSpace(name)
	if taxID == "" || name == "" {
		// BACEN exige o par completo: CPF/CNPJ sem nome (ou o contrário) é recusado.
		return nil
	}
	d := &pixDevedor{Nome: name}
	if len(taxID) == 14 {
		d.CNPJ = taxID
	} else {
		d.CPF = taxID
	}
	return d
}

// creditorKey is the PIX key the charge is registered under: the request's, or the
// tenant's registered Sicoob key. Without one the cob cannot be created.
func (p *Provider) creditorKey(ctx context.Context, tenantID, reqKey string) (string, error) {
	if k := strings.TrimSpace(reqKey); k != "" {
		return k, nil
	}
	cred, err := p.creds.GetBankCredential(ctx, tenantID, ports.BankIDSicoob)
	if err != nil {
		return "", err
	}
	if k := strings.TrimSpace(cred.CreditorKey); k != "" {
		return k, nil
	}
	return "", shared.NewValidationError("creditor_key", "chave PIX do recebedor não cadastrada para o Sicoob")
}

// CreateImmediateCharge creates (idempotently) an immediate PIX charge.
func (p *Provider) CreateImmediateCharge(ctx context.Context, tenantID string, req ports.ChargeRequest, expiresIn time.Duration) (ports.PixChargeResult, error) {
	const op = "create_pix"
	if idempotencyKey(req) == "" || req.AmountCents <= 0 {
		return ports.PixChargeResult{}, validationError(op)
	}
	if expiresIn <= 0 {
		expiresIn = defaultPixExpiry
	}
	chave, err := p.creditorKey(ctx, tenantID, req.CreditorKey)
	if err != nil {
		return ports.PixChargeResult{}, err
	}
	payload, err := json.Marshal(pixChargeRequestBody{
		Calendario: pixCalendario{Expiracao: int64(expiresIn / time.Second)},
		Devedor:    buildDevedor(req.DebtorTaxID, req.DebtorName),
		Valor:      pixValor{Original: formatAmount(req.AmountCents)},
		Chave:      chave,
	})
	if err != nil {
		return ports.PixChargeResult{}, validationError(op)
	}
	endpoint := p.baseURL + pixCobPath + "/" + url.PathEscape(pixTxID(req))
	httpReq, err := p.request(ctx, tenantID, p.pixScope, op, http.MethodPut, endpoint, payload)
	if err != nil {
		return ports.PixChargeResult{}, err
	}
	var out pixChargeResponseBody
	if err := p.do(httpReq, op, &out); err != nil {
		return ports.PixChargeResult{}, err
	}
	return p.toPixResult(out, op)
}

// GetImmediateCharge reads the authoritative state of a charge (reconcile-before-settle).
func (p *Provider) GetImmediateCharge(ctx context.Context, tenantID, txID string) (ports.PixChargeResult, error) {
	const op = "get_pix"
	if strings.TrimSpace(txID) == "" {
		return ports.PixChargeResult{}, validationError(op)
	}
	endpoint := p.baseURL + pixCobPath + "/" + url.PathEscape(txID)
	httpReq, err := p.request(ctx, tenantID, p.pixScope, op, http.MethodGet, endpoint, nil)
	if err != nil {
		return ports.PixChargeResult{}, err
	}
	var out pixChargeResponseBody
	if err := p.do(httpReq, op, &out); err != nil {
		return ports.PixChargeResult{}, err
	}
	return p.toPixResult(out, op)
}

type pixListResponseBody struct {
	Parametros struct {
		Paginacao struct {
			PaginaAtual            int `json:"paginaAtual"`
			ItensPorPagina         int `json:"itensPorPagina"`
			QuantidadeDePaginas    int `json:"quantidadeDePaginas"`
			QuantidadeTotalDeItens int `json:"quantidadeTotalDeItens"`
		} `json:"paginacao"`
	} `json:"parametros"`
	Cobs []pixChargeResponseBody `json:"cobs"`
}

// ListImmediateCharges lists the charges created in the filter's window.
func (p *Provider) ListImmediateCharges(ctx context.Context, tenantID string, filter ports.PixListFilter) (ports.PixChargeList, error) {
	const op = "list_pix"
	if filter.Start.IsZero() || filter.End.IsZero() {
		return ports.PixChargeList{}, validationError(op)
	}
	q := url.Values{}
	q.Set("inicio", filter.Start.UTC().Format(time.RFC3339))
	q.Set("fim", filter.End.UTC().Format(time.RFC3339))
	if filter.Page > 0 {
		q.Set("paginacao.paginaAtual", strconv.Itoa(filter.Page))
	}
	if filter.PageSize > 0 {
		q.Set("paginacao.itensPorPagina", strconv.Itoa(filter.PageSize))
	}
	httpReq, err := p.request(ctx, tenantID, p.pixScope, op, http.MethodGet, p.baseURL+pixCobPath+"?"+q.Encode(), nil)
	if err != nil {
		return ports.PixChargeList{}, err
	}
	var out pixListResponseBody
	if err := p.do(httpReq, op, &out); err != nil {
		return ports.PixChargeList{}, err
	}
	charges := make([]ports.PixChargeResult, 0, len(out.Cobs))
	for _, cob := range out.Cobs {
		r, err := p.toPixResult(cob, op)
		if err != nil {
			return ports.PixChargeList{}, err
		}
		charges = append(charges, r)
	}
	pg := out.Parametros.Paginacao
	return ports.PixChargeList{
		Charges: charges, Page: pg.PaginaAtual, PageSize: pg.ItensPorPagina,
		TotalItems: pg.QuantidadeTotalDeItens, TotalPages: pg.QuantidadeDePaginas,
	}, nil
}

// CreateCharge is the generic-port face of an immediate PIX charge.
func (p *Provider) CreateCharge(ctx context.Context, tenantID string, req ports.ChargeRequest) (ports.ChargeResult, error) {
	r, err := p.CreateImmediateCharge(ctx, tenantID, req, defaultPixExpiry)
	if err != nil {
		return ports.ChargeResult{}, err
	}
	return toChargeResult(r), nil
}

// GetCharge is the generic-port reconcile read.
func (p *Provider) GetCharge(ctx context.Context, tenantID, txID string) (ports.ChargeResult, error) {
	r, err := p.GetImmediateCharge(ctx, tenantID, txID)
	if err != nil {
		return ports.ChargeResult{}, err
	}
	return toChargeResult(r), nil
}

func toChargeResult(r ports.PixChargeResult) ports.ChargeResult {
	return ports.ChargeResult{
		TxID: r.TxID, Status: r.Status,
		ExpectedAmountCents: r.ExpectedAmountCents, ReceivedAmountCents: r.ReceivedAmountCents,
	}
}

func (p *Provider) toPixResult(b pixChargeResponseBody, op string) (ports.PixChargeResult, error) {
	expected, err := parseAmountCents(b.Valor.Original)
	if err != nil {
		return ports.PixChargeResult{}, &Error{Op: op, sentinel: shared.ErrUnavailable}
	}
	var received int64
	for _, r := range b.Pix {
		v, err := parseAmountCents(r.Valor)
		if err != nil {
			return ports.PixChargeResult{}, &Error{Op: op, sentinel: shared.ErrUnavailable}
		}
		received += v
	}
	copiaECola := b.PixCopiaECola
	if copiaECola == "" {
		copiaECola = b.Brcode
	}
	location := b.Location
	if location == "" {
		location = b.Loc.Location
	}
	return ports.PixChargeResult{
		TxID:                b.TxID,
		Status:              b.Status,
		QRCodePayload:       copiaECola,
		QRCodeLocation:      location,
		ExpiresAt:           p.expiresAt(b.Calendario),
		ExpectedAmountCents: expected,
		ReceivedAmountCents: received,
	}, nil
}

func (p *Provider) expiresAt(c pixCalendario) time.Time {
	if c.Expiracao <= 0 {
		return time.Time{}
	}
	base := p.now()
	if c.Criacao != "" {
		if t, err := time.Parse(time.RFC3339, c.Criacao); err == nil {
			base = t
		}
	}
	return base.Add(time.Duration(c.Expiracao) * time.Second)
}

// formatAmount renders cents as the BACEN decimal string ("12.34").
func formatAmount(cents int64) string {
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

// parseAmountCents parses a BACEN decimal string ("12.34") into cents, strictly.
func parseAmountCents(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	intPart, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i+1:]
	}
	if intPart == "" || len(frac) > 2 {
		return 0, fmt.Errorf("malformed amount %q", s)
	}
	ip, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil || ip < 0 || ip > maxAmountReais {
		return 0, fmt.Errorf("malformed amount %q", s)
	}
	var fp int64
	if frac != "" {
		for len(frac) < 2 {
			frac += "0"
		}
		if fp, err = strconv.ParseInt(frac, 10, 64); err != nil || fp < 0 {
			return 0, fmt.Errorf("malformed amount %q", s)
		}
	}
	return ip*100 + fp, nil
}
