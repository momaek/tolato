package handler

import (
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/server/internal/geoip"
	"github.com/momaek/tolato/server/internal/model"
	agentnode "github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/store"
)

// resolvePublicIP returns connIP only when it parses to a routable public
// address. Used to filter out the docker bridge gateway / loopback /
// Cloudflare-edge cases where c.ClientIP() doesn't reflect the real client.
func resolvePublicIP(connIP string) string {
	ip := net.ParseIP(connIP)
	if ip == nil || !geoip.IsPublicIP(ip) {
		return ""
	}
	return connIP
}

// preferredIP picks the better of an agent-reported IP and a server-detected
// connection IP.
//
// Default to trusting the agent's self-report — getLocalIP() works correctly
// for the vast majority of nodes (single-NIC public VPS). Only fall back to
// the connection IP when the agent reported something private/unparseable
// (NAT'd hosts that picked the wrong interface). This deliberately avoids
// overwriting working public IPs with whatever the connection happens to be —
// behind Cloudflare/Caddy that connection IP might be a CDN edge address, not
// the real client.
func preferredIP(agentIP, connPublicIP string) string {
	if ip := net.ParseIP(agentIP); ip != nil && geoip.IsPublicIP(ip) {
		return agentIP
	}
	if connPublicIP != "" {
		return connPublicIP
	}
	return agentIP
}

// registerWait bounds how long a freshly upgraded, token-authenticated socket
// may sit there without sending its register message.
const registerWait = 30 * time.Second

// registerReadLimit bounds the frames read before a node is registered, when
// only a small register message is due. NodeManager.RegisterConn raises it.
const registerReadLimit = 64 << 10

// agentUpgrader is initialized by InitUpgraders with origin checking.
var agentUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		// Agent connections have no Origin header (non-browser), allow by default.
		// This will be overridden by InitUpgraders.
		return r.Header.Get("Origin") == ""
	},
}

// headerAgentNodeID names the node a connecting agent claims to be. Its
// presence is what makes the bearer credential a node secret rather than a
// registration token.
const headerAgentNodeID = "X-Agent-Node-ID"

// agentCredentials is what a connecting agent presents: a registration token,
// or a node id and that node's secret.
type agentCredentials struct {
	token  string
	nodeID string
	secret string
	legacy bool // taken from the URL query
}

// readAgentCredentials prefers the Authorization header, which reverse proxies
// know to keep out of their access logs. Agents that predate it put everything
// in the URL query; they are still let in so that they can be updated.
//
// A request that carries a bearer credential is judged on that alone and never
// falls back to its query. Other Authorization schemes are not ours (a proxy's
// basic auth, say) and are ignored.
func readAgentCredentials(r *http.Request) agentCredentials {
	scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if strings.EqualFold(scheme, "Bearer") {
		value = strings.TrimSpace(value)
		if nodeID := r.Header.Get(headerAgentNodeID); nodeID != "" {
			return agentCredentials{nodeID: nodeID, secret: value}
		}
		return agentCredentials{token: value}
	}
	q := r.URL.Query()
	creds := agentCredentials{nodeID: q.Get("node_id"), secret: q.Get("secret"), legacy: true}
	if creds.nodeID == "" || creds.secret == "" {
		creds.token = q.Get("token")
	}
	return creds
}

// AgentWSHandler handles /ws/agent WebSocket connections from node agents.
//
// Two connection modes (readAgentCredentials has the wire format):
//   - First time: registration token → wait for the register message to create the Node
//   - Reconnect:  node id + secret   → validate the existing node's identity
func AgentWSHandler(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		creds := readAgentCredentials(c.Request)

		// Determine connection mode
		var (
			regToken     *model.RegistrationToken // non-nil = first-time registration
			existingNode *model.Node              // non-nil = reconnection
		)

		if creds.nodeID != "" && creds.secret != "" {
			// Reconnection mode: validate node_id + secret
			node, rotationID, err := store.AuthenticateNode(creds.nodeID, creds.secret)
			if err != nil && !errors.Is(err, store.ErrNodeAuth) {
				// Not the agent's fault: a 401 would make it doubt its secret.
				log.Printf("Agent authentication unavailable: %v", err)
				c.JSON(http.StatusServiceUnavailable, model.ErrorResponse{
					Error:   "unavailable",
					Message: "authentication is temporarily unavailable",
				})
				return
			}
			if err != nil {
				c.JSON(http.StatusUnauthorized, model.ErrorResponse{
					Error:   "unauthorized",
					Message: "invalid node_id or secret",
				})
				return
			}
			existingNode = node
			if rotationID != "" {
				log.Printf("Agent secret rotated: node=%s rotation=%s", node.ID, rotationID)
				// Whoever is still connected did so with the secret that just died.
				deps.NodeManager.CloseConn(node.ID)
				entry := rotationAudit(auditBy(c, "agent"), node, rotationID, "committed")
				if err := store.CreateAuditLog(entry); err != nil {
					log.Printf("Failed to audit secret rotation: node=%s: %v", node.ID, err)
				}
			}
			if creds.legacy {
				log.Printf("Agent authenticated through the URL query (deprecated, update the agent): node=%s", node.ID)
			}
		} else if creds.token != "" {
			// First-time registration mode: validate registration token
			rt, err := store.GetRegistrationToken(creds.token)
			if err != nil {
				c.JSON(http.StatusUnauthorized, model.ErrorResponse{
					Error:   "unauthorized",
					Message: "invalid or expired registration token",
				})
				return
			}
			regToken = rt
			if creds.legacy {
				log.Printf("Agent registering through the URL query (deprecated, update the agent)")
			}
		} else {
			c.JSON(http.StatusUnauthorized, model.ErrorResponse{
				Error:   "unauthorized",
				Message: "provide a registration token, or a node id and its secret",
			})
			return
		}

		// Capture the real client IP from the connection (honors X-Forwarded-For
		// only for trusted proxies set in router.go). Empty when the apparent
		// source is private/loopback — usually means the reverse proxy isn't
		// forwarding X-Forwarded-For, in which case we'd be writing the docker
		// bridge gateway (e.g. 172.22.0.1) into every node row. Better to fall
		// back to the agent's self-report than to corrupt every row.
		clientIP := resolvePublicIP(c.ClientIP())

		// Upgrade to WebSocket
		conn, err := agentUpgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			log.Printf("WebSocket upgrade failed: %v", err)
			return
		}
		defer conn.Close()
		conn.SetReadLimit(registerReadLimit)

		// If reconnecting, send ack immediately and register connection
		if existingNode != nil {
			payload := model.AgentAuthResponse{NodeID: existingNode.ID, MetricsVersion: 1}
			if creds.legacy {
				// These agents save whatever secret the ack names, so leaving it
				// out would wipe theirs. Name the one they just presented.
				payload.Secret = creds.secret
			}
			ack := model.WSMessage{Type: "register_ack", Payload: payload}
			if err := conn.WriteJSON(ack); err != nil {
				log.Printf("Failed to send register_ack: %v", err)
				return
			}

			ac := deps.NodeManager.RegisterConn(existingNode.ID, conn, func(ac *agentnode.AgentConn) {
				installSystemHandlers(deps, existingNode.ID, clientIP, ac)
			})
			defer func() {
				removed := deps.NodeManager.RemoveConn(existingNode.ID, ac)
				// A dropped WS doesn't prove the node is gone (a network blip looks
				// identical to a crash), so defer the offline decision to the
				// heartbeat-threshold monitor instead of alerting on every reconnect.
				if removed {
					deps.Notifier.OnDisconnect(existingNode.ID)
				}
				log.Printf("Agent disconnected (reconnect): node=%s", existingNode.ID)
			}()

			// A rotation may have retired this secret since it was checked above,
			// in which case this connection has just displaced the legitimate one.
			// Registered connections are closed on commit, so checking once after
			// registering leaves no gap.
			if ok, err := store.IsCurrentSecret(existingNode.ID, creds.secret); err != nil || !ok {
				log.Printf("Agent secret no longer current, closing: node=%s", existingNode.ID)
				_ = conn.Close()
				return
			}

			// Heal nodes whose stored IP is private/garbage (NAT'd agent picked
			// the wrong interface) by replacing with the public connection IP
			// when available. Don't disturb already-good public IPs.
			if newIP := preferredIP(existingNode.IP, clientIP); newIP != existingNode.IP {
				updates := map[string]any{"ip": newIP}
				if geo, _ := deps.GeoIP.Lookup(newIP); !geo.IsZero() {
					updates["country_code"] = geo.CountryCode
					updates["city"] = geo.City
					updates["asn"] = geo.ASN
				}
				_ = store.UpdateNode(existingNode.ID, updates)
			}

			log.Printf("Agent reconnected: node=%s", existingNode.ID)
			if changed, _ := store.MarkOnline(existingNode.ID); changed {
				deps.Notifier.NotifyOnline(existingNode.ID)
			}
			_ = store.UpdateHeartbeat(existingNode.ID)

			// Block until the router goroutine finishes.
			<-ac.Done()
			return
		}

		// First-time registration: wait for the register message to create the Node
		log.Printf("Agent connected with token, waiting for register message...")

		// Don't let a client that upgrades and then goes quiet pin this handler
		// forever. Once registered, the router (NodeManager.RegisterConn) takes
		// over the read side and installs its own ping/pong-driven deadline.
		_ = conn.SetReadDeadline(time.Now().Add(registerWait))

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				log.Printf("Agent disconnected before register: %v", err)
				return
			}

			var msg agentnode.AgentFrame
			if err := json.Unmarshal(raw, &msg); err != nil {
				log.Printf("Failed to parse agent message: %v", err)
				continue
			}

			if msg.Type != model.AgentTypeRegister {
				log.Printf("Expected register message, got: %s", msg.Type)
				continue
			}

			var reg model.AgentRegisterPayload
			if err := msg.Decode(&reg); err != nil {
				log.Printf("Failed to parse register payload: %v", err)
				continue
			}

			reg.IP = preferredIP(reg.IP, clientIP)

			// Create node in database (with best-effort GeoIP lookup)
			agentSecret, err := store.NewAgentSecret()
			if err != nil {
				log.Printf("Failed to generate an agent secret: %v", err)
				return
			}
			geo, _ := deps.GeoIP.Lookup(reg.IP)
			node, err := store.CreateNodeFromRegistration(reg, regToken, agentSecret, geo, auditBy(c, "agent"))
			if err != nil {
				log.Printf("Failed to create node: %v", err)
				errMsg := model.WSMessage{Type: "error", Payload: map[string]string{"message": "registration failed"}}
				_ = conn.WriteJSON(errMsg)
				return
			}

			// Enrol into the token's node group, if it names one. This is how a
			// freshly installed machine inherits permissions: the grants on the
			// group already exist, so the right people can reach it as soon as
			// it appears — without anyone editing the install command.
			if regToken.NodeGroupID != nil && *regToken.NodeGroupID != "" {
				if err := store.AddNodeToGroup(*regToken.NodeGroupID, node.ID); err != nil {
					// Non-fatal: the node is registered and an admin can move it
					// by hand. Failing the registration would be worse.
					log.Printf("Failed to add node %s to group %s: %v", node.ID, *regToken.NodeGroupID, err)
				}
			}

			// Send register_ack with node_id + secret
			ack := model.WSMessage{
				Type: "register_ack",
				Payload: model.AgentAuthResponse{
					NodeID:         node.ID,
					Secret:         agentSecret,
					MetricsVersion: 1,
				},
			}
			if err := conn.WriteJSON(ack); err != nil {
				log.Printf("Failed to send register_ack: %v", err)
				return
			}

			// Register connection
			ac := deps.NodeManager.RegisterConn(node.ID, conn, func(ac *agentnode.AgentConn) {
				ac.ConfigureExporter(reg)
				ac.SetServicesVersion(reg.ServicesVersion)
				ac.SetSecretRotationVersion(reg.SecretRotationVersion)
				installSystemHandlers(deps, node.ID, clientIP, ac)
			})
			defer func() {
				removed := deps.NodeManager.RemoveConn(node.ID, ac)
				// See the reconnect path above: let the monitor's threshold decide
				// offline so flaps don't fire spurious offline/recovery pairs.
				if removed {
					deps.Notifier.OnDisconnect(node.ID)
				}
				log.Printf("Agent disconnected (new): node=%s", node.ID)
			}()

			log.Printf("Agent registered: node=%s hostname=%s os=%s ip=%s", node.ID, reg.Hostname, reg.OS, reg.IP)

			// Block until the router goroutine finishes.
			<-ac.Done()
			return
		}
	}
}

// installSystemHandlers wires heartbeat / re-register callbacks on the AgentConn
// router. All message reading is owned by the router goroutine started by
// NodeManager.RegisterConn.
//
// clientIP is the public source IP captured at WebSocket upgrade time, or
// empty when the connection came from a private/loopback address.
func installSystemHandlers(deps *Deps, nodeID, clientIP string, ac *agentnode.AgentConn) {
	ac.SetSystemHandlers(agentnode.SystemHandlers{
		OnHeartbeat: func(payload json.RawMessage) {
			handleAgentHeartbeat(deps, nodeID, payload)
		},
		OnReRegister: func(payload json.RawMessage) {
			handleAgentReRegister(deps, nodeID, clientIP, payload)
		},
	})
}

func handleAgentReRegister(deps *Deps, nodeID, clientIP string, payload json.RawMessage) {
	var reg model.AgentRegisterPayload
	if err := json.Unmarshal(payload, &reg); err != nil {
		return
	}
	ip := preferredIP(reg.IP, clientIP)
	updates := map[string]any{
		"name":            reg.Hostname,
		"os":              reg.OS,
		"kernel":          reg.Kernel,
		"ip":              ip,
		"agent_version":   reg.AgentVersion,
		"cpu_cores":       reg.CPUCores,
		"memory_total_mb": reg.MemoryTotalMB,
		"disk_total_gb":   reg.DiskTotalGB,
		"status":          "online",
	}
	if geo, _ := deps.GeoIP.Lookup(ip); !geo.IsZero() {
		updates["country_code"] = geo.CountryCode
		updates["city"] = geo.City
		updates["asn"] = geo.ASN
	}
	_ = store.UpdateNode(nodeID, updates)
}

func handleAgentHeartbeat(deps *Deps, nodeID string, payload json.RawMessage) {
	var hb model.AgentHeartbeatPayload
	if err := json.Unmarshal(payload, &hb); err != nil {
		log.Printf("Failed to unmarshal heartbeat payload: %v", err)
		return
	}

	// Detect offline→online recovery (the conditional UPDATE only changes a row
	// on the actual transition edge), then refresh the heartbeat timestamp.
	if changed, _ := store.MarkOnline(nodeID); changed {
		deps.Notifier.NotifyOnline(nodeID)
	}
	if err := store.UpdateHeartbeat(nodeID); err != nil {
		log.Printf("Failed to update heartbeat: %v", err)
	}

	deps.NodeManager.UpdateMetrics(nodeID, &model.NodeMetrics{
		CPU:     hb.CPU,
		Memory:  hb.Memory,
		Disk:    hb.Disk,
		Uptime:  hb.Uptime,
		LoadAvg: hb.LoadAvg,
	})
}
