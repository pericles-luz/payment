package nfse

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/nfse/custody"
)

// minCompetenciaYear is the earliest competência the ADN accepts. The NFS-e
// Nacional went live in 2023; anything before that is a client input error.
const minCompetenciaYear = 2023

// Competencia is the date a DPS refers to (dCompet). Day zero means "the
// month" and renders as its first day; a non-zero Day is an exact date — e.g.
// the emission date, which is how the portal nacional fills it in.
type Competencia struct {
	Year  int
	Month int
	Day   int
}

func (c Competencia) valid(now time.Time) bool {
	if c.Month < 1 || c.Month > 12 {
		return false
	}
	// A competência in a future calendar year cannot exist; the current year is
	// the upper bound (a MEI may declare an earlier month of the current year).
	if c.Year < minCompetenciaYear || c.Year > now.Year() {
		return false
	}
	if c.Day == 0 {
		return true
	}
	d := c.date()
	if d.Day() != c.Day || d.Month() != time.Month(c.Month) {
		return false // 31/02 and the like
	}
	// dCompet after the emission date is rejected by the Sefin.
	today := now.In(brt)
	return !d.After(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC))
}

// date returns dCompet: the exact day, or the first day of the month.
func (c Competencia) date() time.Time {
	day := c.Day
	if day == 0 {
		day = 1
	}
	return time.Date(c.Year, time.Month(c.Month), day, 0, 0, 0, 0, time.UTC)
}

// CompetenciaOn is the competência of the calendar day of t in Brasília time —
// the emission date, the portal nacional's default.
func CompetenciaOn(t time.Time) Competencia {
	b := t.In(brt)
	return Competencia{Year: b.Year(), Month: int(b.Month()), Day: b.Day()}
}

// DPS is the Declaração de Prestação de Serviços aggregate — the fiscal
// document the provider emits per service. It is validated on construction so an
// invalid DPS can never be marshalled or signed. It is pure data: no transport,
// storage, or crypto concerns leak in here.
type DPS struct {
	// EmitterCNPJ is the normalised CNPJ of the service provider. Modelo B
	// requires it to be the CNPJ the custodied certificate was imported for
	// (enforced by the Emitter service, not here).
	EmitterCNPJ string
	// Series / Number identify the DPS within the emitter's sequence.
	Series string
	Number string
	// EmittedAt is the DPS emission instant (dhEmi).
	EmittedAt time.Time
	// Competencia is the service month (dCompet).
	Competencia Competencia
	// MunicipalityCode is the 7-digit IBGE code of the place of provision
	// (cLocPrestacao).
	MunicipalityCode string
	// Description is the discriminação do serviço (xDescServ).
	Description string
	// ServiceValueCents is the service value in cents (vServ), strictly
	// positive.
	ServiceValueCents int64
	// Environment is the ADN environment tag (tpAmb): 2 = homologação (this
	// round), 1 = produção (GA only).
	Environment Environment
	// Layout is the schema version; empty means Layout101.
	Layout Layout
	// EmitterMunicipalityCode is the 7-digit IBGE code of the emitting
	// establishment (cLocEmi); it also forms the DPS Id.
	EmitterMunicipalityCode string
	// ServiceCode is the national taxation code of the service (cTribNac,
	// 6 digits: LC 116 item + subitem + desdobro, e.g. 010501).
	ServiceCode string
	// EmitterRegistration is the município's registration of the emitter (IM);
	// empty omits it. The Sefin demands it when the emitter is in the
	// município's CNC (E0116) and refuses it otherwise (E0120).
	EmitterRegistration string
	// Regime is the emitter's Simples Nacional situation (opSimpNac).
	Regime SimplesNacional
	// SpecialRegime is the município's special ISS regime (regEspTrib).
	SpecialRegime SpecialRegime
	// ISSRateBps is pAliq in basis points; zero omits it. Only a não optante
	// informs it, and only where the município's agreement is not active
	// (E0617/E0619).
	ISSRateBps int
	// ApproxTaxes is pTotTrib, mandatory for a não optante (E0713 forbids it
	// the "not informed" indicator) and nil otherwise.
	ApproxTaxes *ApproxTaxes
	// IBSCBS is the IBS/CBS group; nil omits it.
	IBSCBS *IBSCBS
	// SimplesTaxRateBps is pTotTribSN — the approximate total tax rate of the
	// company's Simples Nacional bracket, in basis points (600 = 6,00%).
	// Required for ME/EPP (E0712 forbids indTotTrib), forbidden for MEI
	// (E0710).
	SimplesTaxRateBps int
	// Tomador is the service taker (toma); nil omits the group.
	Tomador *Tomador
	// MunicipalServiceCode is cTribMun (3 digits), the município's own
	// subdivision of the national code; empty omits it.
	MunicipalServiceCode string
	// NBSCode is cNBS (9 digits, Nomenclatura Brasileira de Serviços); empty
	// omits it.
	NBSCode string
}

// Tomador is the service taker (DPS toma). Document is a CPF (11 digits) or a
// CNPJ (14 digits); Name is the razão social / nome (xNome); Email is optional.
type Tomador struct {
	Document string
	Name     string
	Email    string
}

const (
	maxTomadorName  = 300 // TSRazaoSocial
	maxTomadorEmail = 80  // TSEmail
	maxRegistration = 15  // TSInscMun
)

// normalize validates t and returns a copy with the document stripped of
// punctuation and the text fields trimmed.
func (t Tomador) normalize() (Tomador, error) {
	doc := custody.NormalizeCNPJ(t.Document)
	name := strings.TrimSpace(t.Name)
	email := strings.TrimSpace(t.Email)
	if (!cpfShapeRe.MatchString(doc) && !cnpjShapeRe.MatchString(doc)) || name == "" || len([]rune(name)) > maxTomadorName ||
		len(email) > maxTomadorEmail || (email != "" && !strings.Contains(email, "@")) {
		return Tomador{}, ErrInvalidTomador
	}
	return Tomador{Document: doc, Name: name, Email: email}, nil
}

// SimplesNacional is the emitter's situation in the Simples Nacional
// (DPS prest/regTrib/opSimpNac).
type SimplesNacional int

const (
	// SimplesNone is opSimpNac=1, não optante: a company outside the Simples
	// (Lucro Presumido, Lucro Real) or a natural person with a CNPJ (natureza
	// jurídica 413-8).
	SimplesNone SimplesNacional = 1
	// SimplesMEI is opSimpNac=2, the default.
	SimplesMEI SimplesNacional = 2
	// SimplesMEEPP is opSimpNac=3, micro or small company in the Simples,
	// with taxes collected through the Simples (regApTribSN=1).
	SimplesMEEPP SimplesNacional = 3
)

// SpecialRegime is the município's special ISS regime (regEspTrib).
type SpecialRegime int

const (
	// SpecialNone is regEspTrib=0, the default.
	SpecialNone SpecialRegime = 0
	// SpecialAutonomous is regEspTrib=5, profissional autônomo (fixed ISS). The
	// município must have the provider registered as such (E0176).
	SpecialAutonomous SpecialRegime = 5
	// SpecialProfessionals is regEspTrib=6, sociedade de profissionais.
	SpecialProfessionals SpecialRegime = 6
)

// ApproxTaxes is the approximate tax burden printed on the note (pTotTrib, Lei
// 12.741/2012), in basis points of the service value.
type ApproxTaxes struct {
	FederalBps   int
	StateBps     int
	MunicipalBps int
}

func (a ApproxTaxes) valid() bool {
	for _, bps := range []int{a.FederalBps, a.StateBps, a.MunicipalBps} {
		if bps < 0 || bps > 10000 {
			return false
		}
	}
	return true
}

// IBSCBS classifies the operation for IBS and CBS. The government computes the
// amounts from it; the DPS carries none.
type IBSCBS struct {
	// Classification is cClassTrib (6 digits). Its first three are the CST.
	Classification string
	// OperationCode is cIndOp (6 digits). It must be absent when the
	// classification is not taxed (E0859) and present when it is (E0860).
	OperationCode string
}

func (i IBSCBS) valid() bool {
	return serviceCodeRe.MatchString(i.Classification) &&
		(i.OperationCode == "" || serviceCodeRe.MatchString(i.OperationCode))
}

// maxISSRateBps is the legal ceiling of the ISS, 5% (E0595).
const maxISSRateBps = 500

// maxSimplesTaxRateBps keeps pTotTribSN inside TSDec2V2 (< 100,00%).
const maxSimplesTaxRateBps = 9999

// dhEmiSkew backdates dhEmi: the Sefin rejects a DPS whose emission instant is
// after its own processing instant (E0008), so a clock a few seconds ahead of
// the government's would refuse every emission.
const dhEmiSkew = time.Minute

var (
	seriesRe      = regexp.MustCompile(`^0{0,4}\d{1,5}$`)
	numberRe      = regexp.MustCompile(`^[1-9][0-9]{0,14}$`)
	serviceCodeRe = regexp.MustCompile(`^[0-9]{6}$`)
	tribMunRe     = regexp.MustCompile(`^[0-9]{3}$`)
	nbsRe         = regexp.MustCompile(`^[0-9]{9}$`)
	cpfShapeRe    = regexp.MustCompile(`^[0-9]{11}$`)
	cnpjShapeRe   = regexp.MustCompile(`^[0-9A-Z]{12}[0-9]{2}$`)
)

// Layout is the version of the DPS schema. The Sefin accepts exactly one per
// endpoint.
type Layout string

const (
	// Layout101 is what the current production endpoint validates; it is the
	// zero value's meaning.
	Layout101 Layout = "1.01"
	// Layout102 is NT 009 v1.02: the only one accepted in produção restrita
	// since 07/12/2026 and by the production /v2 endpoints.
	Layout102 Layout = "1.02"
)

// ParseLayout validates a configured layout.
func ParseLayout(s string) (Layout, error) {
	switch l := Layout(s); l {
	case Layout101, Layout102:
		return l, nil
	}
	return "", fmt.Errorf("nfse: unknown DPS layout %q", s)
}

// Environment is the ADN tpAmb tag.
type Environment int

const (
	// EnvHomologacao is tpAmb=2 — the only environment this round targets.
	EnvHomologacao Environment = 2
	// EnvProducao is tpAmb=1 — GA only, gated on the KMS work.
	EnvProducao Environment = 1
)

// NewDPSParams carries the inputs for NewDPS. now is injectable for
// deterministic tests; when zero, EmittedAt/validation use the given clock.
type NewDPSParams struct {
	EmitterCNPJ       string
	Series            string
	Number            string
	Competencia       Competencia
	MunicipalityCode  string
	Description       string
	ServiceValueCents int64
	Environment       Environment
	Now               time.Time
	// EmitterMunicipalityCode defaults to MunicipalityCode.
	EmitterMunicipalityCode string
	ServiceCode             string
	// Regime defaults to SimplesMEI.
	Regime SimplesNacional
	// SimplesTaxRateBps is required for ME/EPP and must be zero otherwise.
	SimplesTaxRateBps int
	// EmitterRegistration (IM) is optional.
	EmitterRegistration string
	// SpecialRegime, ISSRateBps and ApproxTaxes are for a não optante only, which
	// requires ApproxTaxes and IBSCBS.
	SpecialRegime SpecialRegime
	ISSRateBps    int
	ApproxTaxes   *ApproxTaxes
	// IBSCBS requires NBSCode (E0322).
	IBSCBS *IBSCBS
	// Tomador is optional.
	Tomador *Tomador
	// MunicipalServiceCode (cTribMun, 3 digits) and NBSCode (cNBS, 9 digits)
	// are optional; punctuation is ignored.
	MunicipalServiceCode string
	NBSCode              string
}

// NewDPS builds and validates a DPS aggregate. It enforces the aggregate
// invariants (competência range, positive value, non-empty description, valid
// municipality) and returns a typed error on the first violation. The
// emitter-equals-certificate-holder invariant is enforced one layer up, in the
// Emitter service, where the certificate metadata is available.
func NewDPS(p NewDPSParams) (*DPS, error) {
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	emitter := custody.NormalizeCNPJ(p.EmitterCNPJ)
	if !cnpjShapeRe.MatchString(emitter) {
		return nil, ErrEmptyEmitter
	}
	if !p.Competencia.valid(now) {
		return nil, ErrInvalidCompetencia
	}
	if p.ServiceValueCents <= 0 {
		return nil, ErrNonPositiveValue
	}
	if strings.TrimSpace(p.Description) == "" {
		return nil, ErrEmptyDescription
	}
	if len(onlyDigits(p.MunicipalityCode)) != 7 {
		return nil, ErrInvalidMunicipality
	}
	emitMun := onlyDigits(p.EmitterMunicipalityCode)
	if emitMun == "" {
		emitMun = onlyDigits(p.MunicipalityCode)
	}
	if len(emitMun) != 7 {
		return nil, ErrInvalidMunicipality
	}
	if !seriesRe.MatchString(p.Series) || !numberRe.MatchString(p.Number) {
		return nil, ErrInvalidSeriesNumber
	}
	service := onlyDigits(p.ServiceCode)
	if !serviceCodeRe.MatchString(service) {
		return nil, ErrInvalidServiceCode
	}
	regime := p.Regime
	if regime == 0 {
		regime = SimplesMEI
	}
	switch regime {
	case SimplesMEI:
		if p.SimplesTaxRateBps != 0 {
			return nil, ErrInvalidSimplesTaxRate
		}
	case SimplesMEEPP:
		if p.SimplesTaxRateBps <= 0 || p.SimplesTaxRateBps > maxSimplesTaxRateBps {
			return nil, ErrInvalidSimplesTaxRate
		}
	case SimplesNone:
		if p.SimplesTaxRateBps != 0 {
			return nil, ErrInvalidSimplesTaxRate
		}
		if p.ApproxTaxes == nil || !p.ApproxTaxes.valid() {
			return nil, ErrInvalidApproxTaxes
		}
		if p.IBSCBS == nil { // mandatory since 01/10/2026 (E0855)
			return nil, ErrInvalidIBSCBS
		}
	default:
		return nil, ErrInvalidRegime
	}
	switch p.SpecialRegime {
	case SpecialNone, SpecialAutonomous, SpecialProfessionals:
	default:
		return nil, ErrInvalidSpecialRegime
	}
	if regime != SimplesNone {
		if p.SpecialRegime != SpecialNone { // E0174, E0175
			return nil, ErrInvalidSpecialRegime
		}
		if p.ApproxTaxes != nil {
			return nil, ErrInvalidApproxTaxes
		}
	}
	if p.ISSRateBps < 0 || p.ISSRateBps > maxISSRateBps ||
		(p.ISSRateBps != 0 && (regime != SimplesNone || p.SpecialRegime != SpecialNone)) { // E0600, E0604, E0625
		return nil, ErrInvalidISSRate
	}
	im := strings.TrimSpace(p.EmitterRegistration)
	if len([]rune(im)) > maxRegistration {
		return nil, ErrInvalidRegistration
	}
	tribMun := onlyDigits(p.MunicipalServiceCode)
	if tribMun != "" && !tribMunRe.MatchString(tribMun) {
		return nil, ErrInvalidServiceCode
	}
	nbs := onlyDigits(p.NBSCode)
	if nbs != "" && !nbsRe.MatchString(nbs) {
		return nil, ErrInvalidNBS
	}
	if p.IBSCBS != nil {
		if !p.IBSCBS.valid() {
			return nil, ErrInvalidIBSCBS
		}
		if nbs == "" {
			return nil, ErrInvalidNBS
		}
	}
	var toma *Tomador
	if p.Tomador != nil {
		t, err := p.Tomador.normalize()
		if err != nil {
			return nil, err
		}
		toma = &t
	}
	env := p.Environment
	if env == 0 {
		env = EnvHomologacao
	}
	return &DPS{
		EmitterCNPJ:       emitter,
		Series:            p.Series,
		Number:            p.Number,
		EmittedAt:         now.UTC().Add(-dhEmiSkew),
		Competencia:       p.Competencia,
		MunicipalityCode:  onlyDigits(p.MunicipalityCode),
		Description:       strings.TrimSpace(p.Description),
		ServiceValueCents: p.ServiceValueCents,
		Environment:       env,

		EmitterMunicipalityCode: emitMun,
		ServiceCode:             service,
		Regime:                  regime,
		EmitterRegistration:     im,
		SpecialRegime:           p.SpecialRegime,
		ISSRateBps:              p.ISSRateBps,
		ApproxTaxes:             p.ApproxTaxes,
		IBSCBS:                  p.IBSCBS,
		SimplesTaxRateBps:       p.SimplesTaxRateBps,
		Tomador:                 toma,
		MunicipalServiceCode:    tribMun,
		NBSCode:                 nbs,
	}, nil
}

// onlyDigits strips every non-digit rune from s.
func onlyDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
