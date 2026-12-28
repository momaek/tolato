package store

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
)

// Node secrets and their rotation.
//
// A rotation has two phases, so that no crash, lost frame or timeout can leave
// an agent holding only a secret the server refuses:
//
//  1. StageSecretRotation stores the new secret beside the current one. Both
//     authenticate; the current one is untouched.
//  2. AuthenticateNode sees an agent present the new secret, which proves the
//     agent has it on disk, and only then makes it the current one. The old
//     secret stops working in the same UPDATE.
//
// A rotation that never reaches phase 2 is cancelled or expires, leaving the
// current secret as it was. The agent covers the opposite direction: it keeps
// the old secret until the server has accepted the new one.
//
// Every transition is a single conditional UPDATE keyed by the rotation id, so
// concurrent handshakes, cancellations and server instances are arbitrated by
// the row lock.

// ErrNodeAuth is returned for an unknown node and a wrong secret alike.
var ErrNodeAuth = errors.New("invalid node_id or secret")

// NewAgentSecret returns 256 bits of randomness, safe in a header or URL.
func NewAgentSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// SecretsEqual compares two secrets in constant time. An empty secret never
// matches, not even another empty one: it stands for "none set".
func SecretsEqual(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// PendingSecret returns the staged secret of n, or "" if there is none that is
// still acceptable at now.
func PendingSecret(n *model.Node, now time.Time) string {
	if n.SecretRotationExpiresAt == nil || !n.SecretRotationExpiresAt.After(now) {
		return ""
	}
	return n.PendingAgentSecret
}

// AuthenticateNode checks the credentials of a connecting agent. The node is
// looked up by id alone and the secret compared here, in constant time.
//
// Presenting a staged secret commits its rotation; committed is then the
// rotation's id. Any error other than ErrNodeAuth is a database failure and
// says nothing about the credentials.
func AuthenticateNode(nodeID, secret string) (n *model.Node, committed string, err error) {
	n, err = lookupNodeForAuth(nodeID)
	if err != nil {
		return nil, "", err
	}
	now := time.Now()
	isCurrent := SecretsEqual(n.AgentSecret, secret)
	isPending := SecretsEqual(PendingSecret(n, now), secret)
	if n.SecretRotationExpiresAt != nil && !n.SecretRotationExpiresAt.After(now) {
		// Best effort: an expired secret is refused whether or not it is erased.
		_, _ = CancelSecretRotation(n.ID, n.SecretRotationID)
	}
	switch {
	case isCurrent:
		return n, "", nil
	case !isPending:
		return nil, "", ErrNodeAuth
	}

	rotationID := n.SecretRotationID
	res := DB.Model(&model.Node{}).
		Where("id = ? AND secret_rotation_id = ? AND secret_rotation_expires_at > ?", n.ID, rotationID, now).
		Updates(map[string]any{
			"agent_secret":               gorm.Expr("pending_agent_secret"),
			"pending_agent_secret":       "",
			"secret_rotation_id":         "",
			"secret_rotation_expires_at": nil,
		})
	if res.Error != nil {
		return nil, "", res.Error
	}
	if res.RowsAffected == 1 {
		committed = rotationID
	}
	// Zero rows: the rotation was cancelled, or another handshake with the same
	// secret committed it first. The row tells which.
	if n, err = lookupNodeForAuth(nodeID); err != nil {
		return nil, "", err
	}
	if !SecretsEqual(n.AgentSecret, secret) {
		return nil, "", ErrNodeAuth
	}
	return n, committed, nil
}

func lookupNodeForAuth(nodeID string) (*model.Node, error) {
	n, err := GetNodeByID(nodeID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNodeAuth
	}
	return n, err
}

// IsCurrentSecret reports whether secret is, right now, the node's secret.
func IsCurrentSecret(nodeID, secret string) (bool, error) {
	n, err := lookupNodeForAuth(nodeID)
	if err != nil {
		return false, err
	}
	return SecretsEqual(n.AgentSecret, secret), nil
}

// StageSecretRotation generates and stores a node's next secret without
// touching the current one. ok is false when another rotation is in flight, or
// the node is gone; an expired one is replaced.
func StageSecretRotation(nodeID string, ttl time.Duration) (rotation model.AgentRotatePayload, expiresAt time.Time, ok bool, err error) {
	secret, err := NewAgentSecret()
	if err != nil {
		return rotation, expiresAt, false, err
	}
	now := time.Now()
	expiresAt = now.Add(ttl)
	rotation = model.AgentRotatePayload{RotationID: uuid.New().String(), NodeID: nodeID, Secret: secret}
	res := DB.Model(&model.Node{}).
		Where("id = ? AND (secret_rotation_expires_at IS NULL OR secret_rotation_expires_at <= ?)", nodeID, now).
		Updates(map[string]any{
			"pending_agent_secret":       secret,
			"secret_rotation_id":         rotation.RotationID,
			"secret_rotation_expires_at": expiresAt,
		})
	return rotation, expiresAt, res.Error == nil && res.RowsAffected == 1, res.Error
}

// CancelSecretRotation drops a staged secret. It reports false when that
// rotation is no longer in flight: committed, expired and replaced, or
// cancelled before.
func CancelSecretRotation(nodeID, rotationID string) (bool, error) {
	if rotationID == "" {
		return false, nil
	}
	res := DB.Model(&model.Node{}).
		Where("id = ? AND secret_rotation_id = ?", nodeID, rotationID).
		Updates(map[string]any{
			"pending_agent_secret":       "",
			"secret_rotation_id":         "",
			"secret_rotation_expires_at": nil,
		})
	return res.RowsAffected == 1, res.Error
}
