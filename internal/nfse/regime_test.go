package nfse

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

func regimeParams(regime SimplesNacional, rateBps int) NewDPSParams {
	return NewDPSParams{
		EmitterCNPJ:       "47.064.135/0001-84",
		Series:            "1",
		Number:            "42",
		Competencia:       Competencia{Year: 2026, Month: 6},
		MunicipalityCode:  "2507507",
		Description:       "Licenciamento de software",
		ServiceValueCents: 15000,
		ServiceCode:       "010501",
		Regime:            regime,
		SimplesTaxRateBps: rateBps,
		Now:               time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC),
	}
}

func TestNewDPSRegimes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regime  SimplesNacional
		rateBps int
		want    error
	}{
		{"MEI is the default", 0, 0, nil},
		{"MEI", SimplesMEI, 0, nil},
		{"MEI with a Simples rate (E0710)", SimplesMEI, 600, ErrInvalidSimplesTaxRate},
		{"ME/EPP with rate", SimplesMEEPP, 600, nil},
		{"ME/EPP without rate (E0712)", SimplesMEEPP, 0, ErrInvalidSimplesTaxRate},
		{"ME/EPP rate out of TSDec2V2", SimplesMEEPP, 10000, ErrInvalidSimplesTaxRate},
		{"unknown regime", 4, 0, ErrInvalidRegime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewDPS(regimeParams(tc.regime, tc.rateBps))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if err == nil && tc.regime == 0 && d.Regime != SimplesMEI {
				t.Errorf("default regime = %d, want MEI", d.Regime)
			}
		})
	}
}

func TestNewDPSSchemaFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*NewDPSParams)
		want error
	}{
		{"service code with 5 digits", func(p *NewDPSParams) { p.ServiceCode = "01050" }, ErrInvalidServiceCode},
		{"service code missing", func(p *NewDPSParams) { p.ServiceCode = "" }, ErrInvalidServiceCode},
		{"service code formatted is fine", func(p *NewDPSParams) { p.ServiceCode = "01.05.01" }, nil},
		{"number with leading zero", func(p *NewDPSParams) { p.Number = "042" }, ErrInvalidSeriesNumber},
		{"number too long", func(p *NewDPSParams) { p.Number = "1234567890123456" }, ErrInvalidSeriesNumber},
		{"series too long", func(p *NewDPSParams) { p.Series = "123456" }, ErrInvalidSeriesNumber},
		{"series with letters", func(p *NewDPSParams) { p.Series = "A1" }, ErrInvalidSeriesNumber},
		{"emitter municipality malformed", func(p *NewDPSParams) { p.EmitterMunicipalityCode = "123" }, ErrInvalidMunicipality},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := regimeParams(SimplesMEI, 0)
			tc.mut(&p)
			if _, err := NewDPS(p); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestDPSIDLayout pins TSIdDPS: "DPS" + cLocEmi(7) + 2(CNPJ) + CNPJ(14) +
// série(5) + nDPS(15), zero-padded.
func TestDPSIDLayout(t *testing.T) {
	p := regimeParams(SimplesMEI, 0)
	p.EmitterMunicipalityCode = "3550308"
	d, err := NewDPS(p)
	if err != nil {
		t.Fatal(err)
	}
	id := dpsID(d)
	want := "DPS" + "3550308" + "2" + "47064135000184" + "00001" + "000000000000042"
	if id != want {
		t.Errorf("id = %s\nwant %s", id, want)
	}
	if !regexp.MustCompile(`^DPS[0-9]{42}$`).MatchString(id) {
		t.Errorf("id %q does not match TSIdDPS", id)
	}
}

func TestMarshalInfDPSByRegime(t *testing.T) {
	mei, _ := NewDPS(regimeParams(SimplesMEI, 0))
	meepp, _ := NewDPS(regimeParams(SimplesMEEPP, 600))
	meiXML, _ := marshalInfDPS(mei)
	meeppXML, _ := marshalInfDPS(meepp)

	for _, c := range []struct {
		name    string
		xml     string
		want    []string
		notWant []string
	}{
		{"MEI", string(meiXML),
			[]string{"<opSimpNac>2</opSimpNac><regEspTrib>0</regEspTrib>", "<totTrib><indTotTrib>0</indTotTrib></totTrib>", "<tpRetISSQN>1</tpRetISSQN>"},
			[]string{"regApTribSN", "pTotTribSN", "pAliq", "tribFed"}},
		{"ME/EPP", string(meeppXML),
			[]string{"<opSimpNac>3</opSimpNac><regApTribSN>1</regApTribSN><regEspTrib>0</regEspTrib>", "<totTrib><pTotTribSN>6.00</pTotTribSN></totTrib>"},
			[]string{"indTotTrib", "pAliq"}},
	} {
		for _, w := range c.want {
			if !strings.Contains(c.xml, w) {
				t.Errorf("%s: missing %s", c.name, w)
			}
		}
		for _, n := range c.notWant {
			if strings.Contains(c.xml, n) {
				t.Errorf("%s: must not contain %s", c.name, n)
			}
		}
	}
}

// TestInfDPSCanonicalCarriesNamespace: the Reference digest is computed over
// the Exclusive C14N of infDPS, which renders the visibly-utilized default
// namespace on the element itself.
func TestInfDPSCanonicalCarriesNamespace(t *testing.T) {
	d, _ := NewDPS(regimeParams(SimplesMEI, 0))
	inf, id := marshalInfDPS(d)
	want := `<infDPS xmlns="http://www.sped.fazenda.gov.br/nfse" Id="` + id + `">`
	if !strings.HasPrefix(string(inf), want) {
		t.Errorf("canonical infDPS starts %q, want %q", string(inf)[:80], want)
	}
}

// TestDhEmiBackdated: dhEmi is rendered in Brasília time and backdated so a
// clock slightly ahead of the Sefin's is not rejected with E0008.
func TestDhEmiBackdated(t *testing.T) {
	d, _ := NewDPS(regimeParams(SimplesMEI, 0))
	inf, _ := marshalInfDPS(d)
	if !strings.Contains(string(inf), "<dhEmi>2026-10-05T08:59:00-03:00</dhEmi>") {
		t.Errorf("dhEmi not backdated to Brasília time: %s", inf)
	}
}

func noneParams() NewDPSParams {
	p := regimeParams(SimplesNone, 0)
	p.NBSCode = "1.1301.10.00"
	p.ApproxTaxes = &ApproxTaxes{FederalBps: 1345, MunicipalBps: 500}
	p.IBSCBS = &IBSCBS{Classification: "200052", OperationCode: "100301"}
	return p
}

func TestNewDPSNaoOptante(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*NewDPSParams)
		want error
	}{
		{"complete", func(*NewDPSParams) {}, nil},
		{"lettered CNPJ", func(p *NewDPSParams) { p.EmitterCNPJ = "12.abc.345/01de-35" }, nil},
		{"with ISS rate", func(p *NewDPSParams) { p.ISSRateBps = 500 }, nil},
		{"autônomo", func(p *NewDPSParams) { p.SpecialRegime = SpecialAutonomous }, nil},
		{"untaxed operation has no cIndOp", func(p *NewDPSParams) { p.IBSCBS = &IBSCBS{Classification: "410999"} }, nil},
		{"no approximate taxes (E0713)", func(p *NewDPSParams) { p.ApproxTaxes = nil }, ErrInvalidApproxTaxes},
		{"approximate taxes over 100%", func(p *NewDPSParams) { p.ApproxTaxes = &ApproxTaxes{StateBps: 10001} }, ErrInvalidApproxTaxes},
		{"no IBS/CBS (E0855)", func(p *NewDPSParams) { p.IBSCBS = nil }, ErrInvalidIBSCBS},
		{"malformed classification", func(p *NewDPSParams) { p.IBSCBS = &IBSCBS{Classification: "52"} }, ErrInvalidIBSCBS},
		{"malformed operation code", func(p *NewDPSParams) { p.IBSCBS = &IBSCBS{Classification: "000001", OperationCode: "1"} }, ErrInvalidIBSCBS},
		{"IBS/CBS without NBS (E0322)", func(p *NewDPSParams) { p.NBSCode = "" }, ErrInvalidNBS},
		{"Simples rate", func(p *NewDPSParams) { p.SimplesTaxRateBps = 600 }, ErrInvalidSimplesTaxRate},
		{"ISS over 5% (E0595)", func(p *NewDPSParams) { p.ISSRateBps = 501 }, ErrInvalidISSRate},
		{"ISS rate with special regime (E0604)", func(p *NewDPSParams) { p.ISSRateBps, p.SpecialRegime = 200, SpecialAutonomous }, ErrInvalidISSRate},
		{"unknown special regime", func(p *NewDPSParams) { p.SpecialRegime = 7 }, ErrInvalidSpecialRegime},
		{"registration too long", func(p *NewDPSParams) { p.EmitterRegistration = "1234567890123456" }, ErrInvalidRegistration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := noneParams()
			tc.mut(&p)
			if _, err := NewDPS(p); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestNewDPSOptanteRefusesNaoOptanteFields: the optantes have neither special
// regime, ISS rate nor approximate taxes by sphere.
func TestNewDPSOptanteRefusesNaoOptanteFields(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*NewDPSParams)
		want error
	}{
		"special regime": {func(p *NewDPSParams) { p.SpecialRegime = SpecialAutonomous }, ErrInvalidSpecialRegime},
		"ISS rate":       {func(p *NewDPSParams) { p.ISSRateBps = 200 }, ErrInvalidISSRate},
		"approx taxes":   {func(p *NewDPSParams) { p.ApproxTaxes = &ApproxTaxes{} }, ErrInvalidApproxTaxes},
		"IBS/CBS with NBS is allowed": {func(p *NewDPSParams) {
			p.NBSCode, p.IBSCBS = "111062000", &IBSCBS{Classification: "000001", OperationCode: "100301"}
		}, nil},
	} {
		p := regimeParams(SimplesMEEPP, 600)
		tc.mut(&p)
		if _, err := NewDPS(p); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

func TestMarshalInfDPSNaoOptante(t *testing.T) {
	p := noneParams()
	p.EmitterCNPJ = "12.ABC.345/01DE-35"
	p.EmitterRegistration = " 123/45 "
	p.ISSRateBps = 200
	d, err := NewDPS(p)
	if err != nil {
		t.Fatal(err)
	}
	d.Layout = Layout102
	raw, id := marshalInfDPS(d)
	xml := string(raw)
	if id != "DPS2507507212ABC34501DE3500001000000000000042" {
		t.Errorf("id = %s", id)
	}
	for _, w := range []string{
		"<prest><CNPJ>12ABC34501DE35</CNPJ><IM>123/45</IM><regTrib><opSimpNac>1</opSimpNac><regEspTrib>0</regEspTrib></regTrib></prest>",
		"<tpRetISSQN>1</tpRetISSQN><pAliq>2.00</pAliq></tribMun>",
		"<totTrib><pTotTrib><pTotTribFed>13.45</pTotTribFed><pTotTribEst>0.00</pTotTribEst><pTotTribMun>5.00</pTotTribMun></pTotTrib></totTrib>",
		"</valores><IBSCBS><cIndOp>100301</cIndOp><valores><trib><CST>200</CST><cClassTrib>200052</cClassTrib></trib></valores></IBSCBS></infDPS>",
	} {
		if !strings.Contains(xml, w) {
			t.Errorf("missing %s\nin %s", w, xml)
		}
	}
	for _, n := range []string{"regApTribSN", "indTotTrib", "pTotTribSN"} {
		if strings.Contains(xml, n) {
			t.Errorf("must not contain %s", n)
		}
	}
	d.IBSCBS = &IBSCBS{Classification: "410999"}
	d.SpecialRegime, d.ISSRateBps = SpecialAutonomous, 0
	raw, _ = marshalInfDPS(d)
	if xml := string(raw); strings.Contains(xml, "cIndOp") || strings.Contains(xml, "pAliq") || !strings.Contains(xml, "<regEspTrib>5</regEspTrib>") {
		t.Errorf("untaxed autônomo: %s", xml)
	}
}
