package middleware

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

// APIKeyAuth is a Gin middleware that validates API keys.
func APIKeyAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, model.ErrorResponse{
				Error:   "unauthorized",
				Message: "missing authorization header",
			})
			return
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, model.ErrorResponse{
				Error:   "unauthorized",
				Message: "invalid authorization header format",
			})
			return
		}

		apiKey := parts[1]
		keyHash := HashAPIKey(apiKey)

		key, err := store.GetAPIKeyByHash(keyHash)
		if err != nil || key.Status != "active" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, model.ErrorResponse{
				Error:   "unauthorized",
				Message: "invalid or revoked API key",
			})
			return
		}

		now := time.Now()
		if key.Expired(now) {
			// Told apart from a revoked key, because the fix is different. Only
			// someone holding the key gets to see this.
			c.AbortWithStatusJSON(http.StatusUnauthorized, model.ErrorResponse{
				Error: "api_key_expired",
				Message: "this API key expired on " + key.ExpiresAt.UTC().Format("2006-01-02 15:04") +
					" UTC; run `tolato auth login` or create a new one under Settings → API Keys",
			})
			return
		}

		// A key acts as its owner, so it can never outlive or outrank that
		// account: disabling a user immediately kills every key they issued.
		owner, err := store.GetUserByID(key.OwnerUserID)
		if err != nil || owner.Status != model.UserStatusActive {
			c.AbortWithStatusJSON(http.StatusUnauthorized, model.ErrorResponse{
				Error:   "unauthorized",
				Message: "invalid or revoked API key",
			})
			return
		}

		// Update last_used_at
		store.UpdateAPIKey(key.ID, map[string]any{"last_used_at": &now})

		c.Set("api_key_id", key.ID)
		c.Set("api_key_permission", key.Permission)
		c.Set(CtxUserID, owner.ID)
		c.Set(CtxUsername, owner.Username)
		c.Set(CtxUserRole, owner.Role)
		c.Next()
	}
}

// HashAPIKey returns the SHA-256 hash of an API key.
func HashAPIKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}
