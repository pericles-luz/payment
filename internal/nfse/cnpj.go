package nfse

import "github.com/ia-dev-sindireceita/payment/internal/nfse/custody"

// ValidCNPJ reports whether s (punctuation allowed) is a CNPJ with correct check
// digits and not a repeated-character sequence. The first 12 positions may carry
// letters (the alphanumeric CNPJ); the two check digits are always numeric.
func ValidCNPJ(s string) bool {
	d := custody.NormalizeCNPJ(s)
	if !cnpjShapeRe.MatchString(d) {
		return false
	}
	same := true
	for i := 1; i < 14; i++ {
		if d[i] != d[0] {
			same = false
			break
		}
	}
	if same {
		return false
	}
	return cnpjDigit(d[:12], 5) == d[12] && cnpjDigit(d[:13], 6) == d[13]
}

// cnpjDigit computes the next check digit for base with weights starting at
// start and cycling 9..2. A character is worth its ASCII code minus 48, which is
// the digit itself for 0-9 and 17..42 for A-Z.
func cnpjDigit(base string, start int) byte {
	sum, w := 0, start
	for i := 0; i < len(base); i++ {
		sum += int(base[i]-'0') * w
		w--
		if w < 2 {
			w = 9
		}
	}
	r := sum % 11
	if r < 2 {
		return '0'
	}
	return byte('0' + 11 - r)
}
