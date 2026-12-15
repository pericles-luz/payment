package bank_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ia-dev-sindireceita/payment/internal/adapters/bank"
	"github.com/ia-dev-sindireceita/payment/internal/adapters/secret"
	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/platform/bankctx"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// capsPix is a PIX provider that also answers capabilities with a fixed value.
type capsPix struct {
	*bank.StubProvider
	caps ports.BankCapabilities
}

func (c capsPix) BankCapabilities(context.Context, string) (ports.BankCapabilities, error) {
	return c.caps, nil
}

func TestCapabilityRouterSegueOBancoDaRequisicao(t *testing.T) {
	stub := bank.NewStubProvider(secret.NewStore(nil))
	reg := bank.NewRegistry()
	if bank.NewCapabilityRouter(reg) != nil {
		t.Fatal("registry vazio: nil")
	}
	if err := reg.Register(ports.BankIDC6, bank.ProviderSet{Bank: stub, Pix: stub}); err != nil {
		t.Fatal(err)
	}
	if bank.NewCapabilityRouter(reg) != nil {
		t.Fatal("só o stub: nil")
	}
	sicoob := capsPix{StubProvider: stub, caps: ports.BankCapabilities{PIX: true, Boleto: ports.CapabilityDenied}}
	if err := reg.Register(ports.BankIDSicoob, bank.ProviderSet{Bank: stub, Pix: sicoob}); err != nil {
		t.Fatal(err)
	}
	r := bank.NewCapabilityRouter(reg)
	if r == nil {
		t.Fatal("com um banco que responde, o roteador existe")
	}
	caps, err := r.BankCapabilities(bankctx.WithBankID(context.Background(), ports.BankIDSicoob), "t")
	if err != nil || !caps.PIX || caps.Boleto != ports.CapabilityDenied {
		t.Fatalf("sicoob: %+v (%v)", caps, err)
	}
	// Sem banco no contexto vale o C6 — o stub não responde: indisponível, não um palpite.
	if _, err := r.BankCapabilities(context.Background(), "t"); !errors.Is(err, shared.ErrUnavailable) {
		t.Fatalf("c6 stub: %v", err)
	}
	if _, err := r.BankCapabilities(bankctx.WithBankID(context.Background(), "nubank"), "t"); !errors.Is(err, shared.ErrNotFound) {
		t.Fatalf("banco não ligado: %v", err)
	}
}
