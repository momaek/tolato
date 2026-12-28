package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/agent/internal/collector"
	"github.com/momaek/tolato/agent/internal/executor"
	"github.com/momaek/tolato/agent/internal/files"
	"github.com/momaek/tolato/agent/internal/identity"
	"github.com/momaek/tolato/agent/internal/redact"
	"github.com/momaek/tolato/agent/internal/services"
	"github.com/momaek/tolato/agent/internal/terminal"
)

// Version is the agent build version, reported on register and printed by the
// `--version` flag. The self-update flow verifies a freshly downloaded binary
// by invoking `--version` on it and compares the output to this value to decide
// whether a swap is needed — so `--version` MUST print exactly this string, and
// release builds MUST inject the real version via:
//
//	-ldflags "-X github.com/momaek/tolato/agent/internal/client.Version=v1.2.3"
//
// (It's a var, not a const, precisely so -X can override it.) Unset = dev build.
var Version = "dev"

// Reconnect tuning. These are vars (not consts) only so tests can shrink them.
//
// The delay doubles after every attempt and starts over once a connection has
// stayed registered for stableAfter. Merely being acked is not enough: a
// server that accepts and then drops us, or two agents sharing one identity
// and displacing each other, would otherwise reconnect at full speed forever.
var (
	initialBackoff = 1 * time.Second
	maxBackoff     = 60 * time.Second
	stableAfter    = 60 * time.Second
)

// Liveness tuning. These are vars (not consts) only so tests can shrink them.
//
// The connection is considered dead when nothing has been read from the
// server for pongWait. Every heartbeat tick also sends a WebSocket Ping; the
// server's default ping handler answers with a Pong, which (like any other
// inbound frame) pushes the read deadline forward. Without this, a socket
// whose peer silently vanished — or whose write side is wedged — stays
// "open" forever: TCP keepalives keep the kernel happy, but no application
// frame ever moves, and readLoop blocks until the heat death of the universe.
// See momaek/tolato#15.
var (
	heartbeatInterval = 30 * time.Second
	pongWait          = 90 * time.Second // 3 missed pongs; ≥ 2× heartbeatInterval, see timing_test.go
	writeWait         = 10 * time.Second
	// Command results, file reads and metrics can be large; on a lossy long-haul link
	// a multi-megabyte frame can legitimately take more than writeWait.
	bulkWriteWait = 60 * time.Second
)

// ---- Wire protocol types ----

// WSMessage is the envelope for all WebSocket messages.
type WSMessage struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// RegisterPayload is sent from agent to server on connect.
type RegisterPayload struct {
	ServicesVersion        int     `json:"services_version,omitempty"`
	SecretRotationVersion  int     `json:"secret_rotation_version,omitempty"`
	NodeExporterEnabled    bool    `json:"node_exporter_enabled,omitempty"`
	MetricsIntervalSeconds float64 `json:"metrics_interval_seconds,omitempty"`
	Hostname               string  `json:"hostname"`
	OS                     string  `json:"os"`
	Kernel                 string  `json:"kernel"`
	IP                     string  `json:"ip"`
	AgentVersion           string  `json:"agent_version"`
	CPUCores               int     `json:"cpu_cores"`
	MemoryTotalMB          int     `json:"memory_total_mb"`
	DiskTotalGB            int     `json:"disk_total_gb"`
}

// HeartbeatPayload is the periodic metrics report.
type HeartbeatPayload struct {
	CPU     float64    `json:"cpu"`
	Memory  float64    `json:"memory"`
	Disk    float64    `json:"disk"`
	Uptime  int64      `json:"uptime"`
	LoadAvg [3]float64 `json:"load_avg"`
}

// CommandPayload is received from the server.
type CommandPayload struct {
	Action  string `json:"action"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// CommandResultPayload is sent back to the server.
type CommandResultPayload struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"duration_ms"`
}

// RegisterAckPayload is received from the server after registration. Secret is
// only of interest the first time; after that the agent already has it.
type RegisterAckPayload struct {
	MetricsVersion int    `json:"metrics_version,omitempty"`
	NodeID         string `json:"node_id"`
	Secret         string `json:"secret"`
}

// --- PTY / File op payloads (agent side) ---

type PTYOpenPayload struct {
	Cols  uint16 `json:"cols"`
	Rows  uint16 `json:"rows"`
	Shell string `json:"shell,omitempty"`
	Cwd   string `json:"cwd,omitempty"`
}

type PTYInputPayload struct {
	Data string `json:"data"` // base64
}

type PTYResizePayload struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

type PTYOutputPayload struct {
	Data string `json:"data"` // base64
}

type PTYExitPayload struct {
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

type FileOpPayload struct {
	Op     string `json:"op"`
	Path   string `json:"path"`
	Data   string `json:"data,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Length int64  `json:"length,omitempty"`
	From   string `json:"from,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// ---- Client ----

// Client manages the WebSocket connection to the server.
type Client struct {
	serverURL string
	token     string // one-time registration token

	identityStore *identity.Store
	ident         *identity.Identity

	// Credential state, only touched from the Run goroutine (as is ident).
	// connSecret is the node secret the current connection authenticated with;
	// empty while registering with a token. usePrevious makes the next dial
	// present ident.PreviousSecret, after the server refused ident.Secret.
	connSecret  string
	usePrevious bool

	nodeExporter *metricsConfig
	services     *services.Manager
	collector    *collector.Collector
	executor     *executor.Executor

	conn   *websocket.Conn
	connMu sync.Mutex // protects conn writes

	// When the current (or last) connection got its register_ack; zero if it
	// never did. Only touched from the Run goroutine.
	ackedAt time.Time

	ptyMu       sync.Mutex
	ptySessions map[string]*terminal.Session // streamID -> session

	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

// NewClient creates a new WebSocket client.
func NewClient(serverURL, token string, store *identity.Store, ident *identity.Identity, col *collector.Collector, exec *executor.Executor) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{
		serverURL:     serverURL,
		token:         token,
		identityStore: store,
		ident:         ident,
		collector:     col,
		executor:      exec,
		ptySessions:   make(map[string]*terminal.Session),
		done:          make(chan struct{}),
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Run connects to the server and enters the reconnect loop.
// It blocks until the context is cancelled or Stop() is called.
func (c *Client) Run() {
	backoff := initialBackoff

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		err := c.connectAndServe()
		if errors.Is(err, errSecretRotated) {
			// The server is waiting to see the new secret.
			log.Printf("[ws] node secret replaced, reconnecting with the new one")
			backoff = initialBackoff
			continue
		}
		if err != nil {
			log.Printf("[ws] connection error: %s", c.redactErr(err))
		}
		if !c.ackedAt.IsZero() && time.Since(c.ackedAt) >= stableAfter {
			backoff = initialBackoff
		}

		// Check if we are shutting down
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		log.Printf("[ws] reconnecting in %v ...", backoff)
		select {
		case <-time.After(backoff):
		case <-c.ctx.Done():
			return
		}

		// Exponential backoff
		backoff = time.Duration(math.Min(float64(backoff)*2, float64(maxBackoff)))
	}
}

// Stop gracefully shuts down the client.
func (c *Client) Stop() {
	c.cancel()
	c.connMu.Lock()
	if c.conn != nil {
		_ = c.conn.WriteMessage(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		)
		_ = c.conn.Close()
	}
	c.connMu.Unlock()
}

// connectAndServe dials the server, registers, and runs read/heartbeat loops.
func (c *Client) connectAndServe() error {
	c.ackedAt = time.Time{}

	wsURL, header, err := c.handshake()
	if err != nil {
		return fmt.Errorf("build URL: %w", err)
	}

	log.Printf("[ws] connecting to %s", redact.URL(wsURL))
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		if resp == nil {
			return fmt.Errorf("dial: %w", err)
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return c.credentialsRefused()
		}
		return fmt.Errorf("dial: %w (HTTP %d)", err, resp.StatusCode)
	}

	c.connMu.Lock()
	c.conn = conn
	c.connMu.Unlock()

	defer func() {
		c.connMu.Lock()
		_ = conn.Close()
		if c.conn == conn {
			c.conn = nil
		}
		c.connMu.Unlock()
	}()

	// Read-side liveness: any inbound frame (Pong, register_ack, command, ...)
	// extends the deadline; silence for pongWait makes ReadJSON fail, which
	// tears the connection down and lets Run() reconnect.
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	// Send register message
	if err := c.sendRegister(); err != nil {
		return fmt.Errorf("register: %w", err)
	}

	// Per-connection context for heartbeat goroutine
	connCtx, connCancel := context.WithCancel(c.ctx)
	defer connCancel()

	// Start heartbeat in background
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		c.heartbeatLoop(connCtx, conn)
	}()

	// Wait for capability negotiation before collecting or sending metrics.
	metricsReady := make(chan int, 1)
	metricsDone := make(chan struct{})
	go func() { defer close(metricsDone); c.metricsLoop(connCtx, conn, metricsReady) }()
	// Read loop (blocks until error)
	err = c.readLoop(conn, metricsReady)

	// Cancel heartbeat and wait for it
	connCancel()
	<-heartbeatDone
	<-metricsDone

	return err
}

// headerAgentNodeID tells the server that the bearer credential is this node's
// secret rather than a registration token.
const headerAgentNodeID = "X-Agent-Node-ID"

// handshake returns the URL and headers to dial with, and records which secret
// they present. Credentials travel in the Authorization header: unlike the URL,
// neither this agent nor a reverse proxy writes that to a log.
func (c *Client) handshake() (string, http.Header, error) {
	u, err := url.Parse(c.serverURL)
	if err != nil {
		return "", nil, err
	}
	// Older versions sent credentials here; don't let a --server value copied
	// from one of their log lines bring them back.
	if u.RawQuery != "" {
		q := u.Query()
		q.Del("node_id")
		q.Del("secret")
		q.Del("token")
		u.RawQuery = q.Encode()
	}

	header := http.Header{}
	c.connSecret = ""
	if c.ident != nil {
		// Reconnect with identity
		c.connSecret = c.ident.Secret
		if c.usePrevious && c.ident.PreviousSecret != "" {
			c.connSecret = c.ident.PreviousSecret
		}
		header.Set(headerAgentNodeID, c.ident.NodeID)
		header.Set("Authorization", "Bearer "+c.connSecret)
	} else if c.token != "" {
		// First connect with token
		header.Set("Authorization", "Bearer "+c.token)
	}
	return u.String(), header, nil
}

// credentialsRefused reports an HTTP 401. If a rotation is unresolved, the
// server may have dropped the new secret, so the next dial tries the other one.
// Neither is discarded until the server has accepted one of them.
func (c *Client) credentialsRefused() error {
	if c.ident != nil && c.ident.PreviousSecret != "" {
		c.usePrevious = !c.usePrevious
		return errors.New("dial: server refused this node secret, trying the other one of an unfinished rotation")
	}
	return errors.New("dial: server refused the agent's credentials (HTTP 401); a server older than this agent must be upgraded first")
}

// redactErr renders err for the log without any credential this agent holds.
func (c *Client) redactErr(err error) string {
	secrets := []string{c.token, c.connSecret}
	if c.ident != nil {
		secrets = append(secrets, c.ident.Secret, c.ident.PreviousSecret)
	}
	return redact.Error(err, secrets...)
}

// sendRegister sends the register message with system info.
func (c *Client) sendRegister() error {
	sysInfo := c.collector.GetSystemInfo()

	payload := RegisterPayload{
		SecretRotationVersion: 1,
		NodeExporterEnabled:   c.nodeExporter != nil,
		Hostname:              sysInfo.Hostname,
		OS:                    sysInfo.OS,
		Kernel:                sysInfo.Kernel,
		IP:                    sysInfo.IP,
		AgentVersion:          Version,
		CPUCores:              sysInfo.CPUCores,
		MemoryTotalMB:         sysInfo.MemoryTotalMB,
		DiskTotalGB:           sysInfo.DiskTotalGB,
	}
	if c.services != nil {
		payload.ServicesVersion = 1
	}

	if c.nodeExporter != nil {
		payload.MetricsIntervalSeconds = c.nodeExporter.interval.Seconds()
	}
	return c.sendMessage("register", "", payload)
}

// sendMessage marshals and sends a WSMessage with the default write deadline.
func (c *Client) sendMessage(msgType, id string, payload interface{}) error {
	return c.sendMessageWait(msgType, id, payload, writeWait)
}

// sendBulkMessage is sendMessage with the longer deadline for potentially
// large frames (command results, file reads).
func (c *Client) sendBulkMessage(msgType, id string, payload interface{}) error {
	return c.sendMessageWait(msgType, id, payload, bulkWriteWait)
}

// sendMessageWait marshals and sends a WSMessage, failing the write after wait.
//
// A write error is terminal for the connection: gorilla records the first
// fatal write error and returns it for every subsequent write without
// touching the socket, so once one frame times out nothing else will ever
// get through. Close the socket right here so readLoop unblocks, connectAndServe
// returns, and Run() dials a fresh connection — instead of leaving a process
// that looks alive but can never answer again.
func (c *Client) sendMessageWait(msgType, id string, payload interface{}, wait time.Duration) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	msg := WSMessage{
		Type:    msgType,
		ID:      id,
		Payload: raw,
	}

	c.connMu.Lock()
	defer c.connMu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("connection closed")
	}

	_ = c.conn.SetWriteDeadline(time.Now().Add(wait))
	if err := c.conn.WriteJSON(msg); err != nil {
		log.Printf("[ws] write %s failed, dropping connection: %v", msgType, err)
		_ = c.conn.Close()
		return err
	}
	return nil
}

// readLoop reads messages from the server until an error occurs.
func (c *Client) readLoop(conn *websocket.Conn, metricsReady chan<- int) error {
	for {
		var msg WSMessage
		err := conn.ReadJSON(&msg)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return fmt.Errorf("no frame or pong from server for %s, dropping connection: %w", pongWait, err)
			}
			return fmt.Errorf("read: %w", err)
		}
		// Server traffic proves the link is alive just as well as a Pong does.
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))

		switch msg.Type {
		case "register_ack":
			c.handleRegisterAck(msg)
			var ack RegisterAckPayload
			if json.Unmarshal(msg.Payload, &ack) == nil {
				select {
				case metricsReady <- ack.MetricsVersion:
				default:
				}
			}
		case "rotate_secret":
			// Inline, not in a goroutine: it replaces ident, and nothing else on
			// this connection matters once it has.
			if c.handleRotateSecret(msg) {
				return errSecretRotated
			}
		case "command":
			go c.handleCommand(msg)
		case "update":
			go c.handleUpdate(msg)
		case "pty_open":
			go c.handlePTYOpen(msg)
		case "pty_input":
			c.handlePTYInput(msg)
		case "pty_resize":
			c.handlePTYResize(msg)
		case "pty_close":
			c.handlePTYClose(msg)
		case "file_op":
			go c.handleFileOp(msg)
		case "service":
			go c.handleService(conn, msg)
		default:
			log.Printf("[ws] unknown message type: %s", msg.Type)
		}
	}
}

// handleRegisterAck processes the server's registration acknowledgment.
func (c *Client) handleRegisterAck(msg WSMessage) {
	var ack RegisterAckPayload
	if err := json.Unmarshal(msg.Payload, &ack); err != nil {
		log.Printf("[ws] failed to parse register_ack: %v", err)
		return
	}

	nodeID, secret := ack.NodeID, ack.Secret
	if c.connSecret != "" {
		// The server has just accepted this secret, so it is the one to keep,
		// and any other one left over from a rotation is dead.
		nodeID, secret = c.ident.NodeID, c.connSecret
	}
	if nodeID == "" || secret == "" {
		log.Printf("[ws] register_ack carries no identity, ignoring it")
		return
	}
	c.ackedAt = time.Now()
	c.connSecret = secret
	c.usePrevious = false

	sysInfo := c.collector.GetSystemInfo()
	c.ident = &identity.Identity{
		NodeID:   nodeID,
		Secret:   secret,
		Hostname: sysInfo.Hostname,
		OS:       sysInfo.OS,
		Version:  Version,
	}

	if err := c.identityStore.Save(c.ident); err != nil {
		log.Printf("[ws] failed to save identity: %v", err)
	} else {
		log.Printf("[ws] registered as node_id=%s, identity saved to %s", nodeID, c.identityStore.Path())
	}
}

// handleCommand executes a command received from the server.
func (c *Client) handleCommand(msg WSMessage) {
	var cmd CommandPayload
	if err := json.Unmarshal(msg.Payload, &cmd); err != nil {
		log.Printf("[ws] failed to parse command: %v", err)
		return
	}

	if cmd.Action != "execute_command" {
		log.Printf("[ws] unknown command action: %s", cmd.Action)
		return
	}

	// Not the command itself: command lines carry passwords and tokens, and the
	// server's audit log already has it.
	log.Printf("[ws] executing command (id=%s, timeout=%ds, %d bytes)", msg.ID, cmd.Timeout, len(cmd.Command))

	result := c.executor.Execute(context.Background(), cmd.Command, cmd.Timeout)

	payload := CommandResultPayload{
		ExitCode:   result.ExitCode,
		Stdout:     result.Stdout,
		Stderr:     result.Stderr,
		DurationMS: result.DurationMS,
	}

	if err := c.sendBulkMessage("command_result", msg.ID, payload); err != nil {
		log.Printf("[ws] failed to send command_result: %v", err)
	}
}

// heartbeatLoop sends periodic heartbeat messages, each followed by a Ping
// so the server's Pong keeps our read deadline (see connectAndServe) fresh.
//
// Any send failure closes conn: heartbeat frames go through sendMessage, which
// already does that, and a failed Ping is handled here. Either way readLoop
// wakes up with an error and the reconnect path runs. Merely returning from
// this goroutine (the old behaviour) left readLoop parked on a dead socket
// with nobody left to notice.
func (c *Client) heartbeatLoop(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			metrics := c.collector.GetMetrics()
			payload := HeartbeatPayload{
				CPU:     metrics.CPU,
				Memory:  metrics.Memory,
				Disk:    metrics.Disk,
				Uptime:  metrics.Uptime,
				LoadAvg: metrics.LoadAvg,
			}
			if err := c.sendMessage("heartbeat", "", payload); err != nil {
				log.Printf("[ws] heartbeat send failed: %v", err)
				return
			}
			// WriteControl is safe to call concurrently with other writes and
			// has its own deadline, so it doesn't need connMu.
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				log.Printf("[ws] ping failed, dropping connection: %v", err)
				_ = conn.Close()
				return
			}
		}
	}
}

// ============================================================================
// PTY + file op handlers
// ============================================================================

func (c *Client) handlePTYOpen(msg WSMessage) {
	var p PTYOpenPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		log.Printf("[ws] pty_open parse: %v", err)
		return
	}

	sess, err := terminal.Start(p.Shell, p.Cwd, p.Cols, p.Rows)
	if err != nil {
		log.Printf("[ws] pty_open start: %v", err)
		_ = c.sendMessage("pty_exit", msg.ID, PTYExitPayload{ExitCode: -1, Error: err.Error()})
		return
	}

	c.ptyMu.Lock()
	// If a session already exists for this stream ID, kill it first.
	if old, ok := c.ptySessions[msg.ID]; ok {
		old.Close()
	}
	c.ptySessions[msg.ID] = sess
	c.ptyMu.Unlock()

	streamID := msg.ID

	// Output pump: read PTY bytes and emit pty_output frames to the server.
	go func() {
		for chunk := range sess.Output() {
			payload := PTYOutputPayload{Data: base64.StdEncoding.EncodeToString(chunk)}
			if err := c.sendMessage("pty_output", streamID, payload); err != nil {
				log.Printf("[ws] pty_output send: %v", err)
				return
			}
		}
		// Output channel closed → session ended.
		<-sess.Closed()

		c.ptyMu.Lock()
		delete(c.ptySessions, streamID)
		c.ptyMu.Unlock()

		exitErr := ""
		if e := sess.ExitError(); e != nil {
			exitErr = e.Error()
		}
		_ = c.sendMessage("pty_exit", streamID, PTYExitPayload{
			ExitCode: sess.ExitCode(),
			Error:    exitErr,
		})
	}()
}

func (c *Client) handlePTYInput(msg WSMessage) {
	var p PTYInputPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		return
	}
	c.ptyMu.Lock()
	sess := c.ptySessions[msg.ID]
	c.ptyMu.Unlock()
	if sess == nil {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil {
		return
	}
	_, _ = sess.Write(raw)
}

func (c *Client) handlePTYResize(msg WSMessage) {
	var p PTYResizePayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		return
	}
	c.ptyMu.Lock()
	sess := c.ptySessions[msg.ID]
	c.ptyMu.Unlock()
	if sess == nil {
		return
	}
	_ = sess.Resize(p.Cols, p.Rows)
}

func (c *Client) handlePTYClose(msg WSMessage) {
	c.ptyMu.Lock()
	sess := c.ptySessions[msg.ID]
	delete(c.ptySessions, msg.ID)
	c.ptyMu.Unlock()
	if sess != nil {
		sess.Close()
	}
}

func (c *Client) handleFileOp(msg WSMessage) {
	var p FileOpPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		_ = c.sendMessage("file_result", msg.ID, files.Response{OK: false, Error: "invalid payload"})
		return
	}
	resp := files.Handle(files.Request{
		Op:     p.Op,
		Path:   p.Path,
		Data:   p.Data,
		Mode:   p.Mode,
		Offset: p.Offset,
		Length: p.Length,
		From:   p.From,
		SHA256: p.SHA256,
	})
	_ = c.sendBulkMessage("file_result", msg.ID, resp)
}
