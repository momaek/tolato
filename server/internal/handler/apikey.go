package handler

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

type CreateAPIKeyRequest struct {
	Name       string `json:"name" binding:"required"`
	Permission string `json:"permission" binding:"required"` // readonly, writable
	// ExpiresInDays is required; see validAPIKeyDays.
	ExpiresInDays *int `json:"expires_in_days"`
}

type CreateAPIKeyResponse struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Key        string `json:"key"` // shown only once
	KeyPrefix  string `json:"key_prefix"`
	Permission string `json:"permission"`
	ExpiresAt  string `json:"expires_at"`
}

type APIKeyListItem struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	OwnerUsername string  `json:"owner_username,omitempty"` // set for admins, who see every key
	KeyPrefix     string  `json:"key_prefix"`
	Permission    string  `json:"permission"`
	Status        string  `json:"status"`               // active, expired, revoked
	ExpiresAt     *string `json:"expires_at,omitempty"` // absent on keys from before keys had to expire
	LastUsedAt    *string `json:"last_used_at,omitempty"`
	CreatedAt     string  `json:"created_at"`
}

// apiKeyTime is how the API key endpoints write times.
const apiKeyTime = "2006-01-02T15:04:05Z07:00"

// validAPIKeyDays returns the lifetime a request asked for. If it asked for
// none, or one out of range, it answers 400 and returns false: there is no
// default, so that nobody ends up with an expiry they didn't choose.
func validAPIKeyDays(c *gin.Context, days *int) (int, bool) {
	if days == nil || *days < model.MinAPIKeyDays || *days > model.MaxAPIKeyDays {
		c.JSON(http.StatusBadRequest, model.ErrorResponse{
			Error: "invalid_expiry",
			Message: fmt.Sprintf("expires_in_days is required and must be between %d and %d; keys that never expire are not allowed",
				model.MinAPIKeyDays, model.MaxAPIKeyDays),
		})
		return 0, false
	}
	return *days, true
}

// issueAPIKey creates a key that expires the given number of days from now. The
// returned string is the only copy of the key itself. audit is as for
// store.CreateAPIKey.
func issueAPIKey(ownerID, name, permission string, days int, audit *model.AuditLog) (*model.APIKey, string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	keyStr := "tlat_" + hex.EncodeToString(raw)
	expiresAt := time.Now().Add(time.Duration(days) * 24 * time.Hour)
	key := &model.APIKey{
		ID:          uuid.New().String(),
		Name:        name,
		OwnerUserID: ownerID,
		KeyHash:     middleware.HashAPIKey(keyStr),
		KeyPrefix:   keyStr[:12],
		Permission:  permission,
		Status:      "active",
		ExpiresAt:   &expiresAt,
	}
	if err := store.CreateAPIKey(key, audit); err != nil {
		return nil, "", err
	}
	return key, keyStr, nil
}

// CreateAPIKey generates a new API key.
func CreateAPIKey(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req CreateAPIKeyRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "invalid_request", Message: err.Error()})
			return
		}

		if req.Permission != model.APIKeyReadonly && req.Permission != model.APIKeyWritable {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "invalid_permission", Message: "Permission must be readonly or writable"})
			return
		}

		days, ok := validAPIKeyDays(c, req.ExpiresInDays)
		if !ok {
			return
		}

		apiKey, keyStr, err := issueAPIKey(middleware.CurrentUserID(c), req.Name, req.Permission, days, auditBy(c, "webui"))
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{Error: "db_error", Message: "Failed to create API key"})
			return
		}

		c.JSON(http.StatusCreated, CreateAPIKeyResponse{
			ID:         apiKey.ID,
			Name:       apiKey.Name,
			Key:        keyStr,
			KeyPrefix:  apiKey.KeyPrefix,
			Permission: apiKey.Permission,
			ExpiresAt:  apiKey.ExpiresAt.Format(apiKeyTime),
		})
	}
}

// ListAPIKeys returns the caller's API keys — or every key, for an admin.
//
// A key can act as its owner, so listing somebody else's would show a member
// which credentials exist against accounts they can't otherwise see.
func ListAPIKeys(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		isAdmin := middleware.IsAdmin(c)

		var (
			keys []model.APIKey
			err  error
		)
		if isAdmin {
			keys, err = store.ListAllAPIKeys()
		} else {
			keys, err = store.ListAPIKeysByOwner(middleware.CurrentUserID(c))
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{Error: "db_error", Message: "Failed to list API keys"})
			return
		}

		// Admins see whose key each one is; resolve the names in one pass.
		owners := map[string]string{}
		if isAdmin {
			if users, err := store.ListUsers(); err == nil {
				for i := range users {
					owners[users[i].ID] = users[i].Username
				}
			}
		}

		now := time.Now()
		items := make([]APIKeyListItem, 0, len(keys))
		for _, k := range keys {
			item := APIKeyListItem{
				OwnerUsername: owners[k.OwnerUserID],
				ID:            k.ID,
				Name:          k.Name,
				KeyPrefix:     k.KeyPrefix,
				Permission:    k.Permission,
				Status:        k.Status,
				CreatedAt:     k.CreatedAt.Format(apiKeyTime),
			}
			if k.Status == "active" && k.Expired(now) {
				item.Status = "expired"
			}
			if k.ExpiresAt != nil {
				s := k.ExpiresAt.Format(apiKeyTime)
				item.ExpiresAt = &s
			}
			if k.LastUsedAt != nil {
				s := k.LastUsedAt.Format(apiKeyTime)
				item.LastUsedAt = &s
			}
			items = append(items, item)
		}
		c.JSON(http.StatusOK, items)
	}
}

// DeleteAPIKey revokes an API key. Members can only revoke their own.
func DeleteAPIKey(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")

		key, err := store.GetAPIKeyByID(id)
		if err != nil {
			c.JSON(http.StatusNotFound, model.ErrorResponse{Error: "not_found", Message: "API key not found"})
			return
		}
		if !middleware.IsAdmin(c) && key.OwnerUserID != middleware.CurrentUserID(c) {
			c.JSON(http.StatusNotFound, model.ErrorResponse{Error: "not_found", Message: "API key not found"})
			return
		}

		if err := store.UpdateAPIKey(id, map[string]any{"status": "revoked"}); err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{Error: "db_error", Message: "Failed to revoke API key"})
			return
		}
		c.Status(http.StatusNoContent)
	}
}
