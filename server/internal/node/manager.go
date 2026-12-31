package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/server/internal/model"
)

// ============================================================================
// AgentConn — owns the underlying WebSocket connection for a single agent and
// multiplexes messages between many concurrent senders / receivers.
//
// Only ONE goroutine (started by run()) ever calls conn.ReadMessage(). All
// writes go through WriteJSON() which holds writeMu. Callers interact via:
//
//   - Request(msgType, payload, timeout)  → one-shot request/response
//   - OpenStream(openType, payload)       → long-lived stream (e.g. PTY)
//   - SetSystemHandlers(onHB, onReRegister)
//     registers callbacks for unsolicited agent messages
// ============================================================================

// Liveness tuning for agent sockets. Vars rather than consts so tests can
// shrink them.
//
// Agents heartbeat every 30s, and every inbound frame extends the read
// deadline, so a healthy agent never comes near agentPongWait. The Ping is
// for the other case: an agent whose write side has wedged (gorilla makes the
// first fatal write error permanent) can still *read*, and its default ping
// handler will try to Pong — and fail — which errors out its read loop and
// triggers its reconnect. Even if it doesn't, our deadline trips here and we
// close the socket ourselves instead of letting a reverse proxy hold a dead
// connection open forever. See momaek/tolato#15.
var (
	agentPingPeriod = 30 * time.Second
	agentPongWait   = 90 * time.Second // ≥ 2× agentPingPeriod, see timing_test.go
	agentWriteWait  = 10 * time.Second
)

// agentReadLimit is the largest frame accepted from an agent. Frames are read
// into memory whole and then decoded, so without a limit one oversized command
// result takes the server down with it.
//
// It has to stay above everything an agent legitimately sends. The largest are
// a command result (2 MiB each of stdout and stderr, up to six times that as
// JSON), a metrics snapshot (see acceptNodeMetrics) and a directory listing
// (24 MiB). A larger frame costs the agent its connection: requests in flight
// fail at once and the agent reconnects. A var only so tests can shrink it.
var agentReadLimit int64 = 32 << 20

// ErrRequestTimeout means the agent stayed connected but did not answer.
var ErrRequestTimeout = errors.New("request timed out")

// AgentFrame is a message decoded off the agent's socket. Payload is kept as
// raw JSON so each handler can unmarshal it into its own typed struct via
// Decode() — no generic `map[string]any` round-trip, no double-marshal.
type AgentFrame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Decode unmarshals the frame's payload into `out`. Safe to call with empty
// payloads (no-op).
func (f *AgentFrame) Decode(out any) error {
	if len(f.Payload) == 0 {
		return nil
	}
	return json.Unmarshal(f.Payload, out)
}

// SystemHandlers collects callbacks for unsolicited agent messages. The raw
// payload bytes are handed through so each handler unmarshals into its own
// typed struct.
type SystemHandlers struct {
	OnHeartbeat  func(payload json.RawMessage)
	OnReRegister func(payload json.RawMessage)
}

// AgentConn represents a connected agent with a message router.
type AgentConn struct {
	exporter exporterCache
	NodeID   string
	Conn     *websocket.Conn
	Metrics  *model.NodeMetrics // cached metrics from last heartbeat

	writeMu sync.Mutex

	// mu also orders sends on the stream channels against closing them: a
	// channel is only sent to or closed under mu while it is in streams, and it
	// leaves streams in the same critical section that closes it.
	mu              sync.Mutex
	pending         map[string]chan *AgentFrame // one-shot request id → reply
	streams         map[string]chan *AgentFrame // long-lived stream id → frames
	closed          bool                        // run() is over; no new streams
	handlers        SystemHandlers
	servicesVersion int

	secretRotationVersion int

	done      chan struct{}
	closeOnce sync.Once
}

// WriteJSON sends a JSON message to the agent, thread-safe.
func (ac *AgentConn) WriteJSON(v any) error {
	ac.writeMu.Lock()
	defer ac.writeMu.Unlock()
	return ac.Conn.WriteJSON(v)
}

// Done returns a channel that is closed when the connection terminates.
func (ac *AgentConn) Done() <-chan struct{} {
	return ac.done
}

// SetSystemHandlers registers callbacks for heartbeat / re-register messages.
// Safe to call once after RegisterConn, before run() starts consuming.
func (ac *AgentConn) SetSystemHandlers(h SystemHandlers) {
	ac.mu.Lock()
	ac.handlers = h
	ac.mu.Unlock()
}

// Request performs a one-shot request/response over the agent WS.
// A new request ID is generated; the returned message is the first agent-sent
// message with a matching ID.
func (ac *AgentConn) Request(ctx context.Context, msgType string, payload any, timeout time.Duration) (*AgentFrame, error) {
	id := uuid.New().String()

	ch := make(chan *AgentFrame, 1)
	ac.mu.Lock()
	ac.pending[id] = ch
	ac.mu.Unlock()

	defer func() {
		ac.mu.Lock()
		delete(ac.pending, id)
		ac.mu.Unlock()
	}()

	msg := map[string]any{
		"type":    msgType,
		"id":      id,
		"payload": payload,
	}
	if err := ac.WriteJSON(msg); err != nil {
		return nil, fmt.Errorf("send %s: %w", msgType, err)
	}

	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	select {
	case reply := <-ch:
		return reply, nil
	case <-time.After(timeout):
		return nil, ErrRequestTimeout
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-ac.done:
		return nil, errors.New("agent disconnected")
	}
}

// Stream represents a long-lived subscription to agent messages keyed by ID.
type Stream struct {
	ID   string
	Ch   <-chan *AgentFrame
	conn *AgentConn
}

// Send forwards a message to the agent with this stream's ID.
func (s *Stream) Send(msgType string, payload any) error {
	return s.conn.WriteJSON(map[string]any{
		"type":    msgType,
		"id":      s.ID,
		"payload": payload,
	})
}

// Close unregisters the stream; the underlying channel is closed. Safe to call
// more than once, and while the connection is going down.
func (s *Stream) Close() { s.conn.closeStream(s.ID) }

func (ac *AgentConn) closeStream(id string) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ch, ok := ac.streams[id]; ok {
		delete(ac.streams, id)
		close(ch)
	}
}

// OpenStream allocates a new stream and sends the `openType` message with its
// ID to the agent. Agent replies carrying the same ID are delivered on the
// returned channel. The caller is responsible for calling Close() on the stream.
func (ac *AgentConn) OpenStream(openType string, payload any) (*Stream, error) {
	id := uuid.New().String()
	ch := make(chan *AgentFrame, 64)

	ac.mu.Lock()
	if ac.closed {
		ac.mu.Unlock()
		return nil, errors.New("agent disconnected")
	}
	ac.streams[id] = ch
	ac.mu.Unlock()

	msg := map[string]any{
		"type":    openType,
		"id":      id,
		"payload": payload,
	}
	if err := ac.WriteJSON(msg); err != nil {
		ac.closeStream(id)
		return nil, fmt.Errorf("send %s: %w", openType, err)
	}

	return &Stream{ID: id, Ch: ch, conn: ac}, nil
}

// run is the single owner of conn.ReadMessage(). It demultiplexes incoming
// messages onto pending requests, streams, or system handlers.
//
// What it handles comes from a remote host, and nothing above it would recover:
// a panic here has to cost that one agent its connection, not everyone the
// server. The agent reconnects.
func (ac *AgentConn) run() {
	defer ac.shutdown()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[agent_router] node=%s panic in read loop, closing: %v\n%s", ac.NodeID, r, debug.Stack())
			_ = ac.Conn.Close()
		}
	}()

	_ = ac.Conn.SetReadDeadline(time.Now().Add(agentPongWait))
	ac.Conn.SetPongHandler(func(string) error {
		return ac.Conn.SetReadDeadline(time.Now().Add(agentPongWait))
	})
	go ac.pingLoop()

	for {
		_, raw, err := ac.Conn.ReadMessage()
		if err != nil {
			var ne net.Error
			switch {
			case errors.Is(err, websocket.ErrReadLimit):
				log.Printf("[agent_router] node=%s sent a frame over %d bytes, closing", ac.NodeID, agentReadLimit)
			case errors.As(err, &ne) && ne.Timeout():
				log.Printf("[agent_router] node=%s silent for %s (no frame, no pong), closing", ac.NodeID, agentPongWait)
			case websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure):
				log.Printf("[agent_router] node=%s read error: %v", ac.NodeID, err)
			}
			return
		}
		_ = ac.Conn.SetReadDeadline(time.Now().Add(agentPongWait))

		var msg AgentFrame
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("[agent_router] node=%s parse error: %v", ac.NodeID, err)
			continue
		}

		ac.dispatch(&msg)
	}
}

// shutdown wakes everything that waits on this connection. Pending one-shots
// observe done; streams see their channel close.
func (ac *AgentConn) shutdown() {
	ac.closeOnce.Do(func() {
		close(ac.done)
		ac.mu.Lock()
		defer ac.mu.Unlock()
		ac.closed = true
		for id, ch := range ac.streams {
			delete(ac.streams, id)
			close(ch)
		}
	})
}

// pingLoop sends a WebSocket Ping every agentPingPeriod until run() finishes.
// A failed Ping means the socket is gone; close it so run() unblocks.
// WriteControl is safe to call concurrently with WriteJSON and has its own
// deadline, so it does not take writeMu.
func (ac *AgentConn) pingLoop() {
	t := time.NewTicker(agentPingPeriod)
	defer t.Stop()
	for {
		select {
		case <-ac.done:
			return
		case <-t.C:
			if err := ac.Conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(agentWriteWait)); err != nil {
				log.Printf("[agent_router] node=%s ping failed, closing: %v", ac.NodeID, err)
				_ = ac.Conn.Close()
				return
			}
		}
	}
}

// deliver hands msg to the stream or the pending request it answers, and reports
// whether there was one. It never blocks, which is what allows it to send while
// holding mu; without mu, the channel could be closed between finding it and
// sending on it.
func (ac *AgentConn) deliver(msg *AgentFrame) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ch, ok := ac.streams[msg.ID]; ok {
		select {
		case ch <- msg:
		default:
			log.Printf("[agent_router] node=%s stream=%s chan full, dropping frame", ac.NodeID, msg.ID)
		}
		return true
	}
	if ch, ok := ac.pending[msg.ID]; ok {
		// Removed first, so that a second reply can't fill the buffer of one.
		delete(ac.pending, msg.ID)
		ch <- msg
		return true
	}
	return false
}

func (ac *AgentConn) dispatch(msg *AgentFrame) {
	// ID-keyed messages: prefer stream match, then pending. One with an unknown
	// ID is dispatched by type.
	if msg.ID != "" && ac.deliver(msg) {
		return
	}

	ac.mu.Lock()
	handlers := ac.handlers
	ac.mu.Unlock()

	// Unsolicited messages: dispatch by type.
	switch msg.Type {
	case model.AgentTypeHeartbeat:
		if handlers.OnHeartbeat != nil {
			handlers.OnHeartbeat(msg.Payload)
		}
	case "node_metrics":
		ac.acceptNodeMetrics(msg.Payload)
	case model.AgentTypeRegister:
		var reg model.AgentRegisterPayload
		if json.Unmarshal(msg.Payload, &reg) == nil {
			ac.ConfigureExporter(reg)
			ac.SetServicesVersion(reg.ServicesVersion)
			ac.SetSecretRotationVersion(reg.SecretRotationVersion)
		}
		if handlers.OnReRegister != nil {
			handlers.OnReRegister(msg.Payload)
		}
	default:
		log.Printf("[agent_router] node=%s dropped message type=%s id=%q", ac.NodeID, msg.Type, msg.ID)
	}
}

// ============================================================================
// NodeManager — tracks AgentConn per nodeID.
// ============================================================================

// NodeManager manages active agent WebSocket connections.
type NodeManager struct {
	mu    sync.RWMutex
	conns map[string]*AgentConn // nodeID -> conn
}

// NewNodeManager creates a new NodeManager.
func NewNodeManager() *NodeManager {
	return &NodeManager{
		conns: make(map[string]*AgentConn),
	}
}

// RegisterConn registers a new agent connection and starts its read loop.
// Any existing connection for the same node is closed first.
func (m *NodeManager) RegisterConn(nodeID string, conn *websocket.Conn, setup ...func(*AgentConn)) *AgentConn {
	conn.SetReadLimit(agentReadLimit)

	m.mu.Lock()
	defer m.mu.Unlock()

	ac := &AgentConn{
		NodeID:  nodeID,
		Conn:    conn,
		pending: make(map[string]chan *AgentFrame),
		streams: make(map[string]chan *AgentFrame),
		done:    make(chan struct{}),
	}

	if old, ok := m.conns[nodeID]; ok {
		_ = old.Conn.Close()
	}
	m.conns[nodeID] = ac

	for _, configure := range setup {
		configure(ac)
	}
	go ac.run()
	return ac
}

// RemoveConn removes an agent connection (called after run() returns). If an
// expected connection is provided, a superseded handler cannot remove its
// replacement. The result tells the caller whether it should notify disconnect.
func (m *NodeManager) RemoveConn(nodeID string, expected ...*AgentConn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ac, ok := m.conns[nodeID]; ok {
		if len(expected) > 0 && ac != expected[0] {
			return false
		}
		// Ensure run() has terminated / resources released.
		_ = ac.Conn.Close()
		delete(m.conns, nodeID)
		return true
	}
	return false
}

// CloseConn closes the socket of a node that is still registered here but has
// been judged dead elsewhere (the heartbeat-threshold monitor). Closing makes
// run() return, after which the WS handler's deferred RemoveConn does the
// bookkeeping — so this deliberately does not touch the map. Returns whether
// there was a connection to close.
func (m *NodeManager) CloseConn(nodeID string) bool {
	m.mu.RLock()
	ac, ok := m.conns[nodeID]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	_ = ac.Conn.Close()
	return true
}

// GetConn returns the agent connection for a node.
func (m *NodeManager) GetConn(nodeID string) (*AgentConn, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ac, ok := m.conns[nodeID]
	return ac, ok
}

// ListOnlineNodes returns IDs of all connected nodes.
func (m *NodeManager) ListOnlineNodes() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.conns))
	for id := range m.conns {
		ids = append(ids, id)
	}
	return ids
}

// GetMetrics returns cached metrics for a node.
func (m *NodeManager) GetMetrics(nodeID string) *model.NodeMetrics {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if ac, ok := m.conns[nodeID]; ok {
		return ac.Metrics
	}
	return nil
}

// UpdateMetrics updates the cached metrics for a node.
func (m *NodeManager) UpdateMetrics(nodeID string, metrics *model.NodeMetrics) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ac, ok := m.conns[nodeID]; ok {
		ac.Metrics = metrics
	}
}

// ExecuteCommand sends an execute_command to an agent and waits for the result.
// It delegates to the AgentConn's request router so it plays nicely with other
// concurrent traffic (PTY streams, file ops, heartbeats).
func (m *NodeManager) ExecuteCommand(ctx context.Context, nodeID, command string, timeout int) (*model.AgentCommandResultPayload, error) {
	ac, ok := m.GetConn(nodeID)
	if !ok {
		return nil, errors.New("node is not online")
	}

	timeoutDuration := time.Duration(timeout) * time.Second
	if timeoutDuration <= 0 {
		timeoutDuration = 60 * time.Second
	}

	reply, err := ac.Request(ctx, model.AgentTypeCommand, model.AgentCommandPayload{
		Action:  "execute_command",
		Command: command,
		Timeout: timeout,
	}, timeoutDuration+10*time.Second) // router timeout > command timeout
	if err != nil {
		return nil, err
	}

	if reply.Type != model.AgentTypeCommandResult {
		return nil, fmt.Errorf("unexpected reply type: %s", reply.Type)
	}

	var result model.AgentCommandResultPayload
	if err := reply.Decode(&result); err != nil {
		return nil, fmt.Errorf("decode payload: %w", err)
	}
	return &result, nil
}

// UpdateAgent tells the agent to self-update to the latest release (via the
// server's /releases proxy chain) and waits for its result. On success the
// agent restarts, so the connection drops shortly after the reply arrives.
func (m *NodeManager) UpdateAgent(ctx context.Context, nodeID string) (*model.AgentUpdateResultPayload, error) {
	ac, ok := m.GetConn(nodeID)
	if !ok {
		return nil, errors.New("node is not online")
	}

	// Generous timeout: a binary download through the mirror can be slow.
	reply, err := ac.Request(ctx, model.AgentTypeUpdate, struct{}{}, 5*time.Minute)
	if err != nil {
		return nil, err
	}

	if reply.Type != model.AgentTypeUpdateResult {
		return nil, fmt.Errorf("unexpected reply type: %s", reply.Type)
	}

	var result model.AgentUpdateResultPayload
	if err := reply.Decode(&result); err != nil {
		return nil, fmt.Errorf("decode payload: %w", err)
	}
	return &result, nil
}
