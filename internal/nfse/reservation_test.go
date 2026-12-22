package nfse

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingTransmitter parks every Transmit until release is closed, so a test
// can hold one emission mid-flight while a concurrent one arrives.
type blockingTransmitter struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	receipt Receipt
}

func newBlockingTransmitter() *blockingTransmitter {
	return &blockingTransmitter{entered: make(chan struct{}, 8), release: make(chan struct{}), receipt: Receipt{ChaveAcesso: "abc"}}
}

func (b *blockingTransmitter) Transmit(context.Context, string, []byte) (Receipt, error) {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	b.entered <- struct{}{}
	<-b.release
	return b.receipt, nil
}

func (b *blockingTransmitter) Find(context.Context, string, string) (Receipt, error) {
	return Receipt{}, ErrNotFound
}

func TestEmitConcurrentSameKeyTransmitsOnce(t *testing.T) {
	tx := newBlockingTransmitter()
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx)
	cmd := validCommand()
	cmd.IdempotencyKey = "idem-race"

	type result struct {
		em  Emission
		err error
	}
	first := make(chan result, 1)
	go func() {
		em, err := e.Emit(context.Background(), cmd)
		first <- result{em, err}
	}()
	<-tx.entered // the first request is now mid-transmit

	if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, ErrEmissionInFlight) {
		t.Fatalf("concurrent Emit = %v, want ErrEmissionInFlight", err)
	}

	close(tx.release)
	r := <-first
	if r.err != nil {
		t.Fatalf("first Emit: %v", r.err)
	}
	replay, err := e.Emit(context.Background(), cmd)
	if err != nil || replay.ID != r.em.ID {
		t.Fatalf("replay after finish = %+v, %v; want id %s", replay, err, r.em.ID)
	}
	if tx.calls != 1 {
		t.Errorf("transmitted %d times, want 1", tx.calls)
	}
}

// lostAnswer runs a first attempt whose answer never arrives and returns the
// emitter past the reservation TTL, with the transmitter ready to answer again.
func lostAnswer(t *testing.T) (*Emitter, *fakeTransmitter, EmitCommand, Emission) {
	t.Helper()
	tx := &fakeTransmitter{err: &TransportError{Op: "do", Err: errors.New("timeout")}}
	clock := testNow
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx,
		WithClock(func() time.Time { return clock }), WithSequencer(&memSequencer{}))
	cmd := validCommand()
	cmd.Number = ""
	cmd.IdempotencyKey = "idem-lost"
	cmd.Tomador = &Tomador{Document: "11144477735", Name: "Cliente"}
	if _, err := e.Emit(context.Background(), cmd); err == nil {
		t.Fatal("first Emit should fail")
	}
	// Whether the NFS-e exists is unknown: the key must not be free.
	if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, ErrEmissionInFlight) {
		t.Fatalf("immediate retry = %v, want ErrEmissionInFlight", err)
	}
	pinned, err := e.store.GetByIdempotencyKey(context.Background(), cmd.TenantID, cmd.IdempotencyKey)
	if err != nil || pinned.Number != "1" || pinned.DPSID == "" {
		t.Fatalf("reservation = %+v, %v; want the DPS pinned", pinned, err)
	}
	clock = clock.Add(reservationTTL + time.Second)
	tx.err = nil
	tx.receipt = Receipt{ChaveAcesso: "second"}
	return e, tx, cmd, pinned
}

func nfseXMLOf(value, cpf string) []byte {
	return []byte(`<NFSe xmlns="http://www.sped.fazenda.gov.br/nfse"><infNFSe><nNFSe>7</nNFSe><DPS><infDPS><verAplic>lmhost-payment</verAplic><dCompet>2026-06-01</dCompet><toma><CPF>` + cpf +
		`</CPF></toma><valores><vServPrest><vServ>` + value + `</vServ></vServPrest></valores></infDPS></DPS></infNFSe></NFSe>`)
}

func TestEmitAdoptsTheNFSeOfALostAnswer(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	tx.found = map[string]Receipt{pinned.DPSID: {ChaveAcesso: "first", NFSeNumber: "7", XML: nfseXMLOf("150.00", "11144477735")}}
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.Status != StatusAuthorized || em.ChaveAcesso != "first" || em.Number != "1" {
		t.Fatalf("retry = %+v, %v; want the NFS-e already issued", em, err)
	}
	if tx.calls != 1 {
		t.Errorf("transmitted %d times, want 1", tx.calls)
	}
	if replay, err := e.Emit(context.Background(), cmd); err != nil || replay.ID != em.ID {
		t.Errorf("replay = %+v, %v", replay, err)
	}
}

func TestEmitResendsTheSameNumberWhenNothingWasIssued(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.Status != StatusAuthorized || em.DPSID != pinned.DPSID {
		t.Fatalf("retry = %+v, %v; want DPS %s", em, err, pinned.DPSID)
	}
	if tx.calls != 2 {
		t.Errorf("transmitted %d times, want 2", tx.calls)
	}
}

func TestEmitDoesNotSendWhenItCannotAsk(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	tx.findErr = &TransportError{Op: "do", Err: errors.New("down")}
	if _, err := e.Emit(context.Background(), cmd); err == nil {
		t.Fatal("Emit should fail while the ADN cannot be asked")
	}
	if tx.calls != 1 {
		t.Errorf("transmitted %d times, want 1", tx.calls)
	}
	held, err := e.store.GetByIdempotencyKey(context.Background(), cmd.TenantID, cmd.IdempotencyKey)
	if err != nil || held.DPSID != pinned.DPSID || held.Number != pinned.Number {
		t.Errorf("reservation = %+v, %v; the DPS number was lost", held, err)
	}
}

// slowTransmitter finishes the first DPS only after the retry was refused as a
// duplicate.
type slowTransmitter struct {
	*fakeTransmitter
	onTransmit func()
}

func (s *slowTransmitter) Transmit(ctx context.Context, c string, x []byte) (Receipt, error) {
	s.onTransmit()
	return s.fakeTransmitter.Transmit(ctx, c, x)
}

func TestEmitAdoptsAfterADuplicateRefusal(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	tx.err = &BusinessError{HTTPStatus: 400, Items: []BusinessErrorItem{{Code: "E0014", Message: "duplicada"}}}
	e.tx = &slowTransmitter{tx, func() {
		tx.found = map[string]Receipt{pinned.DPSID: {ChaveAcesso: "first", XML: nfseXMLOf("150.00", "11144477735")}}
	}}
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.Status != StatusAuthorized || em.ChaveAcesso != "first" {
		t.Fatalf("retry = %+v, %v; want the NFS-e of the first attempt", em, err)
	}
}

func TestEmitTakesAnotherNumberWhenTheirsIsForeign(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	tx.found = map[string]Receipt{pinned.DPSID: {ChaveAcesso: "other", XML: nfseXMLOf("9.99", "11144477735")}}
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.ChaveAcesso != "second" || em.Number != "2" {
		t.Fatalf("retry = %+v, %v; want a new DPS number", em, err)
	}
}

func TestEmitRefusesOtherDataWhileTheOutcomeIsUnknown(t *testing.T) {
	for name, change := range map[string]func(*EmitCommand){
		"value":        func(c *EmitCommand) { c.ServiceValueCents = 20000 },
		"tomador":      func(c *EmitCommand) { c.Tomador = nil },
		"series":       func(c *EmitCommand) { c.Series = "2" },
		"municipality": func(c *EmitCommand) { c.EmitterMunicipalityCode = "3106200" },
	} {
		t.Run(name, func(t *testing.T) {
			e, tx, cmd, pinned := lostAnswer(t)
			change(&cmd)
			if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, ErrKeyReused) {
				t.Fatalf("Emit = %v, want ErrKeyReused", err)
			}
			held, err := e.store.GetByIdempotencyKey(context.Background(), cmd.TenantID, cmd.IdempotencyKey)
			if err != nil || held.DPSID != pinned.DPSID || held.ServiceValueCents != pinned.ServiceValueCents || tx.calls != 1 {
				t.Errorf("held = %+v, %v, calls %d", held, err, tx.calls)
			}
		})
	}
}

func TestEmitResendKeepsTheCompetencia(t *testing.T) {
	e, tx, cmd, _ := lostAnswer(t)
	cmd.Competencia = Competencia{Year: 2026, Month: 7}
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.Competencia.Month != 6 || !strings.Contains(string(tx.lastXML), "<dCompet>2026-06-01<") {
		t.Errorf("resent = %+v, %v; want the first attempt's competência", em, err)
	}
}

func TestEmitSeriesWithLeadingZeroIsTheSameSeries(t *testing.T) {
	e, _, cmd, pinned := lostAnswer(t)
	cmd.Series = "01"
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.DPSID != pinned.DPSID || em.Series != "1" {
		t.Errorf("retry = %+v, %v; want DPS %s", em, err, pinned.DPSID)
	}
}

// A reservation written before the DPS Id was pinned, retried on another day.
func TestEmitAdoptsForAnOldReservationWithoutDPSID(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	old := pinned
	old.DPSID = ""
	if err := e.store.Save(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	cmd.Competencia = Competencia{Year: 2026, Month: 7}
	tx.err = &BusinessError{HTTPStatus: 400, Items: []BusinessErrorItem{{Code: "E0014"}}}
	tx.found = map[string]Receipt{pinned.DPSID: {ChaveAcesso: "first", XML: nfseXMLOf("150.00", "11144477735")}}
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.ChaveAcesso != "first" {
		t.Errorf("retry = %+v, %v; want the first NFS-e", em, err)
	}
}

func TestEmitDuplicateNotYetFoundIsNotARejection(t *testing.T) {
	e, tx, cmd, pinned := lostAnswer(t)
	tx.err = &BusinessError{HTTPStatus: 400, Items: []BusinessErrorItem{{Code: "E0014"}}}
	_, err := e.Emit(context.Background(), cmd)
	var te *TransportError
	if !errors.As(err, &te) {
		t.Fatalf("Emit = %v, want TransportError", err)
	}
	if held, err := e.store.GetByIdempotencyKey(context.Background(), cmd.TenantID, cmd.IdempotencyKey); err != nil ||
		held.Status != StatusPending || held.DPSID != pinned.DPSID {
		t.Errorf("held = %+v, %v; want it pending", held, err)
	}
}

func TestEmitUnreadableNFSeDoesNotIssueAnother(t *testing.T) {
	for _, x := range []string{"<NFSe/>", "<NFSe><infNFSe>", ""} {
		e, tx, cmd, pinned := lostAnswer(t)
		tx.found = map[string]Receipt{pinned.DPSID: {ChaveAcesso: "first", XML: []byte(x)}}
		if _, err := e.Emit(context.Background(), cmd); err == nil || tx.calls != 1 {
			t.Errorf("%q: err %v, calls %d", x, err, tx.calls)
		}
	}
}

func TestSameDocument(t *testing.T) {
	em := Emission{Competencia: Competencia{Year: 2026, Month: 6}, ServiceValueCents: 15000, TomadorDocument: "11144477735"}
	ours := string(nfseXMLOf("150.00", "11144477735"))
	if same, err := sameDocument([]byte(ours), em); !same || err != nil {
		t.Fatalf("ours: %v, %v", same, err)
	}
	for _, change := range [][2]string{{"lmhost-payment", "EmissorWeb"}, {"2026-06-01", "2026-05-01"}, {"150.00", "151.00"}, {"11144477735", "52998224725"}} {
		if same, err := sameDocument([]byte(strings.Replace(ours, change[0], change[1], 1)), em); same || err != nil {
			t.Errorf("%s: %v, %v; want a foreign document", change[1], same, err)
		}
	}
}

// ctxTransmitter fails when its context ends, like a real HTTP call.
type ctxTransmitter struct {
	*fakeTransmitter
	hangUp context.CancelFunc
}

func (c *ctxTransmitter) Transmit(ctx context.Context, co string, x []byte) (Receipt, error) {
	c.hangUp()
	if err := ctx.Err(); err != nil {
		return Receipt{}, &TransportError{Op: "do", Err: err}
	}
	return c.fakeTransmitter.Transmit(ctx, co, x)
}

func TestEmitSurvivesTheClientHangingUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tx := &ctxTransmitter{&fakeTransmitter{receipt: Receipt{ChaveAcesso: "abc"}}, cancel}
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx)
	cmd := validCommand()
	cmd.IdempotencyKey = "idem-hangup"
	if _, err := e.Emit(ctx, cmd); err != nil {
		t.Fatalf("Emit = %v; the emission must outlive the request", err)
	}
	if em, err := e.Emit(context.Background(), cmd); err != nil || em.ChaveAcesso != "abc" || tx.calls != 1 {
		t.Errorf("replay = %+v, %v, calls %d", em, err, tx.calls)
	}
}

func TestEmitReleasesKeyOnPreTransmitFailure(t *testing.T) {
	tx := &fakeTransmitter{receipt: Receipt{ChaveAcesso: "abc"}}
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx)
	cmd := validCommand()
	cmd.IdempotencyKey = "idem-nocert"
	cmd.CompanyID = "tenant-without-cert"
	if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, ErrNoCertificate) {
		t.Fatalf("Emit = %v, want ErrNoCertificate", err)
	}
	cmd.CompanyID = testCompany
	if _, err := e.Emit(context.Background(), cmd); err != nil {
		t.Fatalf("retry with cert = %v; key must have been released", err)
	}
}

// failingSaveStore lets Reserve through and fails every Save, simulating a DB
// outage right after the ADN answered.
type failingSaveStore struct {
	*MemoryStore
	released bool
}

func (f *failingSaveStore) Save(context.Context, Emission) error { return errors.New("db down") }
func (f *failingSaveStore) Release(ctx context.Context, h, k, id string) error {
	f.released = true
	return f.MemoryStore.Release(ctx, h, k, id)
}

func TestEmitKeepsReservationWhenSaveFailsAfterADNAnswer(t *testing.T) {
	tx := &fakeTransmitter{receipt: Receipt{ChaveAcesso: "abc"}}
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx)
	store := &failingSaveStore{MemoryStore: NewMemoryStore()}
	e.store = store
	cmd := validCommand()
	cmd.IdempotencyKey = "idem-savefail"

	if _, err := e.Emit(context.Background(), cmd); err == nil {
		t.Fatal("Emit should surface the Save failure")
	}
	if store.released {
		t.Fatal("reservation released after the ADN authorised: a retry would re-send the DPS")
	}
	if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, ErrEmissionInFlight) {
		t.Errorf("retry within TTL = %v, want ErrEmissionInFlight", err)
	}
	if tx.calls != 1 {
		t.Errorf("calls = %d, want 1", tx.calls)
	}
}

func TestEmitTakesOverStaleReservation(t *testing.T) {
	tx := &fakeTransmitter{receipt: Receipt{ChaveAcesso: "abc"}}
	clock := testNow
	e, _ := provisionEmitter(t, testCNPJ, 24*time.Hour, tx, WithClock(func() time.Time { return clock }))
	cmd := validCommand()
	cmd.IdempotencyKey = "idem-stale"
	// A reservation left behind by a crashed request.
	if _, ok, err := e.store.Reserve(context.Background(), Emission{
		ID: "nfse_crashed", TenantID: cmd.TenantID, IdempotencyKey: cmd.IdempotencyKey,
		Status: StatusPending, CreatedAt: clock,
	}, clock.Add(-reservationTTL)); err != nil || !ok {
		t.Fatalf("seed reservation: ok=%v err=%v", ok, err)
	}
	if _, err := e.Emit(context.Background(), cmd); !errors.Is(err, ErrEmissionInFlight) {
		t.Fatalf("Emit within TTL = %v, want ErrEmissionInFlight", err)
	}
	clock = clock.Add(reservationTTL + time.Second)
	em, err := e.Emit(context.Background(), cmd)
	if err != nil || em.Status != StatusAuthorized || em.ID == "nfse_crashed" {
		t.Fatalf("Emit after TTL = %+v, %v; want a fresh authorised emission", em, err)
	}
	if _, err := e.Status(context.Background(), cmd.TenantID, "nfse_crashed"); !errors.Is(err, ErrNotFound) {
		t.Errorf("stale reservation still readable: %v", err)
	}
}
