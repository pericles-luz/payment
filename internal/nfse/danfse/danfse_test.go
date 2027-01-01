package danfse_test

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/carlos7ags/folio/reader"

	"github.com/ia-dev-sindireceita/payment/internal/nfse/danfse"
)

// fixture is a real NFS-e of the produção restrita (leiaute 1.02) with
// fictitious parties and no signatures. repl are old, new pairs.
func fixture(t *testing.T, repl ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/nfse-1.02.xml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for i := 0; i+1 < len(repl); i += 2 {
		if !strings.Contains(s, repl[i]) {
			t.Fatalf("fixture has no %q", repl[i])
		}
		s = strings.ReplaceAll(s, repl[i], repl[i+1])
	}
	return []byte(s)
}

// textOf renders xml and returns the text of its single page, with runs of
// white space collapsed.
func textOf(t *testing.T, xml []byte) string {
	t.Helper()
	pdf, err := danfse.Render(context.Background(), xml, false)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return pdfText(t, pdf)
}

func pdfText(t *testing.T, pdf []byte) string {
	t.Helper()
	r, err := reader.Parse(pdf)
	if err != nil {
		t.Fatalf("parse PDF: %v", err)
	}
	if r.PageCount() != 1 {
		t.Fatalf("pages = %d, want 1 (NT 008 item 2.2)", r.PageCount())
	}
	p, err := r.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	text, err := p.ExtractText()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(text), " ")
}

func TestRender(t *testing.T) {
	const totals = "<pTotTribSN>15.50</pTotTribSN>"
	tests := []struct {
		name string
		repl []string
		want []string
		not  []string
	}{
		{
			name: "homologação, Simples, leiaute 1.02",
			want: []string{
				"DANFSe v2.0", "NFS-e SEM VALIDADE JURÍDICA", "João Pessoa",
				"Ambiente Gerador: Sistema Nacional da NFS-e", "Tipo de Ambiente: Homologação",
				"25075072211222333000181000000000000526120000000000",
				"NFS-e Gerada", "NFS-e regular", "22/12/2026",
				"11.222.333/0001-81", "EMPRESA EXEMPLO LTDA", "Optante - ME/EPP",
				"111.444.777-35", "CLIENTE DE TESTE", "01.05.01", "R$ 99,90",
				"O DESTINATÁRIO É O PRÓPRIO TOMADOR/ADQUIRENTE DA OPERAÇÃO",
				"INTERMEDIÁRIO DA OPERAÇÃO NÃO IDENTIFICADO NA NFS-e",
				"Simples Nacional: 15,50%", "PIS - Débito Apuração Própria",
			},
			not: []string{"Ambiente de Homologação", "Federais: R$ 0,00", "CANCELADA"},
		},
		{
			name: "produção",
			repl: []string{"<tpAmb>2</tpAmb>", "<tpAmb>1</tpAmb>"},
			want: []string{"Tipo de Ambiente: Produção", "Sistema Nacional da NFS-e"},
			not:  []string{"SEM VALIDADE"},
		},
		{
			name: "sem tomador",
			repl: []string{"<toma><CPF>11144477735</CPF><xNome>CLIENTE DE TESTE</xNome></toma>", ""},
			want: []string{
				"TOMADOR/ADQUIRENTE DA OPERAÇÃO NÃO IDENTIFICADO NA NFS-e",
				"DESTINATÁRIO DA OPERAÇÃO NÃO IDENTIFICADO NA NFS-e",
			},
			not: []string{"O DESTINATÁRIO É O PRÓPRIO"},
		},
		{
			name: "MEI, leiaute 1.01",
			repl: []string{
				totals, "<indTotTrib>0</indTotTrib>",
				"<finNFSe>0</finNFSe>", "", "<indDest>0</indDest>", "",
				"<opSimpNac>3</opSimpNac>", "<opSimpNac>2</opSimpNac>",
				"<cStat>100</cStat>", "<cStat>107</cStat>",
			},
			want: []string{"Optante - MEI", "NFS-e MEI", "Federais: -; Estaduais: -; Municipais: -;"},
			not:  []string{"R$ 0,00"},
		},
		{
			name: "outro destinatário",
			repl: []string{"<indDest>0</indDest>", "<indDest>1</indDest><dest><CPF>52998224725</CPF><xNome>OUTRA PESSOA</xNome></dest>"},
			want: []string{"529.982.247-25", "OUTRA PESSOA"},
			not:  []string{"O DESTINATÁRIO É O PRÓPRIO"},
		},
		{
			name: "competência de 2027 não tem a linha de PIS/COFINS",
			repl: []string{"<dCompet>2026-12-22</dCompet>", "<dCompet>2027-01-01</dCompet>"},
			want: []string{"01/01/2027"},
			not:  []string{"PIS - Débito Apuração Própria"},
		},
		{
			name: "quebra de linha e acento decomposto",
			repl: []string{"TESTE sem valor fiscal", "Itens:\n- Manutenc\u0327a\u0303o\n\n- Bar\u200bba"},
			want: []string{"Itens: - Manutenção - Barba"},
		},
		{
			name: "município longo, chave com NFS no meio, dados da prefeitura",
			repl: []string{
				"<xLocEmi>João Pessoa<", "<xLocEmi>São José do Vale do Rio Preto<",
				"<cLocEmi>2507507<", "<cLocEmi>3305158<",
				"000526120000000000", "00052612NFS0000000",
				"<ambGer>", "<xOutInf>AVISO DA PREFEITURA</xOutInf><ambGer>",
			},
			want: []string{"Município: São José do Vale", " - RJ", "00052612NFS0000000", "Inf. A. T. Mun.: AVISO DA PREFEITURA"},
		},
		{
			name: "item 99 não mostra o município no cabeçalho",
			repl: []string{"<cTribNac>010501<", "<cTribNac>990101<"},
			want: []string{"99.01.01"},
			not:  []string{"Município: João"},
		},
		{
			name: "texto escapado",
			repl: []string{"CLIENTE DE TESTE", "JOSÉ &amp; FILHOS &lt;ME&gt;"},
			want: []string{"JOSÉ & FILHOS <ME>"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text := textOf(t, fixture(t, tc.repl...))
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("missing %q", w)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(text, w) {
					t.Errorf("unexpected %q", w)
				}
			}
			if t.Failed() {
				t.Log(text)
			}
		})
	}
}

// The largest description the schema allows must not push the page over.
func TestRenderLongTexts(t *testing.T) {
	text := textOf(t, fixture(t,
		"TESTE sem valor fiscal - Licenciamento de uso do sistema", strings.Repeat("Licenciamento de uso 😀 ", 90),
		"CLIENTE DE TESTE", strings.Repeat("NOME LONGO ", 27)))
	for _, w := range []string{"...", "R$ 99,90", "Simples Nacional: 15,50%"} {
		if !strings.Contains(text, w) {
			t.Errorf("missing %q in %s", w, text)
		}
	}
}

func TestRenderCancelledHasTheWatermark(t *testing.T) {
	pdf, err := danfse.Render(context.Background(), fixture(t), true)
	if err != nil {
		t.Fatal(err)
	}
	if text := pdfText(t, pdf); !strings.Contains(text, "CANCELADA") {
		t.Errorf("no watermark in %s", text)
	}
}

func TestRenderRejectsWhatIsNotAnNFSe(t *testing.T) {
	for _, xml := range []string{"", "not xml", "<NFSe/>", "<DPS/>",
		`<!DOCTYPE x [<!ENTITY a "b">]><NFSe><infNFSe Id="NFS1"/></NFSe>`} {
		if pdf, err := danfse.Render(context.Background(), []byte(xml), false); err == nil || pdf != nil {
			t.Errorf("Render(%q) = %d bytes, %v; want an error", xml, len(pdf), err)
		}
	}
}

// The renderer is shared by every request; the same XML gives the same bytes.
func TestRenderConcurrently(t *testing.T) {
	xml := fixture(t)
	want, err := danfse.Render(context.Background(), xml, false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, err := danfse.Render(context.Background(), xml, false); err != nil || !bytes.Equal(got, want) {
				t.Errorf("differs: %d bytes, %v", len(got), err)
			}
		})
	}
	wg.Wait()
}

// Descriptions within the 1297 characters of the NT are printed to the end.
func TestRenderKeepsTheEndOfTheDescription(t *testing.T) {
	for n := 600; n <= 1280; n += 40 {
		desc := strings.Repeat("LICENCA DE USO ", n/15) + "FIM"
		if text := textOf(t, fixture(t, "TESTE sem valor fiscal - Licenciamento de uso do sistema", desc)); !strings.Contains(text, "FIM") {
			t.Errorf("description of %d characters lost its end", len(desc))
		}
	}
}
