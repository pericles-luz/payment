package nfse

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testChave = "35503081247064135000184000000000000126110000000017"

type fakeEvents struct {
	sent    []byte
	chave   string
	event   []byte
	err     error
	found   []byte
	findErr error
	finds   int
}

func (f *fakeEvents) SendEvent(_ context.Context, _, chave string, req []byte) ([]byte, error) {
	f.sent, f.chave = req, chave
	return f.event, f.err
}

func (f *fakeEvents) FindEvent(context.Context, string, string, string) ([]byte, error) {
	f.finds++
	return f.found, f.findErr
}

func cancelCommand() CancelCommand {
	return CancelCommand{
		CompanyID: testCompany,
		Emission:  Emission{ID: "e1", EmitterCNPJ: testCNPJ, Status: StatusAuthorized, ChaveAcesso: testChave},
		Reason:    CancelNotProvided,
		Text:      "  Cliente desistiu\n da consulta & pediu estorno ",
	}
}

func TestCancelRegistersTheEvent(t *testing.T) {
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{}, WithLayout(Layout102))
	ev := &fakeEvents{event: []byte("<evento/>")}
	em, err := e.Cancel(context.Background(), ev, cancelCommand())
	if err != nil {
		t.Fatal(err)
	}
	if em.Status != StatusCancelled || !em.CancelledAt.Equal(testNow) || string(em.CancelXML) != "<evento/>" ||
		em.CancelReason != "Cliente desistiu da consulta & pediu estorno" {
		t.Errorf("emission = %+v", em)
	}
	xml := string(ev.sent)
	for _, w := range []string{
		`<pedRegEvento xmlns="http://www.sped.fazenda.gov.br/nfse" versao="1.02"><infPedReg xmlns="http://www.sped.fazenda.gov.br/nfse" Id="PRE` + testChave + `101101">`,
		"<CNPJAutor>" + testCNPJ + "</CNPJAutor><chNFSe>" + testChave + "</chNFSe>",
		"<e101101><xDesc>Cancelamento de NFS-e</xDesc><cMotivo>2</cMotivo><xMotivo>Cliente desistiu da consulta &amp; pediu estorno</xMotivo></e101101></infPedReg>",
		`<Reference URI="#PRE` + testChave + `101101">`,
		"</Signature></pedRegEvento>",
	} {
		if !strings.Contains(xml, w) {
			t.Errorf("missing %s\nin %s", w, xml)
		}
	}
	if ev.chave != testChave {
		t.Errorf("chave = %s", ev.chave)
	}
}

func TestCancelGuards(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*CancelCommand)
		want error
	}{
		"rejected":       {func(c *CancelCommand) { c.Emission.Status = StatusRejected }, ErrNotCancellable},
		"pending":        {func(c *CancelCommand) { c.Emission.Status = StatusPending }, ErrNotCancellable},
		"short text":     {func(c *CancelCommand) { c.Text = "erro" }, ErrInvalidCancelReason},
		"long text":      {func(c *CancelCommand) { c.Text = strings.Repeat("a", 256) }, ErrInvalidCancelReason},
		"unknown reason": {func(c *CancelCommand) { c.Reason = 3 }, ErrInvalidCancelReason},
		"no certificate": {func(c *CancelCommand) { c.CompanyID = "other" }, ErrNoCertificate},
		"other emitter":  {func(c *CancelCommand) { c.Emission.EmitterCNPJ = otherCNPJ }, ErrEmitterMismatch},
	} {
		e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{})
		ev := &fakeEvents{}
		cmd := cancelCommand()
		tc.mut(&cmd)
		if _, err := e.Cancel(context.Background(), ev, cmd); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if ev.sent != nil {
			t.Errorf("%s: event was sent", name)
		}
	}
}

func TestCancelAlreadyCancelledSendsNothing(t *testing.T) {
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{})
	ev := &fakeEvents{}
	cmd := cancelCommand()
	cmd.Emission.Status = StatusCancelled
	if em, err := e.Cancel(context.Background(), ev, cmd); err != nil || em.Status != StatusCancelled || ev.sent != nil {
		t.Errorf("em = %+v, err = %v, sent = %s", em, err, ev.sent)
	}
}

// TestCancelAfterALostAnswer: the retry is refused because the event is already
// there, and that is a success only when the event is a cancellation.
func TestCancelAfterALostAnswer(t *testing.T) {
	refused := func(code string) error { return &BusinessError{Items: []BusinessErrorItem{{Code: code}}} }
	lost := &TransportError{Op: "do", Err: errors.New("timeout")}
	for name, tc := range map[string]struct {
		ev        fakeEvents
		cancelled bool
		finds     int
	}{
		"linked and found":      {fakeEvents{err: refused("E0840"), found: []byte("<evento/>")}, true, 1},
		"same id and found":     {fakeEvents{err: refused("E0802"), found: []byte("<evento/>")}, true, 1},
		"linked to other event": {fakeEvents{err: refused("E0840"), findErr: ErrNotFound}, false, 1},
		"cannot ask":            {fakeEvents{err: refused("E0840"), findErr: lost}, false, 1},
		"same id, lookup late":  {fakeEvents{err: refused("E0802"), findErr: ErrNotFound}, false, 1},
		"deadline is over":      {fakeEvents{err: refused("E0822")}, false, 0},
		"no answer":             {fakeEvents{err: lost}, false, 0},
	} {
		e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{})
		ev := tc.ev
		em, err := e.Cancel(context.Background(), &ev, cancelCommand())
		if (err == nil) != tc.cancelled || (em.Status == StatusCancelled) != tc.cancelled || ev.finds != tc.finds {
			t.Errorf("%s: status = %q, err = %v, finds = %d", name, em.Status, err, ev.finds)
		}
	}
}

// TestCancelLateLookupIsRetryable: the government has the request, so a refusal
// would be wrong.
func TestCancelLateLookupIsRetryable(t *testing.T) {
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{})
	ev := &fakeEvents{err: &BusinessError{Items: []BusinessErrorItem{{Code: "E0802"}}}, findErr: ErrNotFound}
	_, err := e.Cancel(context.Background(), ev, cancelCommand())
	var te *TransportError
	if _, refused := AsBusinessError(err); refused || !errors.As(err, &te) {
		t.Errorf("err = %v", err)
	}
}

// TestCancelKeepsTheFactsOfAnOlderCancellation: made on the national portal, for
// instance.
func TestCancelKeepsTheFactsOfAnOlderCancellation(t *testing.T) {
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{})
	old := `<evento xmlns="http://www.sped.fazenda.gov.br/nfse"><infEvento Id="EVT"><pedRegEvento versao="1.02"><infPedReg>` +
		`<dhEvento>2026-06-02T10:00:00-03:00</dhEvento><e101101><cMotivo>1</cMotivo><xMotivo>Erro no valor da nota</xMotivo></e101101>` +
		`</infPedReg></pedRegEvento></infEvento></evento>`
	ev := &fakeEvents{err: &BusinessError{Items: []BusinessErrorItem{{Code: "E0840"}}}, found: []byte(old)}
	em, err := e.Cancel(context.Background(), ev, cancelCommand())
	if err != nil || em.CancelReason != "Erro no valor da nota" ||
		!em.CancelledAt.Equal(time.Date(2026, 6, 2, 13, 0, 0, 0, time.UTC)) || string(em.CancelXML) != old {
		t.Errorf("em = %+v, err = %v", em, err)
	}
}

func TestEmitIBSCBSNeedsLayout102(t *testing.T) {
	cmd := validCommand()
	cmd.NBSCode, cmd.IBSCBS = "111062000", &IBSCBS{Classification: "000001", OperationCode: "100301"}
	for layout, want := range map[Layout]error{"": ErrLayoutUnsupported, Layout101: ErrLayoutUnsupported, Layout102: nil} {
		e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{receipt: Receipt{ChaveAcesso: testChave}}, WithLayout(layout))
		if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, want) {
			t.Errorf("layout %q: err = %v, want %v", layout, err, want)
		}
	}
}

// TestWriteXMLSamples writes one signed document of each kind to
// NFSE_SAMPLES_DIR, to be validated against the government's XSD with xmllint.
func TestWriteXMLSamples(t *testing.T) {
	dir := os.Getenv("NFSE_SAMPLES_DIR")
	if dir == "" {
		t.Skip("NFSE_SAMPLES_DIR not set")
	}
	write := func(name string, xml []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), xml, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ibs := &IBSCBS{Classification: "000001", OperationCode: "100301"}
	for name, mut := range map[string]func(*EmitCommand){
		"dps-mei.xml":   func(*EmitCommand) {},
		"dps-meepp.xml": func(c *EmitCommand) { c.Regime, c.SimplesTaxRateBps = SimplesMEEPP, 600 },
		"dps-meepp-ibscbs.xml": func(c *EmitCommand) {
			c.Regime, c.SimplesTaxRateBps, c.NBSCode, c.IBSCBS = SimplesMEEPP, 600, "111062000", ibs
		},
		"dps-none.xml": func(c *EmitCommand) {
			c.Regime, c.NBSCode, c.ApproxTaxes, c.IBSCBS = SimplesNone, "111062000", &ApproxTaxes{FederalBps: 1345, MunicipalBps: 200}, ibs
			c.ISSRateBps, c.EmitterRegistration = 200, "123456"
			c.Tomador = &Tomador{Document: "12.ABC.345/01DE-35", Name: "Convênio & Cia", Email: "a@b.com"}
		},
		"dps-autonomo.xml": func(c *EmitCommand) {
			c.Regime, c.NBSCode, c.ApproxTaxes = SimplesNone, "111062000", &ApproxTaxes{}
			c.SpecialRegime, c.IBSCBS = SpecialAutonomous, &IBSCBS{Classification: "200052", OperationCode: "100301"}
		},
	} {
		tx := &fakeTransmitter{receipt: Receipt{ChaveAcesso: testChave}}
		e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx, WithLayout(Layout102))
		cmd := validCommand()
		mut(&cmd)
		if _, err := e.Emit(context.Background(), cmd); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		write(name, tx.lastXML)
	}
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, &fakeTransmitter{}, WithLayout(Layout102))
	ev := &fakeEvents{}
	if _, err := e.Cancel(context.Background(), ev, cancelCommand()); err != nil {
		t.Fatal(err)
	}
	write("pedRegEvento.xml", ev.sent)
}
