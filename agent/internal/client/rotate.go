package client

import (
	"encoding/json"
	"errors"
	"log"

	"github.com/momaek/tolato/agent/internal/redact"
)

// RotateSecretPayload is received from the server: this node's next secret.
type RotateSecretPayload struct {
	RotationID string `json:"rotation_id"`
	NodeID     string `json:"node_id"`
	Secret     string `json:"secret"`
}

// RotateSecretResultPayload is sent back. It never carries a secret.
type RotateSecretResultPayload struct {
	RotationID string `json:"rotation_id"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
}

// errSecretRotated ends a connection whose secret has been replaced on disk.
var errSecretRotated = errors.New("node secret rotated")

// handleRotateSecret saves the node's next secret and reports whether the
// connection should be redialled with it.
//
// The server retires the old secret only when it sees the new one in a
// handshake, and may abandon the rotation until then. So the old secret stays
// in the identity file, next to the new one, until a register_ack settles which
// of the two is valid (handleRegisterAck).
func (c *Client) handleRotateSecret(msg WSMessage) bool {
	var p RotateSecretPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		// The parse error may quote the payload.
		c.answerRotation(msg.ID, "", "malformed payload")
		return false
	}
	switch {
	case !plainToken(p.RotationID, 1, 128):
		c.answerRotation(msg.ID, "", "invalid rotation id")
		return false
	case c.ident == nil || c.connSecret == "":
		c.answerRotation(msg.ID, p.RotationID, "agent has not registered")
		return false
	case p.NodeID != c.ident.NodeID:
		c.answerRotation(msg.ID, p.RotationID, "rotation is for another node")
		return false
	case !plainToken(p.Secret, 32, 256) || p.Secret == c.connSecret:
		c.answerRotation(msg.ID, p.RotationID, "invalid new secret")
		return false
	}

	next := *c.ident
	next.Secret, next.PreviousSecret = p.Secret, c.connSecret
	if err := c.identityStore.Save(&next); err != nil {
		reason := "could not save the identity: " + redact.Error(err, p.Secret)
		log.Printf("[ws] secret rotation %s failed: %s", p.RotationID, reason)
		c.answerRotation(msg.ID, p.RotationID, reason)
		return false
	}
	c.ident = &next
	c.usePrevious = false
	log.Printf("[ws] secret rotation %s: new secret saved", p.RotationID)
	c.answerRotation(msg.ID, p.RotationID, "")
	return true
}

// answerRotation is best effort: the server learns the real outcome from the
// next handshake.
func (c *Client) answerRotation(msgID, rotationID, errText string) {
	_ = c.sendMessage("rotate_secret_result", msgID, RotateSecretResultPayload{
		RotationID: rotationID, OK: errText == "", Error: errText,
	})
}

// plainToken reports whether s is min to max characters that are safe in a
// header value and a log line.
func plainToken(s string, min, max int) bool {
	if len(s) < min || len(s) > max {
		return false
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_'
		if !ok {
			return false
		}
	}
	return true
}
