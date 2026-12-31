package handler

import (
	"errors"
	"fmt"
	"log"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/auth"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

// auditBy starts an audit row for something the signed-in caller does: who they
// are and where they are calling from.
func auditBy(c *gin.Context, source string) *model.AuditLog {
	return &model.AuditLog{
		UserID:   middleware.CurrentUserID(c),
		Actor:    middleware.CurrentUsername(c),
		Source:   source,
		SourceIP: middleware.SourceIP(c),
	}
}

// signIn describes one step of a login, or a signed-in user's request to change
// their second factor, for the audit log.
type signIn struct {
	event  string // model.EventLogin if empty
	method string
	result string
	reason string // set on failures
	// user is the account concerned, nil if there is none or it isn't known.
	user *model.User
	// username is the name that was given when user is nil. Anyone can put
	// anything there.
	username string
}

// auditSignIn records s. It can't undo the step it describes, so a failed write
// is only logged. Every public route that gets here must be behind a
// middleware.RateLimit: each call adds a row.
func auditSignIn(c *gin.Context, s signIn) {
	if s.event == "" {
		s.event = model.EventLogin
	}
	if err := store.CreateAuditLog(signInEntry(c, s)); err != nil {
		log.Printf("[audit] could not record %s %s via %s: %v", s.event, s.result, s.method, err)
	}
}

// signInEntry is the audit row for s, whose event must be set.
func signInEntry(c *gin.Context, s signIn) *model.AuditLog {
	entry := &model.AuditLog{Source: "webui", SourceIP: middleware.SourceIP(c)}
	name := model.AuditText(s.username)
	if s.user != nil {
		entry.UserID, entry.Actor = s.user.ID, s.user.Username
		name = s.user.Username
	}
	entry.Metadata = map[string]string{
		model.AuditEvent: s.event, model.AuditMethod: s.method, model.AuditResult: s.result,
	}
	entry.Command = fmt.Sprintf("[%s %s] via %s", s.event, s.result, s.method)
	if s.reason != "" {
		entry.Metadata[model.AuditReason] = s.reason
		entry.Command += ": " + s.reason
	}
	if name != "" {
		entry.Metadata[model.AuditUsername] = name
		entry.Command += fmt.Sprintf(", user %q", name)
	}
	return entry
}

// secondFactorReason names an auth.SecondFactor refusal for the audit log. user
// is the account it concerned, if known.
func secondFactorReason(err error, user *model.User) string {
	var locked *auth.LockedError
	switch {
	case errors.As(err, &locked):
		return "locked"
	case errors.Is(err, auth.ErrInvalidCode):
		return "invalid_code"
	case errors.Is(err, auth.ErrTooManyCodes):
		return "too_many_codes"
	case errors.Is(err, auth.ErrChallengeInvalid):
		if user != nil && user.Status != model.UserStatusActive {
			return "account_disabled"
		}
		return "challenge_invalid"
	case errors.Is(err, auth.ErrWrongPassword):
		return "wrong_password"
	case errors.Is(err, auth.ErrNotEnrolled):
		return "not_enrolled"
	case errors.Is(err, auth.ErrCodeRequired):
		return "code_required"
	default:
		return "error"
	}
}
