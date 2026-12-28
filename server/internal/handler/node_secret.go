package handler

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	agentnode "github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/redact"
	"github.com/momaek/tolato/server/internal/store"
)

// Rotation timing. Vars rather than consts only so tests can shrink them.
var (
	// How long a staged secret stays acceptable. Long enough for an agent that
	// lost its link right after saving it; the agent can fall back to the old
	// secret after that, so expiry never strands it.
	secretRotationTTL = 10 * time.Minute
	// How long the agent may take to save the secret and say so.
	rotateAckWait = 15 * time.Second
	// How long the request waits for the agent to come back with it. Together
	// with rotateAckWait this stays under the usual 60s proxy timeout.
	rotateConfirmWait = 30 * time.Second
	rotatePollEvery   = 250 * time.Millisecond
)

// RotateNodeSecret handles POST /api/nodes/:id/rotate-secret (admin only).
//
// It stages a new secret, hands it to the connected agent and waits for the
// agent to authenticate with it, which is what retires the old one (see
// store/node_secret.go). No response, log line or audit row carries a secret.
func RotateNodeSecret(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		n, err := store.GetNodeByID(c.Param("id"))
		if err != nil {
			notFound(c, "node not found")
			return
		}
		ac, ok := deps.NodeManager.GetConn(n.ID)
		if !ok {
			rotateError(c, http.StatusConflict, "node_offline", "the node must be online to rotate its secret")
			return
		}
		if ac.SecretRotationVersion() < 1 {
			rotateError(c, http.StatusConflict, "agent_unsupported", "this agent is too old to rotate its secret; update the agent first")
			return
		}

		rotation, expiresAt, staged, err := store.StageSecretRotation(n.ID, secretRotationTTL)
		if err != nil {
			log.Printf("[rotate] node=%s could not stage: %v", n.ID, err)
			internalError(c, "failed to start the rotation")
			return
		}
		if !staged {
			rotateError(c, http.StatusConflict, "rotation_in_progress", "a rotation is already in progress for this node; it expires within "+secretRotationTTL.String())
			return
		}

		audit := func(outcome string) error {
			entry := rotationAudit(n, rotation.RotationID, outcome)
			entry.UserID, entry.Actor, entry.Source = middleware.CurrentUserID(c), middleware.CurrentUsername(c), "webui"
			return store.CreateAuditLog(entry)
		}
		// Persist the attempt first; an unaudited rotation must not happen.
		if err := audit("requested"); err != nil {
			log.Printf("[rotate] node=%s could not write the audit log: %v", n.ID, err)
			_, _ = store.CancelSecretRotation(n.ID, rotation.RotationID)
			internalError(c, "failed to audit the rotation")
			return
		}

		// The secret is on its way to the agent: from here on, see it through
		// even if the browser goes away.
		ctx := context.WithoutCancel(c.Request.Context())
		outcome, reason := runRotation(ctx, ac, rotation)
		log.Printf("[rotate] node=%s rotation=%s outcome=%s", n.ID, rotation.RotationID, outcome)

		switch outcome {
		case rotationCommitted:
			// The handshake that committed it wrote the audit row.
			c.JSON(http.StatusOK, model.RotateNodeSecretResponse{Status: "rotated", RotationID: rotation.RotationID})
		case rotationPending:
			if err := audit("unconfirmed"); err != nil {
				log.Printf("[rotate] node=%s could not write the audit log: %v", n.ID, err)
			}
			c.JSON(http.StatusAccepted, model.RotateNodeSecretResponse{Status: "pending", RotationID: rotation.RotationID, ExpiresAt: &expiresAt})
		default:
			if err := audit("failed"); err != nil {
				log.Printf("[rotate] node=%s could not write the audit log: %v", n.ID, err)
			}
			rotateError(c, http.StatusBadGateway, "rotation_failed", reason+"; the current secret stays valid")
		}
	}
}

func rotateError(c *gin.Context, status int, code, msg string) {
	c.JSON(status, model.ErrorResponse{Error: code, Message: msg})
}

func rotationAudit(n *model.Node, rotationID, outcome string) *model.AuditLog {
	return &model.AuditLog{
		NodeID: n.ID, NodeName: n.Name,
		Command:  "rotate-secret: " + outcome,
		Metadata: map[string]string{"rotation_id": rotationID},
	}
}

type rotationOutcome string

const (
	rotationCommitted rotationOutcome = "committed" // the new secret is current, the old one dead
	rotationPending   rotationOutcome = "pending"   // both work; the agent may still show up with the new one
	rotationFailed    rotationOutcome = "failed"    // withdrawn; the old secret is still current
)

// runRotation delivers a staged rotation and reports how it ended.
//
// Withdrawing it is always safe, even if the agent did save the new secret: the
// agent retries with the old one when the new one is refused.
func runRotation(ctx context.Context, ac *agentnode.AgentConn, rotation model.AgentRotatePayload) (rotationOutcome, string) {
	reason := ""
	reply, err := ac.Request(ctx, model.AgentTypeRotate, rotation, rotateAckWait)
	switch {
	case errors.Is(err, agentnode.ErrRequestTimeout):
		reason = "the agent did not answer"
	case err != nil:
		// The connection dropped, before or after the agent saved the secret.
		// Its next handshake will tell, so leave both secrets in force.
	default:
		var res model.AgentRotateResultPayload
		switch {
		case reply.Type != model.AgentTypeRotateResult || reply.Decode(&res) != nil || res.RotationID != rotation.RotationID:
			reason = "the agent sent a malformed answer"
		case !res.OK:
			reason = "the agent refused: " + agentText(res.Error, rotation.Secret)
		}
	}

	if reason != "" {
		cancelled, err := store.CancelSecretRotation(rotation.NodeID, rotation.RotationID)
		if err == nil && cancelled {
			return rotationFailed, reason
		}
		// Not ours to cancel any more (a late handshake committed it), or the
		// database is unreachable. Report what the row says.
	}
	return awaitRotation(ctx, rotation, reason)
}

// awaitRotation waits for the agent's handshake with the new secret, which may
// land on any server instance and therefore only shows in the database.
func awaitRotation(ctx context.Context, rotation model.AgentRotatePayload, reason string) (rotationOutcome, string) {
	deadline := time.Now().Add(rotateConfirmWait)
	for {
		n, err := store.GetNodeByID(rotation.NodeID)
		if err == nil {
			if store.SecretsEqual(n.AgentSecret, rotation.Secret) {
				return rotationCommitted, ""
			}
			if n.SecretRotationID != rotation.RotationID {
				if reason == "" {
					reason = "the rotation was withdrawn"
				}
				return rotationFailed, reason
			}
		}
		if !time.Now().Before(deadline) {
			return rotationPending, ""
		}
		select {
		case <-ctx.Done():
			return rotationPending, ""
		case <-time.After(rotatePollEvery):
		}
	}
}

// agentText makes an agent-supplied message fit to show: bounded, printable and
// free of the secret it was just sent.
func agentText(s, secret string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(redact.Text(s, secret), ""))
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	if s == "" {
		s = "no reason given"
	}
	return s
}
