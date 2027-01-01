// Package danfse renders the DANFSe v2.0 (the PDF of an NFS-e, NT SE/CGNFS-e
// 008) from the authorised XML. The government retired the API that served it
// in August 2026, so each emitter renders its own.
//
// The layout engine lives in rfb/, taken from the Receita Federal's generator;
// rfb/README.md lists what was changed.
package danfse

import (
	"context"
	"fmt"
	"sync"

	"github.com/ia-dev-sindireceita/payment/internal/nfse/danfse/rfb/enums"
	"github.com/ia-dev-sindireceita/payment/internal/nfse/danfse/rfb/localidade"
	"github.com/ia-dev-sindireceita/payment/internal/nfse/danfse/rfb/renderer"
	"github.com/ia-dev-sindireceita/payment/internal/nfse/danfse/rfb/service"
)

var generator = sync.OnceValues(func() (service.ServicoGeracaoPdf, error) {
	r, err := renderer.NewRenderer()
	if err != nil {
		return nil, err
	}
	return service.NovoServicoGeracaoPdfDanfseDireto(
		service.NovoServicoPreparacaoDanfse(localidade.BuscarMunicipioGerado),
		service.NovoServicoApresentacaoDanfse(),
		r,
	), nil
})

// Render returns the one-page PDF of the NFS-e document xml, with the
// "CANCELADA" watermark when cancelled.
func Render(ctx context.Context, xml []byte, cancelled bool) ([]byte, error) {
	g, err := generator()
	if err != nil {
		return nil, fmt.Errorf("danfse: %w", err)
	}
	situation := enums.VALIDA
	if cancelled {
		situation = enums.CANCELADA
	}
	// false: no receipt stub (optional, NT 008 item 2.3.3).
	pdf, err := g.Executar(ctx, xml, situation, false)
	if err != nil {
		return nil, fmt.Errorf("danfse: %w", err)
	}
	return pdf, nil
}
