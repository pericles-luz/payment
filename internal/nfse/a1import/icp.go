package a1import

import (
	"crypto/x509"
	"encoding/asn1"
	"regexp"
	"strings"

	"github.com/ia-dev-sindireceita/payment/internal/nfse"
	"github.com/ia-dev-sindireceita/payment/internal/nfse/custody"
)

var (
	oidSubjectAltName = asn1.ObjectIdentifier{2, 5, 29, 17}
	// oidICPBrasilCNPJ is the ICP-Brasil otherName carrying the company's CNPJ
	// in an e-CNPJ certificate (DOC-ICP-04, 2.16.76.1.3.3).
	oidICPBrasilCNPJ = asn1.ObjectIdentifier{2, 16, 76, 1, 3, 3}
	// oidICPBrasilCPF is the otherName carrying the holder's data in an e-CPF:
	// birth date (8), CPF (11) and other documents. An e-CNPJ describes its
	// responsible person under another OID (2.16.76.1.3.4).
	oidICPBrasilCPF = asn1.ObjectIdentifier{2, 16, 76, 1, 3, 1}

	cnpjRe    = regexp.MustCompile(`^[0-9A-Z]{12}[0-9]{2}$`)
	cpfDataRe = regexp.MustCompile(`^[0-9]{19}`)
)

// CNPJFromCert returns the holder CNPJ (normalised) of an ICP-Brasil e-CNPJ
// certificate. It reads the SubjectAltName otherName 2.16.76.1.3.3 and falls
// back to the "RAZAO SOCIAL:CNPJ" Common Name convention. ok is false when
// neither yields a CNPJ.
func CNPJFromCert(leaf *x509.Certificate) (cnpj string, ok bool) {
	if leaf == nil {
		return "", false
	}
	for _, ext := range leaf.Extensions {
		if !ext.Id.Equal(oidSubjectAltName) {
			continue
		}
		if v, ok := otherNameFromSAN(ext.Value, oidICPBrasilCNPJ); ok {
			if c := custody.NormalizeCNPJ(v); cnpjRe.MatchString(c) {
				return c, true
			}
		}
	}
	if i := strings.LastIndex(leaf.Subject.CommonName, ":"); i >= 0 {
		if c := leaf.Subject.CommonName[i+1:]; nfse.ValidCNPJ(c) {
			return custody.NormalizeCNPJ(c), true
		}
	}
	return "", false
}

// isPersonCert reports whether leaf is an ICP-Brasil e-CPF.
func isPersonCert(leaf *x509.Certificate) bool {
	for _, ext := range leaf.Extensions {
		if !ext.Id.Equal(oidSubjectAltName) {
			continue
		}
		if v, ok := otherNameFromSAN(ext.Value, oidICPBrasilCPF); ok && cpfDataRe.MatchString(v) {
			return true
		}
	}
	return false
}

// otherNameFromSAN walks GeneralNames looking for otherName [0] with the given
// type-id; its value is an [0] EXPLICIT string (OCTET/Printable/UTF8).
func otherNameFromSAN(der []byte, oid asn1.ObjectIdentifier) (string, bool) {
	var seq asn1.RawValue
	if _, err := asn1.Unmarshal(der, &seq); err != nil {
		return "", false
	}
	rest := seq.Bytes
	for len(rest) > 0 {
		var gn asn1.RawValue
		var err error
		if rest, err = asn1.Unmarshal(rest, &gn); err != nil {
			return "", false
		}
		if gn.Class != asn1.ClassContextSpecific || gn.Tag != 0 {
			continue
		}
		var typeID asn1.ObjectIdentifier
		valRest, err := asn1.Unmarshal(gn.Bytes, &typeID)
		if err != nil || !typeID.Equal(oid) {
			continue
		}
		var wrapper, inner asn1.RawValue
		if _, err := asn1.Unmarshal(valRest, &wrapper); err != nil {
			continue
		}
		if _, err := asn1.Unmarshal(wrapper.Bytes, &inner); err != nil {
			continue
		}
		return string(inner.Bytes), true
	}
	return "", false
}
