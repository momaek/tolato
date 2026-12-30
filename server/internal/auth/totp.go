package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/momaek/tolato/server/internal/model"
)

// RFC 6238 with the parameters every authenticator app assumes: SHA-1, six
// digits, thirty seconds.
const (
	totpPeriod      = 30
	totpSkew        = 1 // steps of clock drift accepted either way
	totpSecretBytes = 20
)

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// totpCode is RFC 4226 HOTP over the time step.
func totpCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:])&0x7fffffff)%1_000_000)
}

// matchTOTP returns the time step code belongs to. Steps up to lastUsed are
// spent and never match.
func matchTOTP(secret []byte, code string, now time.Time, lastUsed int64) (step int64, ok bool) {
	for s := totpStep(now) - totpSkew; s <= totpStep(now)+totpSkew; s++ {
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, s)), []byte(code)) == 1 && s > lastUsed {
			step, ok = s, true
		}
	}
	return step, ok
}

// otpauthURI is what the enrollment QR code encodes.
func otpauthURI(secret []byte, account string) string {
	const issuer = "Tolato"
	q := url.Values{
		"secret":    {base32NoPad.EncodeToString(secret)},
		"issuer":    {issuer},
		"algorithm": {"SHA1"},
		"digits":    {"6"},
		"period":    {fmt.Sprint(totpPeriod)},
	}
	return "otpauth://totp/" + url.PathEscape(issuer+":"+account) + "?" + q.Encode()
}

// Recovery codes are 100 random bits, shown as four groups of five base32
// characters. At that size a plain hash can't be searched, so there is nothing
// for a slow password hash to add.
const (
	recoveryCodeCount = 10
	recoveryCodeChars = 20
)

// newRecoveryCodes returns fresh codes and the hashes to store for them.
func newRecoveryCodes(userID string) (codes, hashes []string, err error) {
	for range recoveryCodeCount {
		b := make([]byte, 13)
		if _, err := rand.Read(b); err != nil {
			return nil, nil, err
		}
		c := base32NoPad.EncodeToString(b)[:recoveryCodeChars]
		codes = append(codes, c[:5]+"-"+c[5:10]+"-"+c[10:15]+"-"+c[15:])
		hashes = append(hashes, hashRecoveryCode(userID, c))
	}
	return codes, hashes, nil
}

func hashRecoveryCode(userID, normalized string) string {
	sum := sha256.Sum256([]byte("tolato/recovery-code/v1\x00" + userID + "\x00" + normalized))
	return hex.EncodeToString(sum[:])
}

// normalizeCode strips what people add when retyping a code.
func normalizeCode(code string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "\t", "", "\n", "").Replace(code))
}

// CodeMethod says what kind of code this looks like, for the audit log:
// model.MethodRecovery or model.MethodTOTP.
func CodeMethod(code string) string {
	if len(normalizeCode(code)) == recoveryCodeChars {
		return model.MethodRecovery
	}
	return model.MethodTOTP
}

// isTOTPCode tells a six-digit code from a recovery code.
func isTOTPCode(normalized string) bool {
	if len(normalized) != 6 {
		return false
	}
	for _, r := range normalized {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
