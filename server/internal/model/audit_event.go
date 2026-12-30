package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
	"unicode"
)

// Audit rows about accounts and credentials rather than about a node. They have
// an empty NodeID, which is what keeps them out of every non-admin's view, and
// say what happened in Metadata under these keys. The web UI translates the
// values, so a new one needs an entry in its locales.
//
// No row may hold a password, code, token or key, nor an error message that
// might quote one. A credential is named by its id, display prefix or
// fingerprint.
const (
	AuditEvent    = "event"
	AuditMethod   = "method"
	AuditResult   = "result"
	AuditReason   = "reason" // why a failure failed, from a fixed set
	AuditUsername = "username"
)

// Values of AuditEvent.
const (
	EventLogin                    = "login"
	EventTOTPRebind               = "totp_rebind"    // asking to change authenticators
	EventRecoveryCodes            = "recovery_codes" // asking for new recovery codes
	EventTOTPReset                = "totp_reset"
	EventAPIKeyCreated            = "api_key_created"
	EventRegistrationTokenCreated = "registration_token_created"
	EventNodeSecretCreated        = "node_secret_created"
)

// Values of AuditMethod.
const (
	MethodPassword   = "password"
	MethodOIDC       = "oidc"
	MethodTOTP       = "totp"
	MethodRecovery   = "recovery"
	MethodTOTPEnroll = "totp_enroll"
)

// Values of AuditResult.
const (
	ResultSuccess     = "success"
	ResultFirstFactor = "first_factor" // right so far; the second step is still due
	ResultFailure     = "failure"
)

// maxAuditText is how much of a name an audit row keeps, in characters.
const maxAuditText = 128

// AuditText makes a name that somebody else chose fit for an audit row: bounded,
// on one line, and without characters that hide or reorder their neighbours.
func AuditText(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	n := 0
	for i := range s {
		if n == maxAuditText-1 && len([]rune(s[i:])) > 1 {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

// AuditTime is how an audit row's metadata writes a time.
func AuditTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Fingerprint identifies a random token without revealing it. Only for values
// with too much entropy to guess.
func Fingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:6])
}
