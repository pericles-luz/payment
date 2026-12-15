package sicoob

import (
	"context"
	"strings"

	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

var _ ports.BankCapabilityReader = (*Provider)(nil)

// BankCapabilities answers from the scopes the Sicoob grants on the Pix token.
//
// PIX exige cob.write e pix.read: criar a cobrança e reler o pagamento. Cartão não
// existe no Sicoob (Denied, não Unknown — é um fato do banco). Boleto ainda não está
// ligado neste adaptador, então é Denied até a Cobrança Bancária entrar: dizer
// "pode" para algo que o gateway recusaria seria pior que dizer "não".
func (p *Provider) BankCapabilities(ctx context.Context, tenantID string) (ports.BankCapabilities, error) {
	tok, err := p.tokens.token(ctx, tenantID, p.pixScope)
	if err != nil {
		return ports.BankCapabilities{}, err
	}
	granted := map[string]struct{}{}
	for _, s := range strings.Fields(strings.ToLower(tok.scope)) {
		granted[s] = struct{}{}
	}
	_, cob := granted["cob.write"]
	_, pix := granted["pix.read"]
	return ports.BankCapabilities{
		PIX:     cob && pix,
		Card:    false,
		Boleto:  ports.CapabilityDenied,
		Bolepix: ports.CapabilityDenied,
	}, nil
}
