package auth

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
	"time"
)

// RFC 6238 appendix B, SHA-1, cut to the last six digits.
func TestTOTPCodeMatchesRFC6238(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471",
		1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		if got := totpCode(secret, totpStep(time.Unix(unix, 0))); got != want {
			t.Errorf("T=%d: got %s, want %s", unix, got, want)
		}
	}
}

func TestMatchTOTPWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1_800_000_000, 0)
	cur := totpStep(now)
	for off, want := range map[int64]bool{-2: false, -1: true, 0: true, 1: true, 2: false} {
		step, ok := matchTOTP(secret, totpCode(secret, cur+off), now, 0)
		if ok != want || (ok && step != cur+off) {
			t.Errorf("offset %d: got step %d ok=%v, want ok=%v", off, step, ok, want)
		}
	}
	if _, ok := matchTOTP(secret, totpCode(secret, cur), now, cur); ok {
		t.Error("a code was accepted for a step already used")
	}
	if _, ok := matchTOTP(secret, totpCode(secret, cur-1), now, cur); ok {
		t.Error("a code was accepted for a step older than the last one used")
	}
	if _, ok := matchTOTP(secret, totpCode(secret, cur+1), now, cur); !ok {
		t.Error("a code for the next step was refused")
	}
}

func TestOTPAuthURI(t *testing.T) {
	u, err := url.Parse(otpauthURI([]byte("12345678901234567890"), "a b/c@tolato.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/Tolato:a b/c@tolato.example.com" ||
		q.Get("secret") != "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" || q.Get("issuer") != "Tolato" ||
		q.Get("digits") != "6" || q.Get("period") != "30" || q.Get("algorithm") != "SHA1" {
		t.Errorf("unexpected URI %s", u)
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, hashes, err := newRecoveryCodes("u1")
	if err != nil || len(codes) != recoveryCodeCount || len(hashes) != recoveryCodeCount {
		t.Fatalf("got %d codes, %d hashes, %v", len(codes), len(hashes), err)
	}
	seen := map[string]bool{}
	for i, c := range codes {
		if len(c) != 23 || seen[c] {
			t.Errorf("bad or repeated code %q", c)
		}
		seen[c] = true
		// Retyped in lower case with spaces it is still the same code.
		if hashRecoveryCode("u1", normalizeCode(" "+strings.ToLower(strings.ReplaceAll(c, "-", " ")))) != hashes[i] {
			t.Errorf("%q does not survive normalization", c)
		}
		if hashRecoveryCode("u2", normalizeCode(c)) == hashes[i] {
			t.Error("the hash is not bound to the user")
		}
	}
}

func TestTOTPLockSchedule(t *testing.T) {
	for n, want := range map[int]time.Duration{
		1: 0, 4: 0, 5: time.Minute, 6: 2 * time.Minute, 10: 32 * time.Minute, 11: time.Hour, 1_000_000: time.Hour,
	} {
		if got := totpLock(n); got != want {
			t.Errorf("after %d failures: %s, want %s", n, got, want)
		}
	}
}

func TestSecretBox(t *testing.T) {
	box, err := NewSecretBox("key one")
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("12345678901234567890")
	sealed, err := box.Seal(secret, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := box.Seal(secret, "u1"); again == sealed {
		t.Error("sealing twice gave the same ciphertext")
	}

	// A new box from the same config is what a restart amounts to.
	restarted, _ := NewSecretBox("key one")
	if got, stale, err := restarted.Open(sealed, "u1"); err != nil || stale || string(got) != string(secret) {
		t.Errorf("after a restart: %q stale=%v %v", got, stale, err)
	}
	if _, _, err := box.Open(sealed, "u2"); err == nil {
		t.Error("opened with another user's context")
	}
	raw, _ := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
	raw[len(raw)-1] ^= 1
	for _, bad := range []string{sealedPrefix + base64.RawStdEncoding.EncodeToString(raw), "", "v1:", "v1:AAAA", "v1:!", "plain"} {
		if _, _, err := box.Open(bad, "u1"); err == nil {
			t.Errorf("opened %q", bad)
		}
	}

	replaced, _ := NewSecretBox("key two")
	if _, _, err := replaced.Open(sealed, "u1"); err == nil {
		t.Error("opened with a different key")
	}
	rotated, _ := NewSecretBox("key two", "key one")
	if got, stale, err := rotated.Open(sealed, "u1"); err != nil || !stale || string(got) != string(secret) {
		t.Errorf("with the old key listed: %q stale=%v %v", got, stale, err)
	}
	if _, err := NewSecretBox(""); err == nil {
		t.Error("accepted an empty key")
	}
	if _, err := NewSecretBox("key", ""); err == nil {
		t.Error("accepted an empty previous key")
	}
}
