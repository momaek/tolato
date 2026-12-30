// Package model defines the database models and API contracts for tolato.
package model

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// JSONMap is a flexible key/value bag stored as Postgres jsonb. Used for
// node Extra metadata where the AI assistant (or the user) can stash free-form
// fields like provider, expires_at, monthly_cost, renewal_url, etc.
type JSONMap map[string]any

// Value implements driver.Valuer for GORM persistence.
func (m JSONMap) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	return json.Marshal(m)
}

// Scan implements sql.Scanner. Both []byte (typical jsonb) and string forms
// are accepted; NULL becomes a nil map.
func (m *JSONMap) Scan(value any) error {
	if value == nil {
		*m = nil
		return nil
	}
	var bytes []byte
	switch v := value.(type) {
	case []byte:
		bytes = v
	case string:
		bytes = []byte(v)
	default:
		return errors.New("JSONMap: unsupported scan source")
	}
	return json.Unmarshal(bytes, m)
}

// ============================================================================
// Database Models (GORM)
// ============================================================================

// --- Core: Users ---

// Role values. Only two exist by design: every finer-grained distinction is
// expressed with node grants rather than more global roles.
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// User status values.
const (
	UserStatusActive   = "active"
	UserStatusDisabled = "disabled"
)

// Auth source values. Local users authenticate with PasswordHash; oidc users
// have no local password and are matched by OIDCSubject.
const (
	AuthSourceLocal = "local"
	AuthSourceOIDC  = "oidc"
)

type User struct {
	ID           string `json:"id" gorm:"primaryKey;type:text"`
	Username     string `json:"username" gorm:"type:text;not null;uniqueIndex"`
	PasswordHash string `json:"-" gorm:"type:text"` // bcrypt; empty for OIDC users
	DisplayName  string `json:"display_name" gorm:"type:text"`
	Email        string `json:"email" gorm:"type:text"`
	Role         string `json:"role" gorm:"type:text;not null;default:'member'"`   // admin, member
	Status       string `json:"status" gorm:"type:text;not null;default:'active'"` // active, disabled
	AuthSource   string `json:"auth_source" gorm:"type:text;not null;default:'local'"`
	// OIDCSubject is the IdP's `sub` claim. The column name is pinned because
	// GORM's default naming would split the initialism into "o_id_c_subject".
	OIDCSubject *string `json:"-" gorm:"column:oidc_subject;type:text;uniqueIndex"`

	// SessionEpoch is stamped into every session token. Raising it ends all of
	// the user's sessions at once; see middleware.Claims.ValidFor.
	SessionEpoch int64 `json:"-" gorm:"not null;default:0"`

	LastLoginAt *time.Time `json:"last_login_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt   time.Time  `json:"updated_at" gorm:"autoUpdateTime"`
}

// IsAdmin reports whether the user holds the global admin role.
func (u *User) IsAdmin() bool { return u.Role == RoleAdmin }

// --- Core: Groups and grants ---

// Node permission levels, ordered least to most capable. Each level implies
// the ones before it.
const (
	// LevelViewer can see the node in listings and read its state and history.
	LevelViewer = "viewer"
	// LevelOperator can additionally run commands on it (chat, terminal, file ops).
	LevelOperator = "operator"
	// LevelManager can additionally edit, upgrade and delete it — and only ever
	// through the web UI.
	LevelManager = "manager"
)

// levelRank orders the levels for comparison. Absent from the map means "no
// access at all", which is distinct from viewer.
var levelRank = map[string]int{
	LevelViewer:   1,
	LevelOperator: 2,
	LevelManager:  3,
}

// LevelAtLeast reports whether have is sufficient for want. An unknown or empty
// level never satisfies anything.
func LevelAtLeast(have, want string) bool {
	h, ok := levelRank[have]
	if !ok {
		return false
	}
	w, ok := levelRank[want]
	if !ok {
		return false
	}
	return h >= w
}

// IsValidLevel reports whether s names a real permission level.
func IsValidLevel(s string) bool {
	_, ok := levelRank[s]
	return ok
}

// HigherLevel returns whichever of the two levels grants more. Used to fold the
// several grants that may match one (user, node) pair into an effective level.
func HigherLevel(a, b string) string {
	if levelRank[a] >= levelRank[b] {
		return a
	}
	return b
}

// Grant subject and object types.
const (
	SubjectUser      = "user"
	SubjectUserGroup = "user_group"

	ObjectNode      = "node"
	ObjectNodeGroup = "node_group"
	ObjectAll       = "all"
)

type UserGroup struct {
	ID          string    `json:"id" gorm:"primaryKey;type:text"`
	Name        string    `json:"name" gorm:"type:text;not null;uniqueIndex"`
	Description string    `json:"description" gorm:"type:text"`
	CreatedAt   time.Time `json:"created_at" gorm:"autoCreateTime"`
}

type UserGroupMember struct {
	UserGroupID string `json:"user_group_id" gorm:"primaryKey;type:text"`
	UserID      string `json:"user_id" gorm:"primaryKey;type:text;index"`
}

type NodeGroup struct {
	ID          string    `json:"id" gorm:"primaryKey;type:text"`
	Name        string    `json:"name" gorm:"type:text;not null;uniqueIndex"`
	Description string    `json:"description" gorm:"type:text"`
	CreatedAt   time.Time `json:"created_at" gorm:"autoCreateTime"`
}

type NodeGroupMember struct {
	NodeGroupID string `json:"node_group_id" gorm:"primaryKey;type:text"`
	NodeID      string `json:"node_id" gorm:"primaryKey;type:text;index"`
}

// Grant binds a subject (a user, or a group of users) to an object (a node, a
// group of nodes, or every node) at a permission level.
//
// Nodes have no owner column: who may touch a machine is expressed entirely
// through group membership and these rows, so a departing user never leaves
// orphaned machines behind.
type Grant struct {
	ID          string    `json:"id" gorm:"primaryKey;type:text"`
	SubjectType string    `json:"subject_type" gorm:"type:text;not null;uniqueIndex:idx_grant_subject_object"`
	SubjectID   string    `json:"subject_id" gorm:"type:text;not null;uniqueIndex:idx_grant_subject_object"`
	ObjectType  string    `json:"object_type" gorm:"type:text;not null;uniqueIndex:idx_grant_subject_object"`
	ObjectID    string    `json:"object_id" gorm:"type:text;not null;default:'';uniqueIndex:idx_grant_subject_object"` // empty when ObjectType is "all"
	Level       string    `json:"level" gorm:"type:text;not null"`
	CreatedBy   string    `json:"created_by" gorm:"type:text"` // granting admin, for the audit trail
	CreatedAt   time.Time `json:"created_at" gorm:"autoCreateTime"`
}

// --- Core: Conversations ---

type Conversation struct {
	ID string `json:"id" gorm:"primaryKey;type:text"`
	// UserID is the owner — conversations are private, never listed across users.
	// The empty default exists only so AutoMigrate can add the column to a table
	// that already has rows; Bootstrap immediately adopts those into the first admin.
	UserID        string    `json:"user_id" gorm:"type:text;not null;default:'';index"`
	Title         string    `json:"title" gorm:"type:text;not null;default:'新对话'"`
	Model         string    `json:"model" gorm:"type:text"` // LLM model used
	DefaultNodeID *string   `json:"default_node_id,omitempty" gorm:"type:text"`
	CreatedAt     time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt     time.Time `json:"updated_at" gorm:"autoUpdateTime"`

	Messages []Message `json:"messages,omitempty" gorm:"foreignKey:ConversationID;constraint:OnDelete:CASCADE"`
}

type Message struct {
	ID             string    `json:"id" gorm:"primaryKey;type:text"`
	ConversationID string    `json:"conversation_id" gorm:"type:text;not null;index"`
	Role           string    `json:"role" gorm:"type:text;not null"` // user, assistant
	Content        *string   `json:"content,omitempty" gorm:"type:text"`
	Reasoning      *string   `json:"reasoning,omitempty" gorm:"type:text"`    // AI thinking/reasoning content
	ToolCalls      *string   `json:"tool_calls,omitempty" gorm:"type:text"`   // JSON array of tool calls
	ToolCallID     *string   `json:"tool_call_id,omitempty" gorm:"type:text"` // for tool result messages
	Seq            int       `json:"seq" gorm:"not null"`                     // ordering within conversation
	CreatedAt      time.Time `json:"created_at" gorm:"autoCreateTime"`
}

// --- Core: Nodes ---

type Node struct {
	ID            string  `json:"id" gorm:"primaryKey;type:text"`
	Name          string  `json:"name" gorm:"type:text;not null"`   // hostname reported by agent
	Alias         *string `json:"alias,omitempty" gorm:"type:text"` // user-defined alias
	IP            string  `json:"ip" gorm:"type:text"`
	CountryCode   string  `json:"country_code" gorm:"type:text"` // ISO 3166-1 alpha-2 from GeoIP lookup
	City          string  `json:"city" gorm:"type:text"`
	ASN           string  `json:"asn" gorm:"type:text"` // org name (e.g. "DigitalOcean, LLC")
	OS            string  `json:"os" gorm:"type:text"`
	Kernel        string  `json:"kernel" gorm:"type:text"`
	AgentVersion  string  `json:"agent_version" gorm:"type:text"`
	CPUCores      int     `json:"cpu_cores" gorm:"default:0"`
	MemoryTotalMB int     `json:"memory_total_mb" gorm:"default:0"`
	DiskTotalGB   int     `json:"disk_total_gb" gorm:"default:0"`
	Status        string  `json:"status" gorm:"type:text;not null;default:'offline'"` // online, offline
	AgentSecret   string  `json:"-" gorm:"type:text"`                                 // never expose to frontend
	// A secret rotation in flight (store/node_secret.go). AgentSecret stays valid
	// until the agent has authenticated with PendingAgentSecret, which then
	// replaces it. All three are empty when nothing is in flight.
	PendingAgentSecret      string     `json:"-" gorm:"type:text"`
	SecretRotationID        string     `json:"-" gorm:"type:text"`
	SecretRotationExpiresAt *time.Time `json:"-"`

	Extra         JSONMap    `json:"extra,omitempty" gorm:"type:jsonb"` // free-form: provider, expires_at, plan, etc.
	LastHeartbeat *time.Time `json:"last_heartbeat,omitempty"`
	CreatedAt     time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt     time.Time  `json:"updated_at" gorm:"autoUpdateTime"`
}

// --- Core: Registration Tokens ---

// RegistrationToken is a reusable token for agent registration.
// One token can register multiple nodes before it expires.
type RegistrationToken struct {
	ID          string  `json:"id" gorm:"primaryKey;type:text"`          // token value itself
	AliasPrefix *string `json:"alias_prefix,omitempty" gorm:"type:text"` // optional alias prefix for nodes registered with this token
	// NodeGroupID, when set, puts every node enrolled with this token into that
	// group. This is the main way machines acquire permissions: the grants on
	// the group already exist, so a freshly installed agent is reachable by the
	// right people the moment it comes online, with no change to install scripts.
	NodeGroupID *string   `json:"node_group_id,omitempty" gorm:"type:text"`
	ExpiresAt   time.Time `json:"expires_at" gorm:"not null"`
	CreatedAt   time.Time `json:"created_at" gorm:"autoCreateTime"`
}

// --- Core: Audit Logs ---

type AuditLog struct {
	ID       uint    `json:"id" gorm:"primaryKey;autoIncrement;index:idx_audit_logs_node_time_id,priority:3"`
	NodeID   string  `json:"node_id" gorm:"type:text;not null;index;index:idx_audit_logs_node_time_id,priority:1"`
	NodeName string  `json:"node_name" gorm:"type:text"`
	UserID   string  `json:"user_id,omitempty" gorm:"type:text;index"` // acting user; for api/cli it's the key owner
	Actor    string  `json:"actor,omitempty" gorm:"type:text;index"`   // username snapshot for display; survives user deletion
	Command  string  `json:"command" gorm:"type:text;not null"`
	ExitCode *int    `json:"exit_code,omitempty"`
	Stdout   *string `json:"stdout,omitempty" gorm:"type:text"`
	Stderr   *string `json:"stderr,omitempty" gorm:"type:text"`
	// The digests replace Stdout/Stderr when the caller asked for its output
	// to stay out of the audit log (redact_output). Either being set is what
	// marks the row as redacted.
	StdoutDigest *OutputDigest `json:"stdout_digest,omitempty" gorm:"type:jsonb;serializer:json"`
	StderrDigest *OutputDigest `json:"stderr_digest,omitempty" gorm:"type:jsonb;serializer:json"`
	DurationMS   *int64        `json:"duration_ms,omitempty"`
	Confirmed    bool          `json:"confirmed" gorm:"default:false"`                   // required 2FA confirmation
	Source       string        `json:"source" gorm:"type:text;not null;default:'webui'"` // webui, terminal, api, cli
	// SourceIP is where the request came from (middleware.SourceIP). Empty on
	// rows from before it was recorded, and for server-side commands.
	SourceIP string  `json:"source_ip" gorm:"type:text;not null;default:''"`
	APIKeyID *string `json:"api_key_id,omitempty" gorm:"type:text"`
	// Metadata is whatever the API caller tagged the call with (a ticket, a
	// run id, the person it acted for). Stored verbatim and never interpreted;
	// the GIN index serves the audit page's exact-match filter. On a row
	// without a node it is ours; see AuditEvent.
	Metadata  map[string]string `json:"metadata,omitempty" gorm:"type:jsonb;serializer:json;index:idx_audit_logs_metadata,type:gin"`
	CreatedAt time.Time         `json:"created_at" gorm:"autoCreateTime;index;index:idx_audit_logs_node_time_id,priority:2"`

	// Truncated is set by listings that returned only the beginning of
	// Command, Stdout or Stderr. Not stored.
	Truncated bool `json:"truncated,omitempty" gorm:"-"`
}

// OutputDigest stands in for a stream of command output that was not kept:
// enough to prove what was returned, without a second copy of it.
type OutputDigest struct {
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"` // hex
}

// DigestOutput summarizes s for an audit row that must not hold it.
func DigestOutput(s string) *OutputDigest {
	h := sha256.New()
	writeString(h, s)
	return &OutputDigest{Bytes: len(s), SHA256: hex.EncodeToString(h.Sum(nil))}
}

// --- Core: Settings (key-value) ---

type Setting struct {
	Key       string    `json:"key" gorm:"primaryKey;type:text"`
	Value     string    `json:"value" gorm:"type:text;not null"` // JSON-encoded value
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// --- Core: External API Keys ---

// API key permission tiers. Two by design — a key is either read-only or it can
// also run commands. Neither tier can ever modify node attributes; that lives in
// the web UI alone.
const (
	APIKeyReadonly = "readonly"
	APIKeyWritable = "writable"
)

type APIKey struct {
	ID          string `json:"id" gorm:"primaryKey;type:text"`
	Name        string `json:"name" gorm:"type:text;not null"`
	OwnerUserID string `json:"owner_user_id" gorm:"type:text;not null;default:'';index"` // key acts as this user; caps its reach
	KeyHash     string `json:"-" gorm:"type:text;not null;uniqueIndex"`                  // hashed key, never expose
	KeyPrefix   string `json:"key_prefix" gorm:"type:text"`                              // first 8 chars for display
	Permission  string `json:"permission" gorm:"type:text;not null"`                     // readonly, writable
	Status      string `json:"status" gorm:"type:text;not null;default:'active'"`        // active, revoked
	// ExpiresAt is nil only on keys from before keys had to expire. Those keep
	// working; store.CreateAPIKey refuses to add more of them.
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at" gorm:"autoCreateTime"`
}

// How long a new API key may live, in days. Never is not an option.
const (
	MinAPIKeyDays = 1
	MaxAPIKeyDays = 365
)

// Expired reports whether the key's time is up. The expiry itself is already
// too late.
func (k *APIKey) Expired(now time.Time) bool {
	return k.ExpiresAt != nil && !k.ExpiresAt.After(now)
}
