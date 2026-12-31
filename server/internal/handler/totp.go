package handler

import (
	"errors"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/auth"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/gorm"
)

// respondChallenge answers a correct password or a completed single sign-on.
func respondChallenge(c *gin.Context, ch *auth.Challenge) {
	resp := model.LoginChallengeResponse{
		Status:         model.LoginTOTPRequired,
		ChallengeToken: ch.Token,
		ExpiresAt:      ch.ExpiresAt,
	}
	if ch.Secret != "" {
		resp.Status = model.LoginTOTPEnrollmentRequired
		resp.Enrollment = &model.TOTPEnrollment{Secret: ch.Secret, OTPAuthURI: ch.URI}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, resp)
}

// issueSession mints a session for a user who has passed the second step, the
// way second says.
func issueSession(c *gin.Context, user *model.User, second string, recoveryCodes []string) {
	// An SSO account has no other way to start a login, and a local one can't
	// use SSO without becoming an SSO account first.
	method := middleware.AuthMethodTOTP
	if user.AuthSource == model.AuthSourceOIDC {
		method = middleware.AuthMethodOIDCTOTP
	}
	token, expiresAt, err := middleware.GenerateToken(user, method)
	if err != nil {
		auditSignIn(c, signIn{method: second, result: model.ResultFailure, reason: "error", user: user})
		internalError(c, "failed to generate token")
		return
	}
	auditSignIn(c, signIn{method: second, result: model.ResultSuccess, user: user})
	touchLastLogin(user)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, model.LoginResponse{
		Token:         token,
		ExpiresAt:     expiresAt,
		User:          toUserItem(user),
		RecoveryCodes: recoveryCodes,
	})
}

// VerifyTOTP handles POST /api/auth/totp/verify: the second step for a user
// with an authenticator. Takes a code from it or a recovery code.
func VerifyTOTP(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.LoginSecondStepRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			badRequest(c, "invalid request body")
			return
		}
		method := auth.CodeMethod(req.Code)
		user, err := deps.TOTP.Verify(req.ChallengeToken, req.Code)
		if err != nil {
			auditSignIn(c, signIn{method: method, result: model.ResultFailure, reason: secondFactorReason(err, user), user: user})
			secondFactorError(c, err)
			return
		}
		issueSession(c, user, method, nil)
	}
}

// EnrollTOTP handles POST /api/auth/totp/enroll: it activates the secret that
// came with the challenge and signs the user in.
func EnrollTOTP(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.LoginSecondStepRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			badRequest(c, "invalid request body")
			return
		}
		user, codes, err := deps.TOTP.Enroll(req.ChallengeToken, req.Code)
		if err != nil {
			auditSignIn(c, signIn{method: model.MethodTOTPEnroll, result: model.ResultFailure, reason: secondFactorReason(err, user), user: user})
			secondFactorError(c, err)
			return
		}
		deps.Sockets.Sweep()
		issueSession(c, user, model.MethodTOTPEnroll, codes)
	}
}

// TOTPStatus handles GET /api/auth/totp.
func TOTPStatus(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		t, err := store.GetUserTOTP(store.DB, middleware.CurrentUserID(c))
		if err != nil {
			internalError(c, "failed to load two-factor status")
			return
		}
		resp := model.TOTPStatusResponse{Enabled: t != nil}
		if t != nil {
			if resp.RecoveryCodesRemaining, err = store.CountRecoveryCodes(t.UserID); err != nil {
				internalError(c, "failed to load two-factor status")
				return
			}
		}
		c.JSON(http.StatusOK, resp)
	}
}

// RebindTOTP handles POST /api/auth/totp/rebind: a signed-in user moving to a
// new authenticator. The answer is an enrollment challenge for EnrollTOTP;
// until that succeeds the old authenticator stays in force.
func RebindTOTP(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.TOTPReauthRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			badRequest(c, "invalid request body")
			return
		}
		ch, err := deps.TOTP.BeginRebind(middleware.CurrentUserID(c), req.Password, req.Code)
		auditReauth(c, model.EventTOTPRebind, req.Code, err)
		if err != nil {
			secondFactorError(c, err)
			return
		}
		respondChallenge(c, ch)
	}
}

// RegenerateRecoveryCodes handles POST /api/auth/totp/recovery-codes. The old
// codes stop working.
func RegenerateRecoveryCodes(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.TOTPReauthRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			badRequest(c, "invalid request body")
			return
		}
		codes, err := deps.TOTP.NewRecoveryCodes(middleware.CurrentUserID(c), req.Password, req.Code)
		auditReauth(c, model.EventRecoveryCodes, req.Code, err)
		if err != nil {
			secondFactorError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, model.RecoveryCodesResponse{RecoveryCodes: codes})
	}
}

// auditReauth records how a signed-in user's request to change their second
// factor went. It takes the same codes as a login.
func auditReauth(c *gin.Context, event, code string, err error) {
	s := signIn{event: event, method: auth.CodeMethod(code), result: model.ResultSuccess,
		user: &model.User{ID: middleware.CurrentUserID(c), Username: middleware.CurrentUsername(c), Status: model.UserStatusActive}}
	if err != nil {
		s.result, s.reason = model.ResultFailure, secondFactorReason(err, s.user)
	}
	auditSignIn(c, s)
}

// ResetUserTOTP handles POST /api/users/:id/reset-totp (admin only), for a user
// who has lost their authenticator and recovery codes.
func ResetUserTOTP(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		// For oneself this would let a stolen session swap the second factor
		// without proving anything. RebindTOTP asks for proof.
		if id == middleware.CurrentUserID(c) {
			c.JSON(http.StatusConflict, model.ErrorResponse{
				Error:   "conflict",
				Message: "you cannot reset your own two-factor authentication here, change it under Settings → Account",
			})
			return
		}
		err := store.ResetTOTP(id, auditBy(c, "webui"))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			notFound(c, "user not found")
			return
		}
		if err != nil {
			log.Printf("[auth] failed to reset two-factor for %s: %v", id, err)
			internalError(c, "failed to reset two-factor authentication")
			return
		}
		deps.Sockets.Sweep()
		c.JSON(http.StatusOK, gin.H{"message": "two-factor authentication reset"})
	}
}

// secondFactorError maps an auth.SecondFactor refusal to a response. None is a
// 401: to the web UI that means the session is gone, and here there is either
// none yet or it is fine.
func secondFactorError(c *gin.Context, err error) {
	var locked *auth.LockedError
	switch {
	case errors.As(err, &locked):
		middleware.TooManyRequests(c, "totp_locked", err.Error(), locked.RetryAfter)
	case errors.Is(err, auth.ErrInvalidCode):
		c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "invalid_code", Message: err.Error()})
	case errors.Is(err, auth.ErrCodeRequired):
		c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "totp_required", Message: err.Error()})
	case errors.Is(err, auth.ErrChallengeInvalid):
		c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "challenge_invalid", Message: auth.ErrChallengeInvalid.Error()})
	case errors.Is(err, auth.ErrWrongPassword):
		c.JSON(http.StatusForbidden, model.ErrorResponse{Error: "wrong_password", Message: err.Error()})
	case errors.Is(err, auth.ErrNotEnrolled):
		c.JSON(http.StatusConflict, model.ErrorResponse{Error: "not_enrolled", Message: err.Error()})
	default:
		log.Printf("[auth] second factor: %v", err)
		internalError(c, "failed to check the code")
	}
}
