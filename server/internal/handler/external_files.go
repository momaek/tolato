package handler

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

// externalFileOps are the agent file ops the v1 API forwards. They are the
// same ones the web terminal's file browser uses; nothing here reaches the
// agent that the browser could not already send it.
var externalFileOps = map[string]bool{
	"list": true, "stat": true, "read": true, "write": true, "mkdir": true, "delete": true,
	"commit": true,
}

// ExternalFileOp forwards one file op to a node's agent. It is what `tolato
// cp` is built on: the CLI splits a transfer into chunked reads or writes and
// sends them here one at a time.
//
// Reading or writing any file as the agent's user is as strong as running a
// command, so the gate is the same as ExternalExecuteCommand's: a writable key
// whose owner holds operator on the node. The command blacklist is not applied
// because there is no command to match it against.
func ExternalFileOp(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		nodeID := c.Param("id")
		apiKeyID := c.GetString("api_key_id")

		if c.GetString("api_key_permission") != model.APIKeyWritable {
			c.JSON(http.StatusForbidden, model.ErrorResponse{
				Error:   "forbidden",
				Message: "Read-only API keys cannot access node files",
			})
			return
		}
		if !requireNodeLevel(c, nodeID, model.LevelOperator) {
			return
		}

		var req model.AgentFileOpPayload
		if err := c.ShouldBindJSON(&req); err != nil {
			badRequest(c, err.Error())
			return
		}
		if !externalFileOps[req.Op] {
			badRequest(c, fmt.Sprintf("unknown op %q", req.Op))
			return
		}
		if req.Path == "" {
			badRequest(c, "path is required")
			return
		}
		if req.Op == "commit" && req.From == "" {
			badRequest(c, "from is required for commit")
			return
		}

		if err := validateFileRange(&req); err != nil {
			badRequest(c, err.Error())
			return
		}

		n, err := store.GetNodeByID(nodeID)
		if err != nil {
			notFound(c, "node not found")
			return
		}
		ac, ok := deps.NodeManager.GetConn(nodeID)
		if !ok {
			c.JSON(http.StatusServiceUnavailable, model.ErrorResponse{Error: "node_offline", Message: "Node is offline"})
			return
		}

		// A transfer is many requests, one per chunk, and should be one row, not
		// hundreds. So a chunk goes unrecorded only if it picks up exactly where
		// one that was recorded, or itself picked up from one, has left off. Any
		// other is recorded, whatever its offset. stat, which `tolato cp` sends
		// around every transfer, only reads metadata.
		transfer := fileTransfer{apiKeyID: apiKeyID, sourceIP: middleware.SourceIP(c), nodeID: nodeID, op: req.Op, path: req.Path}
		continues := deps.transfers.resume(transfer, req.Offset, time.Now())

		// audit reports whether the op may be answered: not if it had to be
		// recorded and couldn't be. A commit names the digest: the agent's own
		// once the file is in place, otherwise the one the caller expected.
		audit := func(errMsg, digest string) bool {
			if req.Op == "stat" || continues && errMsg == "" {
				return true
			}
			command := fmt.Sprintf("file:%s %s", req.Op, req.Path)
			if req.Offset != 0 {
				command += fmt.Sprintf(" offset=%d", req.Offset)
			}
			if req.Op == "commit" {
				command += " from=" + req.From
				if digest == "" {
					digest = req.SHA256
				}
				if digest != "" {
					command += " sha256=" + digest
				}
			}
			entry := &model.AuditLog{
				NodeID:   nodeID,
				NodeName: n.Name,
				UserID:   middleware.CurrentUserID(c),
				Actor:    middleware.CurrentUsername(c),
				Command:  command,
				Source:   externalSource(c),
				SourceIP: middleware.SourceIP(c),
				APIKeyID: &apiKeyID,
			}
			if errMsg != "" {
				entry.Stderr = &errMsg
			}
			if err := store.CreateAuditLog(entry); err != nil {
				internalError(c, "failed to write the audit log")
				return false
			}
			return true
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
		defer cancel()
		reply, err := ac.Request(ctx, model.AgentTypeFileOp, req, 30*time.Second)
		if err != nil {
			if audit(err.Error(), "") {
				c.JSON(http.StatusBadGateway, model.ErrorResponse{Error: "agent_error", Message: err.Error()})
			}
			return
		}

		var res model.AgentFileResultPayload
		if err := reply.Decode(&res); err != nil {
			if audit(err.Error(), "") {
				c.JSON(http.StatusBadGateway, model.ErrorResponse{Error: "agent_error", Message: "malformed agent reply"})
			}
			return
		}
		placed, errMsg := "", res.Error
		if res.OK {
			placed = res.SHA256
		} else if errMsg == "" {
			errMsg = "the agent reported a failure"
		}
		if !audit(errMsg, placed) {
			return
		}
		if res.OK {
			deps.transfers.advance(transfer, req.Offset, chunkSize(&req, &res), time.Now())
		}

		// A failed op (missing file, permission denied) is still a successful
		// round trip; the caller reads OK/Error the same way the browser does.
		c.JSON(http.StatusOK, res)
	}
}

// validateFileRange refuses offsets and lengths that make no sense. Agents take
// a negative offset for the start of the file, but don't truncate it as they do
// for a write at 0.
func validateFileRange(req *model.AgentFileOpPayload) error {
	switch {
	case req.Offset < 0:
		return errors.New("offset must not be negative")
	case req.Length < 0:
		return errors.New("length must not be negative")
	case req.Offset > math.MaxInt64-req.Length:
		return errors.New("offset and length are out of range")
	}
	return nil
}

// chunkSize returns how many bytes of the file a successful read or write went
// through, 0 for other ops.
func chunkSize(req *model.AgentFileOpPayload, res *model.AgentFileResultPayload) int64 {
	switch req.Op {
	case "read":
		return decodedLen(res.Data)
	case "write":
		return decodedLen(req.Data)
	}
	return 0
}

// decodedLen returns how many bytes b64 stands for, 0 if it is malformed. It
// decodes to find out: base64 may contain line breaks, so its length only gives
// an upper bound, which a caller could inflate.
func decodedLen(b64 string) int64 {
	n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(b64)))
	if err != nil {
		return 0
	}
	return n
}

const (
	// A chunk that comes later than this after the one before starts a new
	// transfer, as far as the audit log is concerned.
	transferIdle = 5 * time.Minute
	// maxTransfers bounds the memory for transfers under way. Beyond it chunks
	// are simply all recorded.
	maxTransfers = 4096
)

// fileTransfer identifies a file being read or written in chunks.
type fileTransfer struct {
	apiKeyID, sourceIP, nodeID, op, path string
}

// transferLog remembers where recorded transfers have got to, per process.
type transferLog struct {
	mu   sync.Mutex
	next map[fileTransfer]transferPosition
}

type transferPosition struct {
	offset  int64
	expires time.Time
}

// resume reports whether a chunk at offset is the next one of a recorded
// transfer. It takes the position away with it: of two such chunks sent at once
// only one is, and if the chunk fails the transfer is over.
func (l *transferLog) resume(t fileTransfer, offset int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	p, ok := l.next[t]
	delete(l.next, t)
	return ok && offset > 0 && p.offset == offset && now.Before(p.expires)
}

// advance notes that the chunk of size bytes at offset has been dealt with, and
// is either recorded or part of a recorded transfer.
func (l *transferLog) advance(t fileTransfer, offset, size int64, now time.Time) {
	if size <= 0 || offset > math.MaxInt64-size {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.next) >= maxTransfers {
		for k, p := range l.next {
			if !now.Before(p.expires) {
				delete(l.next, k)
			}
		}
		if len(l.next) >= maxTransfers {
			return
		}
	}
	if l.next == nil {
		l.next = map[fileTransfer]transferPosition{}
	}
	l.next[t] = transferPosition{offset: offset + size, expires: now.Add(transferIdle)}
}
