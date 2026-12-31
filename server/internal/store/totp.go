package store

import (
	"log"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// maxLoginChallenges is how many unfinished logins one user may have open.
// Older ones are dropped, so repeated logins can't pile up rows.
const maxLoginChallenges = 10

// WithUserLocked runs fn in a transaction holding the user's row lock. Every
// change to a user's second factor goes through here, which is what makes
// "count this failure", "use this code once" and "activate this secret" safe
// against parallel requests. An error from fn rolls everything back.
func WithUserLocked(userID string, fn func(tx *gorm.DB, u *model.User) error) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var u model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&u, "id = ?", userID).Error; err != nil {
			return err
		}
		return fn(tx, &u)
	})
}

// GetUserTOTP returns the user's active authenticator, or nil if there is none.
func GetUserTOTP(tx *gorm.DB, userID string) (*model.UserTOTP, error) {
	var t model.UserTOTP
	// Find rather than First: having none is normal and not worth a log line.
	res := tx.Where("user_id = ?", userID).Limit(1).Find(&t)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	return &t, nil
}

// TOTPUserIDs returns the set of users who have an active authenticator.
func TOTPUserIDs() (map[string]bool, error) {
	var ids []string
	if err := DB.Model(&model.UserTOTP{}).Pluck("user_id", &ids).Error; err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set, nil
}

// ReplaceUserTOTP makes t the user's only authenticator and codeHashes their
// only recovery codes. Outstanding challenges die with the old state.
func ReplaceUserTOTP(tx *gorm.DB, t *model.UserTOTP, codeHashes []string) error {
	if err := deleteTOTP(tx, t.UserID); err != nil {
		return err
	}
	if err := tx.Create(t).Error; err != nil {
		return err
	}
	return ReplaceRecoveryCodes(tx, t.UserID, codeHashes)
}

// UseTOTPStep records an accepted code and clears the failure count. It reports
// false if that step, or a later one, was already used.
func UseTOTPStep(tx *gorm.DB, userID string, step int64, secretEnc string) (bool, error) {
	res := tx.Model(&model.UserTOTP{}).
		Where("user_id = ? AND last_used_step < ?", userID, step).
		Updates(map[string]any{"last_used_step": step, "failed_attempts": 0, "locked_until": 0, "secret_enc": secretEnc})
	return res.RowsAffected == 1, res.Error
}

// RecordTOTPFailure stores the new failure count and lockout.
func RecordTOTPFailure(tx *gorm.DB, userID string, failures int, lockedUntil int64) error {
	return tx.Model(&model.UserTOTP{}).Where("user_id = ?", userID).
		Updates(map[string]any{"failed_attempts": failures, "locked_until": lockedUntil}).Error
}

// ReplaceRecoveryCodes voids every existing recovery code and stores new ones.
func ReplaceRecoveryCodes(tx *gorm.DB, userID string, codeHashes []string) error {
	if err := tx.Where("user_id = ?", userID).Delete(&model.TOTPRecoveryCode{}).Error; err != nil {
		return err
	}
	rows := make([]model.TOTPRecoveryCode, len(codeHashes))
	for i, h := range codeHashes {
		rows[i] = model.TOTPRecoveryCode{UserID: userID, CodeHash: h}
	}
	return tx.Create(&rows).Error
}

// UseRecoveryCode deletes the code and reports whether it existed. Of two
// callers racing with one code, only one deletes the row.
func UseRecoveryCode(tx *gorm.DB, userID, codeHash string) (bool, error) {
	res := tx.Where("user_id = ? AND code_hash = ?", userID, codeHash).Delete(&model.TOTPRecoveryCode{})
	return res.RowsAffected == 1, res.Error
}

// CountRecoveryCodes returns how many unused recovery codes the user has.
func CountRecoveryCodes(userID string) (int64, error) {
	var n int64
	err := DB.Model(&model.TOTPRecoveryCode{}).Where("user_id = ?", userID).Count(&n).Error
	return n, err
}

// CreateLoginChallenge stores a challenge, dropping expired ones and the user's
// oldest beyond maxLoginChallenges.
func CreateLoginChallenge(ch *model.LoginChallenge, now time.Time) error {
	// Housekeeping only: an expired challenge is refused whether or not it is
	// still there.
	if err := DB.Where("expires_at <= ?", now.Unix()).Delete(&model.LoginChallenge{}).Error; err != nil {
		log.Printf("[auth] failed to remove expired login challenges: %v", err)
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(ch).Error; err != nil {
			return err
		}
		var open []string
		if err := tx.Model(&model.LoginChallenge{}).Where("user_id = ?", ch.UserID).
			Order("created_at DESC").Pluck("token_hash", &open).Error; err != nil {
			return err
		}
		if len(open) <= maxLoginChallenges {
			return nil
		}
		return tx.Where("token_hash IN ?", open[maxLoginChallenges:]).Delete(&model.LoginChallenge{}).Error
	})
}

// GetLoginChallenge returns an unexpired challenge, or nil.
func GetLoginChallenge(tx *gorm.DB, tokenHash string, now time.Time) (*model.LoginChallenge, error) {
	var ch model.LoginChallenge
	res := tx.Where("token_hash = ? AND expires_at > ?", tokenHash, now.Unix()).Limit(1).Find(&ch)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	return &ch, nil
}

// DeleteLoginChallenge spends a challenge.
func DeleteLoginChallenge(tx *gorm.DB, tokenHash string) error {
	return tx.Where("token_hash = ?", tokenHash).Delete(&model.LoginChallenge{}).Error
}

// SetLoginChallengeFailures stores how many wrong codes a challenge has seen.
func SetLoginChallengeFailures(tx *gorm.DB, tokenHash string, failures int) error {
	return tx.Model(&model.LoginChallenge{}).Where("token_hash = ?", tokenHash).
		Update("failed_attempts", failures).Error
}

// EndSessions voids every session token issued to the user so far.
func EndSessions(tx *gorm.DB, u *model.User) error {
	if err := tx.Model(&model.User{}).Where("id = ?", u.ID).
		Update("session_epoch", gorm.Expr("session_epoch + 1")).Error; err != nil {
		return err
	}
	u.SessionEpoch++
	return nil
}

// ResetTOTP removes the user's authenticator and recovery codes and ends their
// sessions, so the next login has to enroll again. API keys are
// separate credentials and stay valid. The audit entry commits with the reset
// or not at all.
func ResetTOTP(userID string, audit *model.AuditLog) error {
	return WithUserLocked(userID, func(tx *gorm.DB, u *model.User) error {
		if err := deleteTOTP(tx, u.ID); err != nil {
			return err
		}
		if err := EndSessions(tx, u); err != nil {
			return err
		}
		audit.Command = "[two-factor reset] user " + u.Username
		audit.Metadata = map[string]string{model.AuditEvent: model.EventTOTPReset, model.AuditUsername: u.Username}
		return createAuditLog(tx, audit)
	})
}

// ChangePassword stores a new password and ends every session that was opened
// with the old one. The audit entry commits with it or not at all.
func ChangePassword(tx *gorm.DB, u *model.User, hash string, audit *model.AuditLog) error {
	if err := tx.Model(&model.User{}).Where("id = ?", u.ID).Update("password_hash", hash).Error; err != nil {
		return err
	}
	if err := EndSessions(tx, u); err != nil {
		return err
	}
	return createAuditLog(tx, audit)
}

// ConvertToOIDC hands a local account over to single sign-on. The local password
// stops being a way in, and logins begun with it can't be finished. The
// authenticator and recovery codes stay: linking an account must not weaken it.
func ConvertToOIDC(userID, subject string) error {
	return WithUserLocked(userID, func(tx *gorm.DB, u *model.User) error {
		if err := tx.Model(u).Updates(map[string]any{
			"auth_source":   model.AuthSourceOIDC,
			"oidc_subject":  &subject,
			"password_hash": "",
		}).Error; err != nil {
			return err
		}
		return tx.Where("user_id = ?", u.ID).Delete(&model.LoginChallenge{}).Error
	})
}

// deleteTOTP removes everything the user's second factor consists of.
func deleteTOTP(tx *gorm.DB, userID string) error {
	for _, m := range []any{&model.UserTOTP{}, &model.TOTPRecoveryCode{}, &model.LoginChallenge{}} {
		if err := tx.Where("user_id = ?", userID).Delete(m).Error; err != nil {
			return err
		}
	}
	return nil
}

// ActiveUsers returns those of the given users who exist and are active, with
// what decides whether a session of theirs still stands: id, role, status and
// session epoch.
func ActiveUsers(userIDs []string) (map[string]*model.User, error) {
	var users []model.User
	err := DB.Select("id", "role", "status", "session_epoch").
		Where("id IN ? AND status = ?", userIDs, model.UserStatusActive).Find(&users).Error
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*model.User, len(users))
	for i := range users {
		byID[users[i].ID] = &users[i]
	}
	return byID, nil
}
