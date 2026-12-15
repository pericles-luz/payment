package app

import (
	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

// errPlatformCertificate rejects a per-tenant certificate for a bank that
// authenticates with the platform's own mTLS certificate (Sicoob). Storing one
// would be dead material that an operator could mistake for the live identity.
var errPlatformCertificate = shared.NewValidationError("bank", "este banco usa o certificado da plataforma; não há certificado por empresa")

// validateSecretForBank applies the bank's credential model to the secret before
// any write. A bank that requires a client secret (C6) must receive one; a bank
// whose OAuth2 client is authenticated by the platform certificate (Sicoob) must
// NOT — a supplied secret is rejected instead of stored unused. The value is never
// echoed (threat C1/C4).
func validateSecretForBank(bankID, secret string) error {
	if ports.BankRequiresSecret(bankID) {
		if secret == "" {
			return shared.NewValidationError("secret", "is required")
		}
		return nil
	}
	if secret != "" {
		return shared.NewValidationError("secret", "must be empty for this bank")
	}
	return nil
}
