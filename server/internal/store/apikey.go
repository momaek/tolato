package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
)

// ErrAPIKeyExpiry means a key was about to be stored without a usable expiry.
var ErrAPIKeyExpiry = errors.New("an API key must expire within the allowed range")

// CreateAPIKey creates a new API key record. Every way of issuing a key ends
// here, so this is where a key that never expires is ruled out. audit says who
// asked and from where; the entry commits with the key or not at all.
func CreateAPIKey(key *model.APIKey, audit *model.AuditLog) error {
	now := time.Now()
	if key.ExpiresAt == nil || key.Expired(now) || key.ExpiresAt.After(now.Add(model.MaxAPIKeyDays*24*time.Hour)) {
		return ErrAPIKeyExpiry
	}
	name, expires := model.AuditText(key.Name), model.AuditTime(*key.ExpiresAt)
	audit.Command = fmt.Sprintf("[API key created] %s %q, %s, expires %s", key.KeyPrefix, name, key.Permission, expires)
	audit.Metadata = map[string]string{
		model.AuditEvent: model.EventAPIKeyCreated,
		"key_id":         key.ID,
		"key_prefix":     key.KeyPrefix,
		"key_name":       name,
		"permission":     key.Permission,
		"expires_at":     expires,
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(key).Error; err != nil {
			return err
		}
		return createAuditLog(tx, audit)
	})
}

// GetAPIKeyByHash finds an API key by its hash.
func GetAPIKeyByHash(keyHash string) (*model.APIKey, error) {
	var key model.APIKey
	if err := DB.Where("key_hash = ?", keyHash).First(&key).Error; err != nil {
		return nil, err
	}
	return &key, nil
}

// GetAPIKeyByID finds an API key by primary key.
func GetAPIKeyByID(id string) (*model.APIKey, error) {
	var key model.APIKey
	if err := DB.First(&key, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &key, nil
}

// ListAllAPIKeys returns every API key. Admin-only view.
func ListAllAPIKeys() ([]model.APIKey, error) {
	var keys []model.APIKey
	err := DB.Order("created_at DESC").Find(&keys).Error
	return keys, err
}

// ListAPIKeysByOwner returns the keys belonging to one user.
func ListAPIKeysByOwner(ownerUserID string) ([]model.APIKey, error) {
	var keys []model.APIKey
	err := DB.Where("owner_user_id = ?", ownerUserID).
		Order("created_at DESC").Find(&keys).Error
	return keys, err
}

// UpdateAPIKey updates API key fields.
func UpdateAPIKey(id string, updates map[string]any) error {
	return DB.Model(&model.APIKey{}).Where("id = ?", id).Updates(updates).Error
}
