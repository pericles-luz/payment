package nfse

import "testing"

func TestValidCNPJ(t *testing.T) {
	cases := map[string]bool{
		"67.188.163/0001-10": true,
		"57151944000187":     true,
		"47064135000184":     true,
		"57151944000188":     false,
		"11111111111111":     false,
		"5715194400018":      false,
		"":                   false,
		"12.ABC.345/01DE-35": true, // the Receita's own example
		"12abc34501de35":     true,
		"12ABC34501DE36":     false,
		"12ABC34501DEA5":     false, // check digits are always numeric
	}
	for in, want := range cases {
		if got := ValidCNPJ(in); got != want {
			t.Errorf("ValidCNPJ(%q) = %v, want %v", in, got, want)
		}
	}
}
