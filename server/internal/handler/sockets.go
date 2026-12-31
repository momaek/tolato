package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/momaek/tolato/server/internal/authz"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/gorm"
)

// socketSweepEvery bounds how long a chat or terminal socket outlives its
// session, or a terminal the grant it was opened under, when that was ended by
// another process (reset-totp, or another server on the same database).
const socketSweepEvery = 15 * time.Second

// SocketRegistry knows every signed-in browser socket. A socket is only
// authenticated when it opens, so something has to hang up when the session
// behind it ends.
type SocketRegistry struct {
	mu      sync.Mutex
	sockets map[*trackedSocket]struct{}
}

// trackedSocket is a socket and what it needs to stay open.
type trackedSocket struct {
	registry *SocketRegistry
	conn     io.Closer
	expiry   *time.Timer

	socketClaim // nodeID and level are guarded by registry.mu
}

// socketClaim is what entitles a socket to be open: a session, and for a
// terminal also a level on one node.
type socketClaim struct {
	userID    string
	epoch     int64
	expiresAt time.Time // of the session token

	nodeID string // empty for a socket that isn't about one node
	level  string
}

func NewSocketRegistry() *SocketRegistry {
	return &SocketRegistry{sockets: map[*trackedSocket]struct{}{}}
}

// Track registers a socket that u has just authenticated on with a token that
// expires at expiresAt, at which point it is closed. The caller runs untrack
// when the socket is done.
func (r *SocketRegistry) Track(u *model.User, expiresAt time.Time, conn io.Closer) *trackedSocket {
	s := &trackedSocket{
		registry:    r,
		conn:        conn,
		socketClaim: socketClaim{userID: u.ID, epoch: u.SessionEpoch, expiresAt: expiresAt},
	}
	s.expiry = time.AfterFunc(time.Until(expiresAt), func() { _ = conn.Close() })
	r.mu.Lock()
	r.sockets[s] = struct{}{}
	r.mu.Unlock()
	return s
}

func (s *trackedSocket) untrack() {
	s.expiry.Stop()
	s.registry.mu.Lock()
	delete(s.registry.sockets, s)
	s.registry.mu.Unlock()
}

// requireNode makes the socket depend on its user holding level on a node.
// Whoever opens something on the node calls this first and checks the
// permission second, so that no revocation can fall in between unnoticed.
func (s *trackedSocket) requireNode(nodeID, level string) {
	s.registry.mu.Lock()
	s.nodeID, s.level = nodeID, level
	s.registry.mu.Unlock()
}

// user returns the user behind the socket as they are now, or errAuth if the
// session has ended. Any other error says nothing about the session.
func (s *trackedSocket) user() (*model.User, error) {
	u, err := store.GetUserByID(s.userID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errAuth
	}
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}
	if !s.standsFor(u) {
		return nil, errAuth
	}
	return u, nil
}

// standsFor reports whether the claim's session is still a valid one of u.
func (c *socketClaim) standsFor(u *model.User) bool {
	return u.Status == model.UserStatusActive && u.SessionEpoch == c.epoch && time.Now().Before(c.expiresAt)
}

// Run sweeps until ctx is done.
func (r *SocketRegistry) Run(ctx context.Context) {
	t := time.NewTicker(socketSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Sweep()
		}
	}
}

// Sweep closes every socket whose session has ended, whose user is disabled or
// gone, or whose user has lost the node it is about. Call it after ending
// someone's sessions and after anything that can take a permission away: a
// change to grants, to either kind of group, or to a role.
func (r *SocketRegistry) Sweep() {
	type openSocket struct {
		conn  io.Closer
		claim socketClaim
	}
	r.mu.Lock()
	open := make([]openSocket, 0, len(r.sockets))
	ids := make([]string, 0, len(r.sockets))
	for s := range r.sockets {
		open = append(open, openSocket{s.conn, s.socketClaim})
		ids = append(ids, s.userID)
	}
	r.mu.Unlock()
	if len(open) == 0 {
		return
	}

	users, err := store.ActiveUsers(ids)
	if err != nil {
		log.Printf("[sockets] sweep failed: %v", err)
		return
	}
	for _, s := range open {
		u := users[s.claim.userID]
		if u == nil || !s.claim.standsFor(u) {
			_ = s.conn.Close()
			continue
		}
		if s.claim.nodeID == "" {
			continue
		}
		allowed, err := authz.Can(authz.SubjectOf(u), s.claim.nodeID, s.claim.level)
		if err != nil {
			// The database's trouble, not the user's: the next sweep decides.
			log.Printf("[sockets] sweep could not check user %s on node %s: %v", s.claim.userID, s.claim.nodeID, err)
			continue
		}
		if !allowed {
			log.Printf("[sockets] user %s lost node %s, closing", s.claim.userID, s.claim.nodeID)
			_ = s.conn.Close()
		}
	}
}
