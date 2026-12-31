package store

import (
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/momaek/tolato/server/internal/geoip"
	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
)

// --- Registration Tokens ---

// CreateRegistrationToken creates a reusable registration token with expiry.
// A non-positive expiry means the token never expires. audit says who asked and
// from where; the entry commits with the token or not at all. It names the token
// by fingerprint, since the token's id is the token.
func CreateRegistrationToken(aliasPrefix *string, nodeGroupID *string, expiry time.Duration, audit *model.AuditLog) (*model.RegistrationToken, error) {
	var expiresAt time.Time
	if expiry > 0 {
		expiresAt = time.Now().Add(expiry)
	} else {
		// Far-future sentinel so the existing "expires_at > now" check still passes.
		expiresAt = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	}
	token := &model.RegistrationToken{
		ID:          uuid.New().String(),
		AliasPrefix: aliasPrefix,
		NodeGroupID: nodeGroupID,
		ExpiresAt:   expiresAt,
	}
	expires := "never"
	if expiry > 0 {
		expires = model.AuditTime(expiresAt)
	}
	fingerprint := model.Fingerprint(token.ID)
	audit.Command = fmt.Sprintf("[registration token created] fingerprint %s, expires %s", fingerprint, expires)
	audit.Metadata = map[string]string{
		model.AuditEvent:    model.EventRegistrationTokenCreated,
		"token_fingerprint": fingerprint,
		"expires_at":        expires,
	}
	if aliasPrefix != nil && *aliasPrefix != "" {
		audit.Metadata["alias"] = model.AuditText(*aliasPrefix)
	}
	if nodeGroupID != nil && *nodeGroupID != "" {
		audit.Metadata["node_group_id"] = *nodeGroupID
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(token).Error; err != nil {
			return err
		}
		return createAuditLog(tx, audit)
	})
	if err != nil {
		return nil, err
	}
	return token, nil
}

// GetRegistrationToken returns a token by ID if it exists and hasn't expired.
// The token is its own primary key, so unlike a node secret it has to be looked
// up by value; it travels as a bound parameter, which newLogger keeps out of the
// logs.
func GetRegistrationToken(tokenID string) (*model.RegistrationToken, error) {
	var token model.RegistrationToken
	if err := DB.Where("id = ? AND expires_at > ?", tokenID, time.Now()).First(&token).Error; err != nil {
		return nil, err
	}
	// The database compares under its collation; insist on the exact bytes.
	if !SecretsEqual(token.ID, tokenID) {
		return nil, gorm.ErrRecordNotFound
	}
	return &token, nil
}

// --- Nodes ---

// CreateNodeFromRegistration creates a new Node when an agent registers.
// geo carries optional country/city/ASN resolved from reg.IP; pass a zero
// geoip.Result if lookup was skipped or failed.
//
// This is where a node gets its first secret, so it is audited: the entry, which
// says where the agent called from, commits with the node or not at all. token
// is the registration token that let the agent in.
func CreateNodeFromRegistration(reg model.AgentRegisterPayload, token *model.RegistrationToken, agentSecret string, geo geoip.Result, audit *model.AuditLog) (*model.Node, error) {
	node := &model.Node{
		ID:            uuid.New().String(),
		Name:          reg.Hostname,
		Alias:         token.AliasPrefix,
		IP:            reg.IP,
		CountryCode:   geo.CountryCode,
		City:          geo.City,
		ASN:           geo.ASN,
		OS:            reg.OS,
		Kernel:        reg.Kernel,
		AgentVersion:  reg.AgentVersion,
		CPUCores:      reg.CPUCores,
		MemoryTotalMB: reg.MemoryTotalMB,
		DiskTotalGB:   reg.DiskTotalGB,
		Status:        "online",
		AgentSecret:   agentSecret,
	}
	name, fingerprint := model.AuditText(node.Name), model.Fingerprint(token.ID)
	audit.Command = fmt.Sprintf("[node secret created] node %s %q, registration token %s", node.ID, name, fingerprint)
	// The node is named in the metadata and not in NodeID: like every new
	// credential, this is for admins only.
	audit.Metadata = map[string]string{
		model.AuditEvent:    model.EventNodeSecretCreated,
		"node_id":           node.ID,
		"node_name":         name,
		"token_fingerprint": fingerprint,
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(node).Error; err != nil {
			return err
		}
		return createAuditLog(tx, audit)
	})
	if err != nil {
		return nil, err
	}
	return node, nil
}

// ListNodesMissingGeo returns nodes that have an IP but no GeoIP data yet.
// Used to backfill region/ASN once the geoip service has data available.
func ListNodesMissingGeo() ([]model.Node, error) {
	var nodes []model.Node
	err := DB.Where("ip <> '' AND country_code = ''").Find(&nodes).Error
	return nodes, err
}

// ListNodes returns paginated nodes with optional status filter, unscoped by
// permissions. Callers that serve a specific user must use ListNodesScoped.
func ListNodes(page, pageSize int, status string) ([]model.Node, int64, error) {
	return ListNodesScoped(page, pageSize, status, nil, true)
}

// ListNodesScoped pages over only the nodes the caller may see. Restricting in
// SQL rather than after the fact keeps the page size meaningful: a user with
// three visible nodes gets one page of three, not twenty pages that are mostly
// filtered away.
//
// unrestricted skips the id filter entirely (admins, and grants on "all").
func ListNodesScoped(page, pageSize int, status string, visibleIDs []string, unrestricted bool) ([]model.Node, int64, error) {
	scope := func(q *gorm.DB) *gorm.DB {
		if status != "" {
			q = q.Where("status = ?", status)
		}
		if !unrestricted {
			q = q.Where("id IN ?", visibleIDs)
		}
		return q
	}

	var total int64
	if err := scope(DB.Model(&model.Node{})).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var nodes []model.Node
	offset := (page - 1) * pageSize
	// id breaks ties. Bulk-registered nodes can share a created_at down to the
	// microsecond, and Postgres is free to return tied rows in any order — which
	// it does, because heartbeats keep rewriting these rows and moving them
	// around the heap. Without the tiebreaker the list reshuffles between
	// requests and pagination can drop or repeat a node across pages.
	err := scope(DB.Model(&model.Node{})).
		Order("created_at DESC, id ASC").Offset(offset).Limit(pageSize).Find(&nodes).Error
	return nodes, total, err
}

// ListExternalNodesScoped preserves the v1 array contract without truncating
// fleets. Exact optional filters apply in SQL, inside the permission scope.
func ListExternalNodesScoped(name, ip string, visibleIDs []string, unrestricted bool) ([]model.Node, error) {
	q := DB.Model(&model.Node{})
	if !unrestricted {
		q = q.Where("id IN ?", visibleIDs)
	}
	if name != "" {
		q = q.Where("LOWER(name) = LOWER(?) OR LOWER(alias) = LOWER(?)", name, name)
	}
	if ip != "" {
		q = q.Where("ip = ?", ip)
	}
	var nodes []model.Node
	err := q.Order("created_at DESC, id ASC").Find(&nodes).Error
	return nodes, err
}

// GetNodeByID returns a single node by ID.
func GetNodeByID(id string) (*model.Node, error) {
	var node model.Node
	if err := DB.First(&node, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &node, nil
}

// UpdateNode updates node fields.
func UpdateNode(id string, updates map[string]any) error {
	return DB.Model(&model.Node{}).Where("id = ?", id).Updates(updates).Error
}

// DeleteNode deletes a node by ID, along with its group memberships and the
// grants naming it. Leaving those behind would let a recycled node id inherit
// the permissions of the machine that previously held it. The audit entry, for
// which audit says who asked and from where, commits with that or not at all.
func DeleteNode(id string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var n model.Node
		if err := tx.First(&n, "id = ?", id).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodeGroupMember{}).Error; err != nil {
			return err
		}
		if err := tx.Where("object_type = ? AND object_id = ?", model.ObjectNode, id).
			Delete(&model.Grant{}).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", id).Delete(&model.Node{}).Error; err != nil {
			return err
		}
		audit.NodeID, audit.NodeName = n.ID, n.Name
		audit.Describe(model.EventNodeDeleted, fmt.Sprintf("[node deleted] %q", model.AuditText(n.Name)), nil)
		return createAuditLog(tx, audit)
	})
}

// UpdateHeartbeat updates the node's last heartbeat time and status.
func UpdateHeartbeat(id string) error {
	now := time.Now()
	return DB.Model(&model.Node{}).Where("id = ?", id).Updates(map[string]any{
		"last_heartbeat": &now,
		"status":         "online",
	}).Error
}

// SetNodeStatus updates a node's status.
func SetNodeStatus(id string, status string) error {
	return DB.Model(&model.Node{}).Where("id = ?", id).Update("status", status).Error
}

// MarkOffline flips a node online→offline using a conditional UPDATE and
// reports whether a real transition happened (RowsAffected==1). This makes the
// offline notification fire exactly once even when both the WS-disconnect
// handler and the background monitor race to mark the same node — and it's
// safe across multiple server instances (the DB row lock arbitrates).
func MarkOffline(id string) (changed bool, err error) {
	res := DB.Model(&model.Node{}).
		Where("id = ? AND status = ?", id, "online").
		Update("status", "offline")
	return res.RowsAffected == 1, res.Error
}

// MarkOnline flips a node offline→online (and refreshes last_heartbeat),
// reporting whether a real transition happened. Used to drive recovery
// notifications. Returns false when the node was already online (the common
// per-heartbeat case), so callers only notify on the actual recovery edge.
func MarkOnline(id string) (changed bool, err error) {
	now := time.Now()
	res := DB.Model(&model.Node{}).
		Where("id = ? AND status = ?", id, "offline").
		Updates(map[string]any{"status": "online", "last_heartbeat": &now})
	return res.RowsAffected == 1, res.Error
}

// ListStaleOnlineNodes returns nodes still marked online whose last heartbeat
// (or, if it never sent one, its creation time) is older than threshold. The
// background monitor uses this to catch agents that vanished without a clean
// WebSocket close (kill -9, network partition, host crash).
func ListStaleOnlineNodes(threshold time.Duration) ([]model.Node, error) {
	cutoff := time.Now().Add(-threshold)
	var nodes []model.Node
	err := DB.Where("status = ? AND COALESCE(last_heartbeat, created_at) < ?", "online", cutoff).
		Find(&nodes).Error
	return nodes, err
}

// ListMetricsNodesScoped returns metadata for all visible nodes without the
// interactive API's page limit. Metrics must not silently omit nodes after 200.
func ListMetricsNodesScoped(visibleIDs []string, unrestricted bool) ([]model.Node, error) {
	var nodes []model.Node
	q := DB.Model(&model.Node{}).Select("id", "name", "alias", "ip")
	if !unrestricted {
		if len(visibleIDs) == 0 {
			return nodes, nil
		}
		q = q.Where("id IN ?", visibleIDs)
	}
	err := q.Order("id ASC").Find(&nodes).Error
	return nodes, err
}
