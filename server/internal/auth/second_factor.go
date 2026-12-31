package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/gorm"
)

// Every login goes through SecondFactor: a correct password, or a completed
// single sign-on, earns a challenge, and only spending the challenge earns a
// session. An account without an authenticator gets a challenge to enroll one;
// there is no path that skips it.

const (
	verifyChallengeTTL = 5 * time.Minute
	enrollChallengeTTL = 10 * time.Minute // may include installing an app
	ssoChallengeTTL    = 2 * time.Minute  // only has to last a redirect

	// A challenge dies after this many wrong codes.
	maxChallengeFailures = 5
	// An attacker who has the first factor can always get another challenge, so
	// wrong authenticator codes are also counted per user. From this many in a
	// row on, each one locks code entry for twice as long as the last, up to
	// maxTOTPLock. Recovery codes keep working meanwhile: they are too long to
	// guess, and the owner may need one to get past an attacker's lock.
	totpFailuresBeforeLock = 5
	firstTOTPLock          = time.Minute
	maxTOTPLock            = time.Hour
)

var (
	// ErrInvalidCode covers wrong, already used and malformed codes alike.
	ErrInvalidCode = errors.New("invalid or already used code")
	// ErrChallengeInvalid means the login has to start over at the first factor.
	ErrChallengeInvalid = errors.New("sign-in attempt is unknown, expired or already used")
	// ErrTooManyCodes is the ErrChallengeInvalid of a wrong code that used up
	// its challenge.
	ErrTooManyCodes = fmt.Errorf("too many wrong codes: %w", ErrChallengeInvalid)
	// ErrNotEnrolled is returned to a signed-in user with no authenticator.
	ErrNotEnrolled = errors.New("two-factor authentication is not set up")
	// ErrCodeRequired is returned when no code came with a request that takes one.
	ErrCodeRequired = errors.New("enter the current code from your authenticator, or a recovery code")
	// ErrWrongPassword is returned when re-authentication fails on the password.
	ErrWrongPassword = errors.New("password is incorrect")
)

// LockedError means too many wrong codes; nothing was checked.
type LockedError struct{ RetryAfter time.Duration }

func (e *LockedError) Error() string { return "too many wrong codes, try again later" }

// SecondFactor enrolls and checks authenticators.
type SecondFactor struct {
	Box *SecretBox
	// Now is the clock; tests replace it.
	Now func() time.Time
	// AccountSuffix is appended to the username in authenticator apps ("@host"),
	// to tell several Tolato servers apart.
	AccountSuffix string
}

func NewSecondFactor(box *SecretBox, accountSuffix string) *SecondFactor {
	return &SecondFactor{Box: box, Now: time.Now, AccountSuffix: accountSuffix}
}

// Challenge is an unfinished login. Secret and URI are set when the user has to
// load a new secret into their authenticator.
type Challenge struct {
	Token       string
	ExpiresAt   time.Time
	Secret, URI string
}

// Begin starts the second step for a user who has just passed the first.
func (s *SecondFactor) Begin(u *model.User) (*Challenge, error) {
	t, err := store.GetUserTOTP(store.DB, u.ID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return s.newChallenge(u, model.ChallengeEnroll)
	}
	return s.newChallenge(u, model.ChallengeVerify)
}

// BeginSSO records that u has completed single sign-on. That is learned in a
// redirect, which can't hand the browser a secret without it ending up in the
// URL or history. So the token returned here only buys one RedeemSSO.
func (s *SecondFactor) BeginSSO(u *model.User) (token string, err error) {
	ch, err := s.newChallenge(u, model.ChallengeSSO)
	if err != nil {
		return "", err
	}
	return ch.Token, nil
}

// RedeemSSO spends a token from BeginSSO and starts the second step.
func (s *SecondFactor) RedeemSSO(token string) (*Challenge, error) {
	u, err := s.spend(token, []string{model.ChallengeSSO}, func(tx *gorm.DB, _ *model.User, _ *model.LoginChallenge) error {
		return store.DeleteLoginChallenge(tx, hashChallengeToken(token))
	})
	if err != nil {
		return nil, err
	}
	return s.Begin(u)
}

func (s *SecondFactor) newChallenge(u *model.User, purpose string) (*Challenge, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	now := s.Now()
	ttl := verifyChallengeTTL
	out := &Challenge{Token: base64.RawURLEncoding.EncodeToString(raw)}
	row := &model.LoginChallenge{
		TokenHash:     hashChallengeToken(out.Token),
		UserID:        u.ID,
		Purpose:       purpose,
		CredentialTag: credentialTag(u),
	}
	switch purpose {
	case model.ChallengeSSO:
		ttl = ssoChallengeTTL
	case model.ChallengeEnroll, model.ChallengeRebind:
		ttl = enrollChallengeTTL
		secret := make([]byte, totpSecretBytes)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		sealed, err := s.Box.Seal(secret, pendingContext(u.ID))
		if err != nil {
			return nil, err
		}
		row.SecretEnc = sealed
		out.Secret = base32NoPad.EncodeToString(secret)
		out.URI = otpauthURI(secret, u.Username+s.AccountSuffix)
	}
	out.ExpiresAt = now.Add(ttl)
	row.ExpiresAt = out.ExpiresAt.Unix()
	if err := store.CreateLoginChallenge(row, now); err != nil {
		return nil, fmt.Errorf("store login challenge: %w", err)
	}
	return out, nil
}

// Verify spends a login challenge on a code from the user's authenticator, or
// one of their recovery codes. On success the returned user may be given a
// session. With an error, it is only whose login failed, or nil if unknown.
func (s *SecondFactor) Verify(token, code string) (*model.User, error) {
	return s.spend(token, []string{model.ChallengeVerify}, func(tx *gorm.DB, u *model.User, _ *model.LoginChallenge) error {
		if err := s.check(tx, u, code); err != nil {
			return err
		}
		return store.DeleteLoginChallenge(tx, hashChallengeToken(token))
	})
}

// Enroll activates the secret behind an enrollment challenge, given a code that
// proves the user's authenticator holds it. It returns the user, who may now be
// given a session, and their recovery codes, which can't be retrieved again.
// All the user's earlier sessions end. With an error, the user is as in Verify.
func (s *SecondFactor) Enroll(token, code string) (*model.User, []string, error) {
	var recovery []string
	u, err := s.spend(token, []string{model.ChallengeEnroll, model.ChallengeRebind}, func(tx *gorm.DB, u *model.User, ch *model.LoginChallenge) error {
		existing, err := store.GetUserTOTP(tx, u.ID)
		if err != nil {
			return err
		}
		// The first factor alone may set up a missing authenticator, never
		// replace one that another login has set up in the meantime.
		if (existing != nil) != (ch.Purpose == model.ChallengeRebind) {
			return ErrChallengeInvalid
		}
		secret, _, err := s.Box.Open(ch.SecretEnc, pendingContext(u.ID))
		if err != nil {
			return err
		}
		step, ok := matchTOTP(secret, normalizeCode(code), s.Now(), 0)
		if !ok {
			return ErrInvalidCode
		}
		sealed, err := s.Box.Seal(secret, activeContext(u.ID))
		if err != nil {
			return err
		}
		codes, hashes, err := newRecoveryCodes(u.ID)
		if err != nil {
			return err
		}
		// Also deletes this challenge, along with any others.
		if err := store.ReplaceUserTOTP(tx, &model.UserTOTP{UserID: u.ID, SecretEnc: sealed, LastUsedStep: step}, hashes); err != nil {
			return err
		}
		recovery = codes
		return store.EndSessions(tx, u)
	})
	if err != nil {
		return u, nil, err
	}
	return u, recovery, nil
}

// BeginRebind lets a signed-in user move to a new authenticator. The old one
// stays in force until Enroll has checked a code from the new one.
func (s *SecondFactor) BeginRebind(userID, password, code string) (*Challenge, error) {
	u, err := s.reauthenticate(userID, password, code, nil)
	if err != nil {
		return nil, err
	}
	return s.newChallenge(u, model.ChallengeRebind)
}

// NewRecoveryCodes voids a signed-in user's recovery codes and returns new ones.
func (s *SecondFactor) NewRecoveryCodes(userID, password, code string) ([]string, error) {
	var recovery []string
	_, err := s.reauthenticate(userID, password, code, func(tx *gorm.DB, u *model.User) error {
		codes, hashes, err := newRecoveryCodes(u.ID)
		if err != nil {
			return err
		}
		recovery = codes
		return store.ReplaceRecoveryCodes(tx, u.ID, hashes)
	})
	if err != nil {
		return nil, err
	}
	return recovery, nil
}

// ChangePassword replaces the password of a signed-in user of a local account.
// It takes the current one and, from a user with an authenticator, a code: a
// stolen session is not enough, nor is one with a password seen over a shoulder.
// All the user's sessions end, and the user returned may be given a new one. The
// audit entry commits with the change or not at all.
func (s *SecondFactor) ChangePassword(userID, current, code, next string, audit *model.AuditLog) (*model.User, error) {
	before, err := store.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	// Both outside the lock, because bcrypt is slow.
	if !CheckPassword(before.PasswordHash, current) {
		return nil, ErrWrongPassword
	}
	hash, err := HashPassword(next)
	if err != nil {
		return nil, err
	}
	return s.locked(userID, func(tx *gorm.DB, u *model.User) error {
		if credentialTag(u) != credentialTag(before) {
			return ErrWrongPassword
		}
		t, err := store.GetUserTOTP(tx, u.ID)
		if err != nil {
			return err
		}
		if t != nil {
			if normalizeCode(code) == "" {
				return ErrCodeRequired
			}
			if err := s.check(tx, u, code); err != nil {
				return err
			}
		}
		return store.ChangePassword(tx, u, hash, audit)
	})
}

// reauthenticate checks password and code together, then runs then in the same
// transaction. A single sign-on account has no password to ask for, so there
// the code has to come from the authenticator itself.
func (s *SecondFactor) reauthenticate(userID, password, code string, then func(tx *gorm.DB, u *model.User) error) (*model.User, error) {
	before, err := store.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	if before.AuthSource == model.AuthSourceOIDC {
		if !isTOTPCode(normalizeCode(code)) {
			return nil, ErrInvalidCode
		}
	} else if !CheckPassword(before.PasswordHash, password) { // outside the lock, because bcrypt is slow
		return nil, ErrWrongPassword
	}
	return s.locked(userID, func(tx *gorm.DB, u *model.User) error {
		if credentialTag(u) != credentialTag(before) {
			return ErrWrongPassword
		}
		if err := s.check(tx, u, code); err != nil {
			return err
		}
		if then == nil {
			return nil
		}
		return then(tx, u)
	})
}

// spend resolves a challenge token and runs fn on it under the user's lock. A
// wrong code counts against the challenge; fn must delete it on success. If the
// token belongs to a user, they are returned even with an error.
func (s *SecondFactor) spend(token string, purposes []string, fn func(tx *gorm.DB, u *model.User, ch *model.LoginChallenge) error) (*model.User, error) {
	hash := hashChallengeToken(token)
	// Only to learn whose lock to take; everything is read again under it.
	found, err := store.GetLoginChallenge(store.DB, hash, s.Now())
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrChallengeInvalid
	}
	u, err := s.locked(found.UserID, func(tx *gorm.DB, u *model.User) error {
		ch, err := store.GetLoginChallenge(tx, hash, s.Now())
		if err != nil {
			return err
		}
		if ch == nil || !slices.Contains(purposes, ch.Purpose) || ch.CredentialTag != credentialTag(u) || u.Status != model.UserStatusActive {
			return ErrChallengeInvalid
		}
		err = fn(tx, u, ch)
		if !errors.Is(err, ErrInvalidCode) {
			return err
		}
		if ch.FailedAttempts+1 >= maxChallengeFailures {
			if err := store.DeleteLoginChallenge(tx, hash); err != nil {
				return err
			}
			return ErrTooManyCodes
		}
		if err := store.SetLoginChallengeFailures(tx, hash, ch.FailedAttempts+1); err != nil {
			return err
		}
		return ErrInvalidCode
	})
	if errors.Is(err, gorm.ErrRecordNotFound) { // the account was deleted
		return nil, ErrChallengeInvalid
	}
	return u, err
}

// locked runs fn under the user's lock. A refusal is an outcome, not a failure:
// the attempt counters fn wrote have to be committed, so it doesn't roll back.
// The user is returned with any error that came up after they were found.
func (s *SecondFactor) locked(userID string, fn func(tx *gorm.DB, u *model.User) error) (*model.User, error) {
	var user *model.User
	var refusal error
	err := store.WithUserLocked(userID, func(tx *gorm.DB, u *model.User) error {
		user = u
		err := fn(tx, u)
		var lockedErr *LockedError
		if errors.Is(err, ErrInvalidCode) || errors.Is(err, ErrChallengeInvalid) || errors.Is(err, ErrWrongPassword) ||
			errors.Is(err, ErrNotEnrolled) || errors.Is(err, ErrCodeRequired) || errors.As(err, &lockedErr) {
			refusal = err
			return nil
		}
		return err
	})
	if err == nil {
		err = refusal
	}
	return user, err
}

// check accepts an authenticator code or a recovery code, and uses it up.
func (s *SecondFactor) check(tx *gorm.DB, u *model.User, code string) error {
	t, err := store.GetUserTOTP(tx, u.ID)
	if err != nil {
		return err
	}
	if t == nil {
		return ErrNotEnrolled
	}
	code = normalizeCode(code)
	if !isTOTPCode(code) {
		if len(code) != recoveryCodeChars {
			return ErrInvalidCode
		}
		ok, err := store.UseRecoveryCode(tx, u.ID, hashRecoveryCode(u.ID, code))
		if err != nil {
			return err
		}
		if !ok {
			return ErrInvalidCode
		}
		log.Printf("[auth] user %s used a recovery code", u.ID)
		return nil
	}

	now := s.Now()
	if wait := time.Unix(t.LockedUntil, 0).Sub(now); wait > 0 {
		return &LockedError{RetryAfter: wait}
	}
	secret, stale, err := s.Box.Open(t.SecretEnc, activeContext(u.ID))
	if err != nil {
		return fmt.Errorf("authenticator of user %s: %w", u.ID, err)
	}
	step, ok := matchTOTP(secret, code, now, t.LastUsedStep)
	if ok {
		sealed := t.SecretEnc
		if stale {
			if sealed, err = s.Box.Seal(secret, activeContext(u.ID)); err != nil {
				return err
			}
		}
		ok, err = store.UseTOTPStep(tx, u.ID, step, sealed)
		if err != nil {
			return err
		}
	}
	if ok {
		return nil
	}
	failures := t.FailedAttempts + 1
	var lockedUntil int64
	if d := totpLock(failures); d > 0 {
		lockedUntil = now.Add(d).Unix()
		log.Printf("[auth] user %s: %d wrong authenticator codes in a row, locked for %s", u.ID, failures, d)
	}
	if err := store.RecordTOTPFailure(tx, u.ID, failures, lockedUntil); err != nil {
		return err
	}
	return ErrInvalidCode
}

// totpLock returns how long the n-th wrong code in a row locks code entry.
func totpLock(n int) time.Duration {
	if n < totpFailuresBeforeLock {
		return 0
	}
	d := firstTOTPLock
	for i := totpFailuresBeforeLock; i < n && d < maxTOTPLock; i++ {
		d *= 2
	}
	return min(d, maxTOTPLock)
}

// SecretBox contexts. A secret still waiting to be confirmed doesn't open as an
// active one, nor the other way round.
func pendingContext(userID string) string { return "challenge:" + userID }
func activeContext(userID string) string  { return "totp:" + userID }

func hashChallengeToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// credentialTag changes whenever the user's password changes or their sessions
// are ended.
func credentialTag(u *model.User) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s", u.SessionEpoch, u.PasswordHash)))
	return hex.EncodeToString(sum[:])
}
