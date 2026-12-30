package handler

import (
	"context"
	"io"
	"log"
	"sync"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

// socketSweepEvery bounds how long a chat or terminal socket outlives its
// session when the session was ended by another process (reset-totp, or
// another server on the same database).
const socketSweepEvery = 15 * time.Second

// SocketRegistry knows every signed-in browser socket. A socket is only
// authenticated when it opens, so something has to hang up when the session
// behind it ends.
type SocketRegistry struct {
	mu      sync.Mutex
	sockets map[*trackedSocket]struct{}
}

type trackedSocket struct {
	userID string
	epoch  int64
	conn   io.Closer
}

func NewSocketRegistry() *SocketRegistry {
	return &SocketRegistry{sockets: map[*trackedSocket]struct{}{}}
}

// Track registers a socket that u has just authenticated on. The caller runs
// the returned function when the socket is done.
func (r *SocketRegistry) Track(u *model.User, conn io.Closer) (untrack func()) {
	s := &trackedSocket{userID: u.ID, epoch: u.SessionEpoch, conn: conn}
	r.mu.Lock()
	r.sockets[s] = struct{}{}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.sockets, s)
		r.mu.Unlock()
	}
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

// Sweep closes every socket whose session has ended or whose user is disabled
// or gone. Call it after ending someone's sessions.
func (r *SocketRegistry) Sweep() {
	r.mu.Lock()
	open := make([]*trackedSocket, 0, len(r.sockets))
	ids := make([]string, 0, len(r.sockets))
	for s := range r.sockets {
		open = append(open, s)
		ids = append(ids, s.userID)
	}
	r.mu.Unlock()
	if len(open) == 0 {
		return
	}

	epochs, err := store.ActiveSessionEpochs(ids)
	if err != nil {
		log.Printf("[sockets] sweep failed: %v", err)
		return
	}
	for _, s := range open {
		if epoch, active := epochs[s.userID]; !active || epoch != s.epoch {
			_ = s.conn.Close()
		}
	}
}
