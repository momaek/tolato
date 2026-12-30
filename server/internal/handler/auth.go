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
// current password. Separate from the admin reset path, which does not.
func ChangeOwnPassword(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req model.ChangePasswordRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{
				Error:   "bad_request",
				Message: "invalid request body",
			})
			return
		}

		user, err := store.GetUserByID(middleware.CurrentUserID(c))
		if err != nil {
			c.JSON(http.StatusNotFound, model.ErrorResponse{
				Error:   "not_found",
				Message: "user not found",
			})
			return
		}
		if user.AuthSource != model.AuthSourceLocal {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{
				Error:   "bad_request",
				Message: "single sign-on accounts have no local password",
			})
			return
		}
		if !auth.CheckPassword(user.PasswordHash, req.CurrentPassword) {
			// Not a 401, which the web UI takes to mean the session is gone.
			c.JSON(http.StatusForbidden, model.ErrorResponse{
				Error:   "wrong_password",
				Message: "current password is incorrect",
			})
			return
		}
		if err := auth.ValidatePassword(req.NewPassword); err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{
				Error:   "bad_request",
				Message: "password must be at least 8 characters",
			})
			return
		}

		hash, err := auth.HashPassword(req.NewPassword)
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{
				Error:   "internal_error",
				Message: "failed to hash password",
			})
			return
		}
		if err := store.UpdateUser(user.ID, map[string]any{"password_hash": hash}); err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{
				Error:   "internal_error",
				Message: "failed to update password",
			})
			return
		}

		c.JSON(http.StatusOK, gin.H{"message": "password updated"})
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
