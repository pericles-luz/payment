package nfse

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/nfse/custody"
)

// CancelEvent is the code of the "Cancelamento de NFS-e" event.
const CancelEvent = "101101"

// CancelReason is the government's justification code (TSCodJustCanc).
type CancelReason int

const (
	// CancelWrongEmission is an error in the emission.
	CancelWrongEmission CancelReason = 1
	// CancelNotProvided is a service that was not provided.
	CancelNotProvided CancelReason = 2
	// CancelOther is any other reason.
	CancelOther CancelReason = 9
)

const (
	minCancelText = 15 // TSMotivo
	maxCancelText = 255
)

// Codes of a cancellation the ADN already has: another event is linked to the
// NFS-e, or the same event id was received before.
const (
	eventLinkedCode    = "E0840"
	eventDuplicateCode = "E0802"
)

// EventClient registers events of an issued NFS-e. internal/nfse/adn implements
// it. Errors follow Transmitter's rules.
type EventClient interface {
	// SendEvent registers the signed request and returns the event's XML.
	SendEvent(ctx context.Context, companyID, chaveAcesso string, signedRequest []byte) ([]byte, error)
	// FindEvent returns the XML of the first event of that type linked to the
	// NFS-e, or ErrNotFound when the ADN states that there is none.
	FindEvent(ctx context.Context, companyID, chaveAcesso, eventType string) ([]byte, error)
}

// CancelCommand asks for the cancellation of an authorised emission.
type CancelCommand struct {
	// CompanyID is the custody id of the emitter's certificate.
	CompanyID string
	Emission  Emission
	Reason    CancelReason
	Text      string
}

// Cancel registers the cancellation event and returns the emission updated but
// not stored: the caller persists it. It is safe to repeat: the event id is
// fixed by the access key, so the ADN never registers two, and a repetition
// after a lost answer finds the event already there.
func (e *Emitter) Cancel(ctx context.Context, events EventClient, cmd CancelCommand) (Emission, error) {
	em := cmd.Emission
	if em.Status == StatusCancelled {
		return em, nil
	}
	if em.Status != StatusAuthorized || em.ChaveAcesso == "" {
		return Emission{}, ErrNotCancellable
	}
	text := strings.Join(strings.Fields(cmd.Text), " ")
	if n := len([]rune(text)); n < minCancelText || n > maxCancelText {
		return Emission{}, ErrInvalidCancelReason
	}
	switch cmd.Reason {
	case CancelWrongEmission, CancelNotProvided, CancelOther:
	default:
		return Emission{}, ErrInvalidCancelReason
	}

	now := e.now().UTC()
	chain, meta, err := e.certificate(ctx, cmd.CompanyID, em.EmitterCNPJ, now)
	if err != nil {
		return Emission{}, err
	}
	layout := e.layout
	if layout == "" {
		layout = Layout101
	}
	inf, id := marshalCancelRequest(em, e.env, cmd.Reason, text, now.Add(-dhEmiSkew))
	signed, err := signEnveloped("pedRegEvento", layout, inf, id, func(digest []byte) ([]byte, error) {
		return e.signer.SignDigest(ctx, cmd.CompanyID, meta.Serial, digest)
	}, chain[0].Raw)
	if err != nil {
		return Emission{}, err
	}

	event, err := events.SendEvent(ctx, cmd.CompanyID, em.ChaveAcesso, signed.XML)
	if err != nil {
		be, ok := AsBusinessError(err)
		if !ok || !be.has(eventLinkedCode, eventDuplicateCode) {
			return Emission{}, err
		}
		// Something is already linked to the NFS-e. Only a cancellation makes
		// this a success; any other event keeps the refusal.
		found, ferr := events.FindEvent(ctx, cmd.CompanyID, em.ChaveAcesso, CancelEvent)
		if errors.Is(ferr, ErrNotFound) {
			if be.has(eventDuplicateCode) {
				// This very request was received before: the lookup is late.
				return Emission{}, &TransportError{Op: "find_event", Err: fmt.Errorf("event received before and not found yet: %v", err)}
			}
			return Emission{}, err
		}
		if ferr != nil {
			return Emission{}, ferr
		}
		event = found
		// It may be an older cancellation, made elsewhere: what counts is its own
		// date and reason.
		at, reason := cancelEventFacts(found)
		if !at.IsZero() {
			now = at
		}
		if reason != "" {
			text = reason
		}
	}
	em.Status = StatusCancelled
	em.CancelledAt = now
	em.CancelReason = text
	em.CancelXML = event
	return em, nil
}

// cancelEventFacts reads the date and the reason of a registered cancellation.
func cancelEventFacts(event []byte) (time.Time, string) {
	var doc struct {
		Request struct {
			At     string `xml:"dhEvento"`
			Cancel struct {
				Text string `xml:"xMotivo"`
			} `xml:"e101101"`
		} `xml:"infEvento>pedRegEvento>infPedReg"`
	}
	if err := xml.Unmarshal(event, &doc); err != nil {
		return time.Time{}, ""
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(doc.Request.At))
	if err != nil {
		return time.Time{}, ""
	}
	return at.UTC(), strings.TrimSpace(doc.Request.Cancel.Text)
}

// marshalCancelRequest serialises <infPedReg> in canonical form, in the element
// order of TCInfPedReg, and returns it with its Id (TSIdPedRegEvt).
func marshalCancelRequest(em Emission, env Environment, reason CancelReason, text string, at time.Time) ([]byte, string) {
	id := "PRE" + em.ChaveAcesso + CancelEvent
	var b strings.Builder
	fmt.Fprintf(&b, `<infPedReg xmlns="%s" Id="%s">`, nsDPS, id)
	fmt.Fprintf(&b, `<tpAmb>%d</tpAmb>`, int(env))
	fmt.Fprintf(&b, `<verAplic>%s</verAplic>`, verAplic)
	fmt.Fprintf(&b, `<dhEvento>%s</dhEvento>`, at.In(brt).Format("2006-01-02T15:04:05-07:00"))
	fmt.Fprintf(&b, `<CNPJAutor>%s</CNPJAutor>`, custody.NormalizeCNPJ(em.EmitterCNPJ))
	fmt.Fprintf(&b, `<chNFSe>%s</chNFSe>`, em.ChaveAcesso)
	fmt.Fprintf(&b, `<e%s><xDesc>Cancelamento de NFS-e</xDesc><cMotivo>%d</cMotivo><xMotivo>%s</xMotivo></e%s>`,
		CancelEvent, int(reason), xmlEscape(text), CancelEvent)
	b.WriteString(`</infPedReg>`)
	return []byte(b.String()), id
}
