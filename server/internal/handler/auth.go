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

// LoginHandler handles POST /api/auth/login. A correct password never yields a
// session, only a challenge for the second step; see totp.go.
func LoginHandler(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.LoginRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{
				Error:   "bad_request",
				Message: "invalid request body",
			})
			return
		}

		// A wrong username and a wrong password are reported identically so the
		// response can't be used to enumerate accounts.
		user, err := store.GetUserByUsername(req.Username)
		if err != nil || !auth.CheckPassword(user.PasswordHash, req.Password) {
			failed := signIn{method: model.MethodPassword, result: model.ResultFailure}
			switch {
			case err == nil:
				failed.reason, failed.user = "wrong_password", user
			case errors.Is(err, gorm.ErrRecordNotFound):
				failed.reason, failed.username = "unknown_user", req.Username
			default:
				failed.reason, failed.username = "error", req.Username
			}
			auditSignIn(c, failed)
			c.JSON(http.StatusUnauthorized, model.ErrorResponse{
				Error:   "unauthorized",
				Message: "invalid username or password",
			})
			return
		}
		if user.Status != model.UserStatusActive {
			auditSignIn(c, signIn{method: model.MethodPassword, result: model.ResultFailure, reason: "account_disabled", user: user})
			c.JSON(http.StatusForbidden, model.ErrorResponse{
				Error:   "forbidden",
				Message: "account is disabled",
			})
			return
		}

		ch, err := deps.TOTP.Begin(user)
		if err != nil {
			log.Printf("[auth] failed to start second step for %s: %v", user.ID, err)
			auditSignIn(c, signIn{method: model.MethodPassword, result: model.ResultFailure, reason: "error", user: user})
			internalError(c, "failed to start sign-in")
			return
		}
		auditSignIn(c, signIn{method: model.MethodPassword, result: model.ResultFirstFactor, user: user})
		respondChallenge(c, ch)
	}
}

// CurrentUser handles GET /api/auth/me — lets a reloaded frontend recover the
// identity behind its stored token without decoding the JWT itself.
func CurrentUser(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		user, err := store.GetUserByID(middleware.CurrentUserID(c))
		if err != nil {
			c.JSON(http.StatusNotFound, model.ErrorResponse{
				Error:   "not_found",
				Message: "user not found",
			})
			return
		}
		c.JSON(http.StatusOK, toUserItem(user))
	}
}

// ChangeOwnPassword handles PUT /api/auth/password — self-service, requires the
// current password and a second factor. Separate from the admin reset path,
// which requires neither.
//
// It ends all of the user's sessions, on every device. The one asking gets a new
// one in the answer.
func ChangeOwnPassword(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.ChangePasswordRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			badRequest(c, "invalid request body")
			return
		}

		user, err := store.GetUserByID(middleware.CurrentUserID(c))
		if err != nil {
			notFound(c, "user not found")
			return
		}
		if user.AuthSource != model.AuthSourceLocal {
			badRequest(c, "single sign-on accounts have no local password")
			return
		}
		// Before anything uses up the code.
		if err := auth.ValidatePassword(req.NewPassword); err != nil {
			badRequest(c, "password must be at least 8 characters")
			return
		}

		attempt := signIn{event: model.EventPasswordChanged, method: model.MethodPassword, result: model.ResultSuccess, user: user}
		if req.TOTPCode != "" {
			attempt.method = auth.CodeMethod(req.TOTPCode)
		}
		// The entry for success commits with the change.
		user, err = deps.TOTP.ChangePassword(user.ID, req.CurrentPassword, req.TOTPCode, req.NewPassword, signInEntry(c, attempt))
		if err != nil {
			attempt.result, attempt.reason = model.ResultFailure, secondFactorReason(err, attempt.user)
			auditSignIn(c, attempt)
			secondFactorError(c, err)
			return
		}
		deps.Sockets.Sweep()

		// Only a session that passed a second factor gets here, so this one is
		// worth as much.
		token, expiresAt, err := middleware.GenerateToken(user, middleware.AuthMethodTOTP)
		if err != nil {
			log.Printf("[auth] no new session for %s after a password change: %v", user.ID, err)
			internalError(c, "password updated, please sign in again")
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, model.LoginResponse{Token: token, ExpiresAt: expiresAt, User: toUserItem(user)})
	}
}

func toUserItem(u *model.User) model.UserItem {
	return model.UserItem{
		ID:          u.ID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Email:       u.Email,
		Role:        u.Role,
		Status:      u.Status,
		AuthSource:  u.AuthSource,
		LastLoginAt: u.LastLoginAt,
		CreatedAt:   u.CreatedAt,
	}
}
