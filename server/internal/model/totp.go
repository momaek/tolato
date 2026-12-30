package model

import "time"

// Two-factor sign-in. These live outside the users table so that nothing which
// loads or serializes a User can pick a secret up by accident.
//
// Column types are plain text and integers (times that queries compare are unix
// seconds), which mean the same thing on every SQL database.

// UserTOTP is a user's active authenticator. A row exists only once a code from
// it has been checked; until then the secret sits in the LoginChallenge.
type UserTOTP struct {
	UserID string `json:"-" gorm:"primaryKey;type:text"`
	// SecretEnc is sealed with auth.SecretBox; never the bare secret.
	SecretEnc string `json:"-" gorm:"type:text;not null"`
	// LastUsedStep is the newest 30-second step a code was accepted for. Codes
	// for it and anything older are refused, so none works twice.
	LastUsedStep int64 `json:"-" gorm:"not null;default:0"`
	// FailedAttempts counts wrong codes in a row, across logins.
	FailedAttempts int       `json:"-" gorm:"not null;default:0"`
	LockedUntil    int64     `json:"-" gorm:"not null;default:0"` // unix seconds
	CreatedAt      time.Time `json:"-" gorm:"autoCreateTime"`
}

func (UserTOTP) TableName() string { return "user_totp" }

// TOTPRecoveryCode is one unused recovery code. Using it deletes the row.
type TOTPRecoveryCode struct {
	UserID   string `json:"-" gorm:"primaryKey;type:text"`
	CodeHash string `json:"-" gorm:"primaryKey;type:text"`
}

func (TOTPRecoveryCode) TableName() string { return "totp_recovery_codes" }

// What a LoginChallenge may be spent on.
const (
	ChallengeVerify = "verify" // password or SSO accepted; a code is still owed
	ChallengeEnroll = "enroll" // password or SSO accepted; no authenticator yet
	ChallengeRebind = "rebind" // signed-in user replacing their authenticator
	ChallengeSSO    = "sso"    // SSO accepted; good only for one of the first two
)

// LoginChallenge stands between a correct password, or a completed single
// sign-on, and a session. The holder's token is random, not a JWT, so no session
// or API-key check can accept it.
type LoginChallenge struct {
	TokenHash string `json:"-" gorm:"primaryKey;type:text"`
	UserID    string `json:"-" gorm:"type:text;not null;index"`
	Purpose   string `json:"-" gorm:"type:text;not null"`
	// CredentialTag fingerprints the password and session epoch the challenge
	// was earned with. A password change or TOTP reset voids it.
	CredentialTag  string `json:"-" gorm:"type:text;not null"`
	SecretEnc      string `json:"-" gorm:"type:text"` // the pending secret; enroll and rebind only
	FailedAttempts int    `json:"-" gorm:"not null;default:0"`
	ExpiresAt      int64  `json:"-" gorm:"not null;index"` // unix seconds
	CreatedAt      int64  `json:"-" gorm:"not null;autoCreateTime:nano"`
}

func (LoginChallenge) TableName() string { return "login_challenges" }
