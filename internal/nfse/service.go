package nfse

import (
	"context"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/nfse/custody"
)

// Receipt is the ADN's response to a successful transmission.
type Receipt struct {
	// ChaveAcesso is the NFS-e access key (50 digits).
	ChaveAcesso string
	// NFSeNumber is the ADN-assigned NFS-e number.
	NFSeNumber string
	// XML is the returned NFS-e XML (may be empty in homologation).
	XML []byte
}

// Transmitter delivers a signed DPS to the ADN over mTLS and parses the
// response. A business rejection is returned as *BusinessError; a
// connection/TLS/parse failure as *TransportError. It NEVER returns a nil error
// with an unparsed body. internal/nfse/adn implements it.
type Transmitter interface {
	Transmit(ctx context.Context, companyID string, signedDPS []byte) (Receipt, error)
	// Find returns the NFS-e the ADN issued for the DPS dpsID, or ErrNotFound
	// when the ADN states that none exists. Any other failure is an error: "could
	// not ask" must never read as "was not issued". The receipt carries the XML.
	Find(ctx context.Context, companyID, dpsID string) (Receipt, error)
}

// Sequencer hands out DPS numbers (nDPS) for an emitter CNPJ + série. The
// number must be unique per (CNPJ, série): the Sefin dedupes on the DPS Id,
// which embeds it. Several callers may emit for the same CNPJ, so the
// numbering belongs to the emitter, not to the client. A gap (a number taken
// by an attempt that failed before transmission) is harmless.
type Sequencer interface {
	NextDPSNumber(ctx context.Context, emitterCNPJ, series string) (int64, error)
}

// reservationTTL bounds how long a pending Idempotency-Key reservation blocks
// retries. It must exceed the worst-case Emit (emitTimeout + saveTimeout); past
// it the holder is presumed gone and a retry may take the key over. A takeover
// first asks the ADN whether the earlier DPS became an NFS-e, and otherwise
// re-sends the same DPS number, so it cannot issue a second one.
const reservationTTL = 2 * time.Minute

// emitTimeout bounds an emission, detached from the caller's context: a client
// that hangs up, or a router timeout, must not abandon a DPS mid-transmission.
const emitTimeout = 90 * time.Second

// saveTimeout bounds recording the ADN's answer, on its own budget so that a
// slow ADN cannot cost us the record of an NFS-e it did issue.
const saveTimeout = 10 * time.Second

// Emitter is the NFS-e emission use-case. It orchestrates the custody ports
// (CertStore for the public chain + metadata, FiscalSigner for the private-key
// operations), the DPS assembly/signing, the Transmitter, and the Store. No
// private-key material ever crosses into this type.
type Emitter struct {
	certs  custody.CertStore
	signer custody.FiscalSigner
	tx     Transmitter
	store  Store
	env    Environment
	layout Layout
	seq    Sequencer

	now   func() time.Time
	newID func() string
}

// EmitterOption configures an Emitter.
type EmitterOption func(*Emitter)

// WithClock overrides the emitter clock (test hook).
func WithClock(now func() time.Time) EmitterOption {
	return func(e *Emitter) { e.now = now }
}

// WithIDGen overrides the emission ID generator (test hook).
func WithIDGen(gen func() string) EmitterOption {
	return func(e *Emitter) { e.newID = gen }
}

// WithEnvironment overrides the ADN environment tag (defaults to homologação).
func WithEnvironment(env Environment) EmitterOption {
	return func(e *Emitter) { e.env = env }
}

// WithLayout sets the DPS schema version (defaults to Layout101).
func WithLayout(l Layout) EmitterOption {
	return func(e *Emitter) { e.layout = l }
}

// WithSequencer makes the emitter assign the DPS number when the command
// carries none.
func WithSequencer(seq Sequencer) EmitterOption {
	return func(e *Emitter) { e.seq = seq }
}

// NewEmitter wires the emitter. certs, signer, tx, and store are required.
func NewEmitter(certs custody.CertStore, signer custody.FiscalSigner, tx Transmitter, store Store, opts ...EmitterOption) *Emitter {
	e := &Emitter{
		certs:  certs,
		signer: signer,
		tx:     tx,
		store:  store,
		env:    EnvHomologacao,
		now:    time.Now,
		newID:  newEmissionID,
	}
	for _, o := range opts {
		o(e)
	}
	return e
}

// EmitCommand is the validated input to Emit. The web boundary builds it after
// authenticating, validating, and resolving the tenant.
type EmitCommand struct {
	// CompanyID is the tenant that owns the custodied certificate.
	CompanyID string
	// TenantID owns the resulting emission record.
	TenantID string
	// IdempotencyKey, when set, dedupes retries.
	IdempotencyKey string
	// EmitterCNPJ is the service provider. Must be the CNPJ the certificate was
	// imported for (Modelo B invariant).
	EmitterCNPJ string
	Series      string
	// Number is the DPS number; empty means "assign one" (WithSequencer).
	Number      string
	Competencia Competencia
	// MunicipalityCode is the 7-digit IBGE code of the place of provision.
	MunicipalityCode string
	Description      string
	// ServiceValueCents is the service value in cents.
	ServiceValueCents int64
	// ServiceCode is the national taxation code (cTribNac, 6 digits).
	ServiceCode string
	// Regime is the emitter's Simples Nacional situation; zero means MEI.
	Regime SimplesNacional
	// SimplesTaxRateBps is pTotTribSN in basis points; ME/EPP only.
	SimplesTaxRateBps int
	// EmitterRegistration, SpecialRegime, ISSRateBps, ApproxTaxes and IBSCBS:
	// see NewDPSParams.
	EmitterRegistration string
	SpecialRegime       SpecialRegime
	ISSRateBps          int
	ApproxTaxes         *ApproxTaxes
	IBSCBS              *IBSCBS
	// EmitterMunicipalityCode is the emitting establishment's IBGE code
	// (cLocEmi); empty means MunicipalityCode.
	EmitterMunicipalityCode string
	// Tomador is the service taker; nil omits it.
	Tomador *Tomador
	// MunicipalServiceCode (cTribMun) and NBSCode (cNBS) are optional.
	MunicipalServiceCode string
	NBSCode              string
}

// Emit assembles, signs, and transmits a DPS, persists the result, and returns
// the stored emission. It is idempotent: a prior emission for
// (TenantID, IdempotencyKey) is returned unchanged without re-transmitting,
// and a concurrent request with the same key gets ErrEmissionInFlight instead
// of transmitting a second DPS.
//
// Fail-closed order: idempotency reservation → certificate present & not expired →
// emitter equals certificate holder → aggregate invariants → sign → transmit.
// A business rejection from the ADN is persisted as a rejected emission AND
// returned as *BusinessError so the boundary can answer 422 while still
// exposing the record via GET /{id}.
func (e *Emitter) Emit(ctx context.Context, cmd EmitCommand) (em Emission, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), emitTimeout)
	defer cancel()
	now := e.now().UTC()
	id := e.newID()
	// "01" and "1" build the same DPS Id, so they must share one numbering.
	if s := strings.TrimLeft(cmd.Series, "0"); s != "" {
		cmd.Series = s
	}

	var stale Emission
	sent := false // the DPS may have reached the ADN
	if cmd.IdempotencyKey != "" {
		prior, reserved, rerr := e.store.Reserve(ctx, Emission{
			ID:                id,
			TenantID:          cmd.TenantID,
			IdempotencyKey:    cmd.IdempotencyKey,
			EmitterCNPJ:       cmd.EmitterCNPJ,
			Competencia:       cmd.Competencia,
			ServiceValueCents: cmd.ServiceValueCents,
			Status:            StatusPending,
			CreatedAt:         now,
		}, now.Add(-reservationTTL))
		if rerr != nil {
			return Emission{}, rerr
		}
		if !reserved {
			return prior, nil
		}
		stale = prior // non-zero only when a crashed reservation was taken over
		// Free the key for a retry only while no DPS can have reached the ADN.
		// After that the reservation stays, pinning the DPS number, whatever the
		// failure: a timeout does not say whether the NFS-e was issued.
		defer func() {
			if err != nil && !sent && stale.Number == "" {
				ctx, cancel := saveContext(ctx)
				defer cancel()
				_ = e.store.Release(ctx, cmd.TenantID, cmd.IdempotencyKey, id)
			}
		}()
	}

	chain, meta, err := e.certificate(ctx, cmd.CompanyID, cmd.EmitterCNPJ, now)
	if err != nil {
		return Emission{}, err
	}

	// An earlier attempt left without an answer: ask before sending anything.
	foreign := false // the stale number belongs to someone else's NFS-e
	if stale.DPSID != "" {
		found, ferr := e.adopt(ctx, cmd.CompanyID, stale, id, now)
		switch {
		case ferr == nil:
			return found, nil
		case errors.Is(ferr, errForeignDPS):
			foreign = true
		case !errors.Is(ferr, ErrNotFound):
			return Emission{}, ferr
		}
	}
	if stale.Competencia != (Competencia{}) && stale.Number != "" && !foreign {
		// The default competência is "today": a retry past midnight must still
		// describe the DPS already sent.
		cmd.Competencia = stale.Competencia
	}

	number := cmd.Number
	assign := number == ""
	if assign {
		if e.seq == nil {
			return Emission{}, ErrNoNumber
		}
		number = "1" // placeholder: validate before consuming a real number
	}
	dps, err := NewDPS(NewDPSParams{
		EmitterCNPJ:       cmd.EmitterCNPJ,
		Series:            cmd.Series,
		Number:            number,
		Competencia:       cmd.Competencia,
		MunicipalityCode:  cmd.MunicipalityCode,
		Description:       cmd.Description,
		ServiceValueCents: cmd.ServiceValueCents,
		Environment:       e.env,
		Now:               now,

		ServiceCode:             cmd.ServiceCode,
		Regime:                  cmd.Regime,
		SimplesTaxRateBps:       cmd.SimplesTaxRateBps,
		EmitterRegistration:     cmd.EmitterRegistration,
		SpecialRegime:           cmd.SpecialRegime,
		ISSRateBps:              cmd.ISSRateBps,
		ApproxTaxes:             cmd.ApproxTaxes,
		IBSCBS:                  cmd.IBSCBS,
		EmitterMunicipalityCode: cmd.EmitterMunicipalityCode,
		Tomador:                 cmd.Tomador,
		MunicipalServiceCode:    cmd.MunicipalServiceCode,
		NBSCode:                 cmd.NBSCode,
	})
	if err != nil {
		return Emission{}, err
	}
	if dps.IBSCBS != nil && e.layout != Layout102 {
		return Emission{}, ErrLayoutUnsupported
	}
	dps.Layout = e.layout
	if stale.DPSID != "" && !foreign {
		// The ADN has no NFS-e for the earlier DPS yet, but it may still be
		// processing it. Only the same document may be sent again: another one
		// would hide the first and could end up as a second NFS-e.
		again := *dps
		again.Number = stale.Number
		doc := ""
		if dps.Tomador != nil {
			doc = dps.Tomador.Document
		}
		if dpsID(&again) != stale.DPSID || dps.ServiceValueCents != stale.ServiceValueCents || doc != stale.TomadorDocument {
			return Emission{}, ErrKeyReused
		}
	}

	base := Emission{
		ID:                id,
		TenantID:          cmd.TenantID,
		IdempotencyKey:    cmd.IdempotencyKey,
		EmitterCNPJ:       dps.EmitterCNPJ,
		Competencia:       dps.Competencia,
		ServiceValueCents: dps.ServiceValueCents,
		Series:            dps.Series,
		CreatedAt:         now,
	}
	if dps.Tomador != nil {
		base.TomadorDocument = dps.Tomador.Document
		base.TomadorName = dps.Tomador.Name
	}

	if assign {
		switch {
		case !foreign && stale.Number != "" && stale.Series == dps.Series && stale.EmitterCNPJ == dps.EmitterCNPJ:
			// Re-send the same number: if the earlier attempt is still being
			// processed, the Sefin dedupes it instead of issuing a second NFS-e.
			dps.Number = stale.Number
		default:
			n, serr := e.seq.NextDPSNumber(ctx, dps.EmitterCNPJ, dps.Series)
			if serr != nil {
				return Emission{}, serr
			}
			dps.Number = strconv.FormatInt(n, 10)
			if !numberRe.MatchString(dps.Number) {
				return Emission{}, ErrInvalidSeriesNumber
			}
		}
		if cmd.IdempotencyKey != "" {
			// Pin the number on the reservation before transmitting.
			pending := base
			pending.Status = StatusPending
			pending.Number = dps.Number
			pending.DPSID = dpsID(dps)
			if serr := e.store.Save(ctx, pending); serr != nil {
				return Emission{}, serr
			}
		}
	}
	base.Number = dps.Number

	leaf := chain[0]
	signFn := func(digest []byte) ([]byte, error) {
		return e.signer.SignDigest(ctx, cmd.CompanyID, meta.Serial, digest)
	}
	signed, err := Sign(dps, signFn, leaf.Raw)
	if err != nil {
		return Emission{}, err
	}

	base.DPSID = signed.ID

	sent = true
	receipt, err := e.tx.Transmit(ctx, cmd.CompanyID, signed.XML)
	if err != nil {
		if be, ok := AsBusinessError(err); ok {
			if !foreign && stale.Number != "" && stale.Number == base.Number {
				// Refused as a duplicate? The earlier attempt may have just
				// finished. If we cannot tell, this is not a rejection yet.
				prev := stale
				if prev.DPSID == "" {
					prev = base
				}
				found, ferr := e.adopt(ctx, cmd.CompanyID, prev, id, now)
				if ferr == nil {
					return found, nil
				}
				if !errors.Is(ferr, ErrNotFound) && !errors.Is(ferr, errForeignDPS) {
					return Emission{}, ferr
				}
				if errors.Is(ferr, ErrNotFound) && be.duplicate() {
					// "Already exists" and "not found" at once: the lookup lags.
					return Emission{}, &TransportError{Op: "find_duplicate", Err: ferr}
				}
			}
			rej := base
			rej.Status = StatusRejected
			if len(be.Items) > 0 {
				rej.RejectionCode = be.Items[0].Code
				rej.RejectionMessage = be.Items[0].Message
			}
			// Persist the rejected record so GET /{id} can surface it, then
			// still return the typed business error for the 422.
			if serr := e.record(ctx, rej); serr != nil {
				return Emission{}, serr
			}
			return rej, err
		}
		return Emission{}, err
	}

	ok := authorized(base, receipt)
	if serr := e.record(ctx, ok); serr != nil {
		return Emission{}, serr
	}
	return ok, nil
}

// certificate returns the custodied certificate to sign with for emitterCNPJ.
func (e *Emitter) certificate(ctx context.Context, companyID, emitterCNPJ string, now time.Time) ([]*x509.Certificate, custody.A1Meta, error) {
	chain, meta, err := e.certs.Get(ctx, companyID)
	switch {
	case errors.Is(err, custody.ErrCertNotFound):
		return nil, meta, ErrNoCertificate
	case err != nil:
		return nil, meta, err
	case len(chain) == 0:
		return nil, meta, ErrNoCertificate
	case meta.IsExpired(now):
		return nil, meta, ErrCertExpired
	// Modelo B core invariant: the DPS emitter must be the CNPJ the certificate
	// was imported for.
	case custody.HashCNPJ(emitterCNPJ) != meta.CNPJHash:
		return nil, meta, ErrEmitterMismatch
	}
	return chain, meta, nil
}

func authorized(base Emission, r Receipt) Emission {
	base.Status = StatusAuthorized
	base.ChaveAcesso = r.ChaveAcesso
	base.NFSeNumber = r.NFSeNumber
	base.XML = r.XML
	return base
}

// saveContext is a fresh budget for writes that must survive ctx's end.
func saveContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
}

// record persists the ADN's answer.
func (e *Emitter) record(ctx context.Context, em Emission) error {
	ctx, cancel := saveContext(ctx)
	defer cancel()
	return e.store.Save(ctx, em)
}

// errForeignDPS means the ADN has an NFS-e under our DPS Id that is not ours:
// another system emitted with the same CNPJ, série and number.
var errForeignDPS = errors.New("nfse: DPS number already used by another document")

// adopt records, under the reservation id, the NFS-e the ADN issued for the
// earlier attempt prev. ErrNotFound means the ADN issued none.
func (e *Emitter) adopt(ctx context.Context, companyID string, prev Emission, id string, now time.Time) (Emission, error) {
	receipt, err := e.tx.Find(ctx, companyID, prev.DPSID)
	if err != nil {
		return Emission{}, err
	}
	same, err := sameDocument(receipt.XML, prev)
	if err != nil {
		return Emission{}, err
	}
	if !same {
		return Emission{}, errForeignDPS
	}
	prev.ID = id
	prev.CreatedAt = now
	em := authorized(prev, receipt)
	if err := e.record(ctx, em); err != nil {
		return Emission{}, err
	}
	return em, nil
}

// sameDocument reports whether the NFS-e came from the attempt em: same
// software, competência, value and tomador. A document it cannot read is an
// error, never "someone else's": that answer would issue another NFS-e.
func sameDocument(nfseXML []byte, em Emission) (bool, error) {
	var doc struct {
		App   string `xml:"infNFSe>DPS>infDPS>verAplic"`
		Date  string `xml:"infNFSe>DPS>infDPS>dCompet"`
		Value string `xml:"infNFSe>DPS>infDPS>valores>vServPrest>vServ"`
		CNPJ  string `xml:"infNFSe>DPS>infDPS>toma>CNPJ"`
		CPF   string `xml:"infNFSe>DPS>infDPS>toma>CPF"`
	}
	if err := xml.Unmarshal(nfseXML, &doc); err != nil {
		return false, &TransportError{Op: "read_nfse", Err: err}
	}
	if doc.App == "" || doc.Date == "" || doc.Value == "" {
		return false, &TransportError{Op: "read_nfse", Err: errors.New("the NFS-e does not carry its DPS")}
	}
	return doc.App == verAplic &&
		doc.Date == em.Competencia.date().Format("2006-01-02") &&
		doc.Value == formatValor(em.ServiceValueCents) &&
		doc.CNPJ+doc.CPF == em.TomadorDocument, nil
}

// Status returns a stored emission by id, scoped to tenantID.
func (e *Emitter) Status(ctx context.Context, tenantID, id string) (Emission, error) {
	return e.store.GetByID(ctx, tenantID, id)
}
