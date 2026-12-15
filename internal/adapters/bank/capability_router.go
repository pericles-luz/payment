package bank

import (
	"context"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// capabilityRouter answers GET /v1/bank-capabilities for the bank resolved on the
// request (bankctx; empty = C6), so a Sicoob tenant reads Sicoob's scopes instead
// of being asked about C6.
type capabilityRouter struct{ reg *Registry }

// NewCapabilityRouter returns a reader that dispatches to the request's bank, or nil
// when no wired bank can answer (the in-memory stub cannot): the route then
// answers 503 — "não sei" instead of a guess about the account.
func NewCapabilityRouter(reg *Registry) ports.BankCapabilityReader {
	for _, id := range reg.Banks() {
		if set, ok := reg.Get(id); ok {
			if _, ok := set.Pix.(ports.BankCapabilityReader); ok {
				return capabilityRouter{reg}
			}
		}
	}
	return nil
}

func (c capabilityRouter) BankCapabilities(ctx context.Context, tenantID string) (ports.BankCapabilities, error) {
	set, ok := c.reg.resolve(ctx)
	if !ok {
		return ports.BankCapabilities{}, shared.ErrNotFound
	}
	reader, ok := set.Pix.(ports.BankCapabilityReader)
	if !ok {
		return ports.BankCapabilities{}, shared.ErrUnavailable
	}
	return reader.BankCapabilities(ctx, tenantID)
}
