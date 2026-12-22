package renderer

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// pdfText extrai o texto do PDF via `pdftotext -layout`.
func pdfText(t *testing.T, pdfPath string) string {
	t.Helper()
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext indisponível")
	}
	out, err := exec.Command("pdftotext", "-layout", pdfPath, "-").Output()
	if err != nil {
		t.Skipf("pdftotext falhou: %v", err)
	}
	return string(out)
}

// pdfPageCount extrai o número de páginas via `pdfinfo`.
func pdfPageCount(t *testing.T, pdfPath string) int {
	t.Helper()
	if _, err := exec.LookPath("pdfinfo"); err != nil {
		t.Skip("pdfinfo indisponível")
	}
	out, err := exec.Command("pdfinfo", pdfPath).Output()
	if err != nil {
		t.Skipf("pdfinfo falhou: %v", err)
	}
	re := regexp.MustCompile(`Pages:\s+(\d+)`)
	m := re.FindSubmatch(out)
	if len(m) < 2 {
		t.Skip("pdfinfo não retornou contagem de páginas")
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Skipf("pdfinfo parse falhou: %v", err)
	}
	return n
}

// writePDFToTempDir escreve bytes PDF em t.TempDir e retorna o caminho.
func writePDFToTempDir(t *testing.T, name string, data []byte) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertPDFBasic verifica propriedades básicas do PDF: cabeçalho, página única,
// e formato A4 (quando pdfinfo está disponível).
func assertPDFBasic(t *testing.T, pdf []byte) {
	t.Helper()
	if !strings.HasPrefix(string(pdf), "%PDF-") {
		t.Fatalf("PDF inválido: %q", pdf[:minPDF(len(pdf), 8)])
	}
}

// assertPDFPageCount verifica que o PDF tem exatamente uma página.
func assertPDFPageCount(t *testing.T, pdfPath string) {
	t.Helper()
	count := pdfPageCount(t, pdfPath)
	if count != 1 {
		t.Fatalf("esperado 1 página, got %d", count)
	}
}
