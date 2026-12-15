package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ia-dev-sindireceita/payment/internal/app"
	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/platform/bankctx"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// sicoobWebhookNotification is the BACEN PIX v2 notification the Sicoob POSTs:
// {"pix":[{"endToEndId","txid","valor","chave","horario",...}]}. Only the ids are
// read — amount and status come from re-reading the charge at the Sicoob, never
// from this unsigned body.
type sicoobWebhookNotification struct {
	Pix []pixReceived `json:"pix"`
}

// handleSicoobWebhook receives a Sicoob PIX notification on a tenant's opaque
// callback URL (/webhooks/sicoob/{tenantRef}, with or without the "/pix" suffix the
// BACEN contract appends). The security posture is the C6 receiver's: the tenant
// comes from the authenticated ref, the body is size-capped, and every settlement
// goes through the app layer's dedup + reconcile-before-settle. The difference is
// the bank: the context is stamped with sicoob, so the reconcile re-reads the
// charge at the Sicoob.
//
// One notification may carry several PIX, and EVERY distinct txid is attempted: one
// failing PIX must not keep the others from settling. What is not ours is
// acknowledged rather than retried — a PIX without txid (straight to the key) and a
// txid this gateway never created (a charge the cooperado made in the Sicoob's own
// channels, on the same key): neither has anything here to settle, and answering
// an error would make the Sicoob redeliver it, and its companions, until it gives
// up. Any other failure answers non-2xx after the whole batch, so the Sicoob
// redelivers; what already settled is deduplicated then.
//
// The ref is per tenant, not per bank, so it is also checked that the tenant
// receives by Sicoob at all; otherwise the same uniform 401 as an unknown ref.
func (s *Server) handleSicoobWebhook(w http.ResponseWriter, r *http.Request) {
	id, raw, ok := s.readAuthenticatedWebhook(w, r, ports.BankIDSicoob)
	if !ok {
		return
	}
	var note sicoobWebhookNotification
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&note); err != nil {
		s.logWebhookReject(r.Context(), ports.BankIDSicoob, id.TenantID, "decode_failed", raw, err)
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if dec.More() {
		s.logWebhookReject(r.Context(), ports.BankIDSicoob, id.TenantID, "trailing_data", raw, nil)
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(note.Pix) == 0 {
		s.logWebhookReject(r.Context(), ports.BankIDSicoob, id.TenantID, "unresolved_shape", raw, nil)
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if s.bankResolver != nil {
		if _, err := s.bankResolver.Resolve(r.Context(), id.TenantID, ports.BankIDSicoob); err != nil {
			s.logWebhookReject(r.Context(), ports.BankIDSicoob, id.TenantID, "bank_not_configured", raw, nil)
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
	}

	ctx := bankctx.WithBankID(r.Context(), ports.BankIDSicoob)
	seen := map[string]bool{}
	var keys []string
	var firstErr error
	for _, p := range note.Pix {
		txid := strings.TrimSpace(p.TxID)
		if txid == "" || seen[txid] {
			continue
		}
		seen[txid] = true
		// The label keeps a Sicoob event from ever colliding with a C6 one in the
		// anti-replay store; the end-to-end id separates two payments of the same
		// charge (cobv/recurring), while an exact redelivery collapses.
		eventKey := txid + "|sicoob-pix|" + strings.TrimSpace(p.EndToEndID)
		err := s.webhooks.HandlePaymentEvent(ctx, app.PaymentEvent{
			TenantID: id.TenantID, TxID: txid, EventKey: eventKey,
			ClaimsSettlement: true,
		})
		switch {
		case err == nil:
			keys = append(keys, eventKey)
		case errors.Is(err, shared.ErrNotFound):
			// Not a charge of this gateway (or unknown at the Sicoob): nothing to
			// settle. Logged with the body, acknowledged.
			slog.WarnContext(r.Context(), "webhook: PIX de cobrança desconhecida, reconhecido sem liquidar",
				slog.String("bank", ports.BankIDSicoob), slog.String("tenant", id.TenantID),
				slog.String("tx_id", txid), slog.String("error", err.Error()))
		default:
			s.logWebhookReject(r.Context(), ports.BankIDSicoob, id.TenantID, "handler_failed", raw, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		writeDomainError(w, r, firstErr)
		return
	}
	if len(keys) == 0 {
		s.logWebhookAccepted(r.Context(), ports.BankIDSicoob, id.TenantID, "sicoob-pix|sem-txid", raw)
	}
	for _, k := range keys {
		s.logWebhookAccepted(r.Context(), ports.BankIDSicoob, id.TenantID, k, raw)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}
