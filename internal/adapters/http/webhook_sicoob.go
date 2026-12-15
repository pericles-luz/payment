package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/ia-dev-sindireceita/payment/internal/app"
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
// One notification may carry several PIX. Each distinct txid is settled; a PIX
// without txid (a transfer straight to the key, no charge behind it) has nothing
// to reconcile and is acknowledged.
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

	ctx := bankctx.WithBankID(r.Context(), ports.BankIDSicoob)
	seen := map[string]bool{}
	var keys []string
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
		if err := s.webhooks.HandlePaymentEvent(ctx, app.PaymentEvent{
			TenantID: id.TenantID, TxID: txid, EventKey: eventKey,
			ClaimsSettlement: true,
		}); err != nil {
			// A failure answers non-2xx so the Sicoob redelivers the whole
			// notification; the txids already settled are deduplicated then.
			s.logWebhookReject(r.Context(), ports.BankIDSicoob, id.TenantID, "handler_failed", raw, err)
			writeDomainError(w, r, err)
			return
		}
		keys = append(keys, eventKey)
	}
	if len(keys) == 0 {
		s.logWebhookAccepted(r.Context(), ports.BankIDSicoob, id.TenantID, "sicoob-pix|sem-txid", raw)
	}
	for _, k := range keys {
		s.logWebhookAccepted(r.Context(), ports.BankIDSicoob, id.TenantID, k, raw)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}
