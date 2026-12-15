package sicoob

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ia-dev-sindireceita/payment/internal/domain/shared"
)

// Error is an upstream Sicoob failure. It wraps a shared sentinel (Unwrap) so the
// HTTP layer maps it like every other bank error, and it never carries a response
// body, token or credential — only the status and a bounded machine code.
type Error struct {
	Op         string
	StatusCode int
	Code       string

	detail   string
	sentinel error
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "sicoob %s: ", e.Op)
	switch {
	case e.detail != "":
		b.WriteString(e.detail)
	case e.StatusCode == 0:
		b.WriteString("upstream transport failure")
	case e.Code != "":
		fmt.Fprintf(&b, "upstream status %d (code %q)", e.StatusCode, e.Code)
	default:
		fmt.Fprintf(&b, "upstream status %d", e.StatusCode)
	}
	fmt.Fprintf(&b, ": %v", e.sentinel)
	return b.String()
}

func (e *Error) Unwrap() error { return e.sentinel }

func transportError(op string) *Error {
	return &Error{Op: op, sentinel: shared.ErrUnavailable}
}

func validationError(op string) *Error {
	return &Error{Op: op, sentinel: shared.ErrValidation}
}

func mapError(op string, status int, body []byte) *Error {
	e := &Error{Op: op, StatusCode: status, Code: parseErrorCode(body), sentinel: sentinelForStatus(status)}
	attrs := []any{slog.String("op", op), slog.Int("status", status)}
	if e.Code != "" {
		attrs = append(attrs, slog.String("psp_code", e.Code))
	}
	slog.Warn("sicoob.psp_rejected", attrs...)
	return e
}

func sentinelForStatus(status int) error {
	switch {
	case status == 400, status == 422:
		return shared.ErrValidation
	case status == 401, status == 403:
		return shared.ErrUnauthorized
	case status == 404:
		return shared.ErrNotFound
	case status == 409:
		return shared.ErrConflict
	default:
		return shared.ErrUnavailable
	}
}

// errorEnvelope covers the shapes the Sicoob APIs answer with: OAuth2 ("error"),
// BACEN problem+json ("type"/"title"), and the Cobrança "mensagens" list.
type errorEnvelope struct {
	Error     string `json:"error"`
	Type      string `json:"type"`
	Mensagens []struct {
		Codigo string `json:"codigo"`
	} `json:"mensagens"`
}

const maxCodeLength = 64

// parseErrorCode extracts a short machine code, dropping anything that is not a
// plain token so a hostile body cannot inject text into logs.
func parseErrorCode(body []byte) string {
	var env errorEnvelope
	if len(body) == 0 || json.Unmarshal(body, &env) != nil {
		return ""
	}
	code := env.Error
	if code == "" && len(env.Mensagens) > 0 {
		code = env.Mensagens[0].Codigo
	}
	if code == "" && env.Type != "" {
		code = env.Type[strings.LastIndex(env.Type, "/")+1:]
	}
	if len(code) > maxCodeLength {
		return ""
	}
	for _, r := range code {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return ""
		}
	}
	return code
}
