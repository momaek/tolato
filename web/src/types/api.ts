// ============================================================================
// REST API Request/Response Types — Frontend (Vue 3 + TypeScript)
// ============================================================================

// --- Common ---

export interface PaginationQuery {
  page?: number        // 1-based, default 1
  page_size?: number   // default 20, max 100
}

export interface PaginatedResponse<T> {
  items: T[]
  total: number
  page: number
  page_size: number
  total_pages: number
}

export interface ErrorResponse {
  error: string
  message: string
}

// --- Auth ---

export interface LoginRequest {
  username: string
  password: string
}

export interface TOTPEnrollment {
  secret: string // base32
  otpauth_uri: string
}

export interface LoginChallenge {
  status: 'totp_required' | 'totp_enrollment_required'
  challenge_token: string
  expires_at: string // ISO 8601
  enrollment?: TOTPEnrollment
}

export interface SecondStepRequest {
  challenge_token: string
  code: string
}

export interface TOTPReauthRequest {
  password?: string // single sign-on accounts have none
  code: string
}

export interface TOTPStatus {
  enabled: boolean
  recovery_codes_remaining: number
}

export interface LoginResponse {
  token: string
  expires_at: string // ISO 8601
  user: UserItem
  /** Only right after enrolling an authenticator, and never again. */
  recovery_codes?: string[]
}

// --- Users ---

export type UserRole = 'admin' | 'member'
export type UserStatus = 'active' | 'disabled'
export type AuthSource = 'local' | 'oidc'

export interface UserItem {
  id: string
  username: string
  display_name: string
  email?: string
  role: UserRole
  status: UserStatus
  auth_source: AuthSource
  last_login_at?: string
  created_at: string
  totp_enabled?: boolean // user list only
}

export interface OIDCGroupMapping {
  idp_group: string
  user_group_id: string
}

export interface OIDCSettings {
  enabled: boolean
  issuer: string
  client_id: string
  client_secret: string // masked on GET; leave the mask to keep the stored value
  scopes?: string[]
  admin_emails?: string[]
  allow_signup: boolean
  group_claim?: string
  group_mappings?: OIDCGroupMapping[]
}

export interface OIDCSettingsResponse extends OIDCSettings {
  redirect_url: string // read-only; register this with the identity provider
}

export interface VerifyOIDCResponse {
  success: boolean
  issuer?: string
  authorization_endpoint?: string
  error?: string
}

export interface OIDCStatusResponse {
  enabled: boolean
}

// --- Groups and grants ---

export type NodeLevel = 'viewer' | 'operator' | 'manager'
export type SubjectType = 'user' | 'user_group'
export type ObjectType = 'node' | 'node_group' | 'all'

export interface GroupItem {
  id: string
  name: string
  description?: string
  member_ids: string[]
  created_at: string
}

export interface GroupRequest {
  name?: string
  description?: string
  member_ids?: string[]
}

export interface GrantItem {
  id: string
  subject_type: SubjectType
  subject_id: string
  subject_name: string
  object_type: ObjectType
  object_id?: string
  object_name: string
  level: NodeLevel
  created_at: string
}

export interface CreateGrantRequest {
  subject_type: SubjectType
  subject_id: string
  object_type: ObjectType
  object_id?: string
  /** Several objects of object_type in one call; empty when object_type is "all". */
  object_ids?: string[]
  level: NodeLevel
}

export interface NodeAccessItem {
  node_id: string
  node_name: string
  level: NodeLevel
}

export interface UserAccessResponse {
  via_admin_role: boolean
  items: NodeAccessItem[]
}

export interface UserAccessItem {
  user_id: string
  username: string
  level: NodeLevel
  via_admin_role: boolean
}

export interface CreateUserRequest {
  username: string
  password: string
  display_name?: string
  email?: string
  role?: UserRole
}

export interface UpdateUserRequest {
  display_name?: string
  email?: string
  role?: UserRole
  status?: UserStatus
  password?: string
}

export interface ChangePasswordRequest {
  current_password: string
  new_password: string
  /** Authenticator or recovery code; required if the user has an authenticator. */
  totp_code?: string
}

// ============================================================================
// Conversations
// ============================================================================

export interface CreateConversationRequest {
  title?: string
  model?: string
  default_node_id?: string
}

export interface ConversationSummary {
  id: string
  title: string
  model: string
  created_at: string
  updated_at: string
}

export interface ConversationDetail {
  id: string
  title: string
  model: string
  default_node_id?: string
  messages: MessageItem[]
  created_at: string
  updated_at: string
}

export interface MessageItem {
  id: string
  role: 'user' | 'assistant' | 'tool'
  content?: string
  reasoning?: string
  tool_calls?: ToolCallItem[]
  tool_call_id?: string
  created_at: string
  /**
   * Streaming-only: chronological interleaving of content chunks and tool calls.
   * When present, the renderer uses this in preference to `content` + `tool_calls`
   * (which lose ordering when a turn spans multiple LLM rounds).
   */
  segments?: MessageSegment[]
}

export type MessageSegment =
  | { type: 'thinking'; text: string }
  | { type: 'content'; text: string }
  | { type: 'tool_call'; toolCall: ToolCallItem }

export interface ToolCallItem {
  id: string
  tool: 'list_nodes' | 'get_node_info' | 'edit_node_info' | 'execute_command' | 'update_agent'
  args: Record<string, unknown>
  result?: ToolResultItem
}

export interface ToolResultItem {
  exit_code?: number
  stdout?: string
  stderr?: string
  duration_ms?: number
  data?: unknown // for non-command tool results
  /**
   * History GET only: when true, stdout/stderr hold a head preview and the full
   * output must be fetched via getToolCallOutput. Live (WebSocket) results carry
   * the full output inline and never set this.
   */
  truncated?: boolean
  stdout_lines?: number // full line count (for "view all N lines")
  stderr_lines?: number
}

export interface ToolCallOutputResponse {
  stdout?: string
  stderr?: string
}

export interface UpdateConversationRequest {
  title?: string
  model?: string
  default_node_id?: string
}

// ============================================================================
// Nodes
// ============================================================================

export interface CreateNodeRequest {
  node_group_id?: string // enrol nodes registered with this token into a group
  alias?: string
}

export interface CreateNodeResponse {
  id: string
  token: string
  install_cmd: string
  token_expiry: string
}

export interface NodeListItem {
  id: string
  name: string
  alias?: string
  ip: string
  country_code?: string  // ISO 3166-1 alpha-2 (e.g. "JP")
  city?: string          // English city name
  asn?: string           // autonomous system org name
  status: 'online' | 'offline'
  os: string
  cpu_cores?: number
  memory_total_mb?: number
  disk_total_gb?: number
  cpu?: number
  memory?: number
  disk?: number
  extra?: NodeExtra
  last_heartbeat?: string
  groups?: string[]     // node group names
  my_level?: NodeLevel  // caller's effective level; absent means no access
}

// NodeExtra is a free-form bag of metadata. Conventional keys are surfaced as
// optional typed fields, but any key is allowed (the AI assistant may add more).
export interface NodeExtra {
  provider?: string
  plan?: string
  expires_at?: string         // ISO date (YYYY-MM-DD or RFC3339)
  monthly_cost?: number
  currency?: string
  billing_cycle?: string      // e.g. "monthly", "yearly"
  renewal_url?: string
  account_email?: string
  notes?: string
  [key: string]: unknown
}

export interface NodeDetail {
  id: string
  name: string
  alias?: string
  ip: string
  country_code?: string
  city?: string
  asn?: string
  os: string
  kernel: string
  agent_version: string
  cpu_cores: number
  memory_total_mb: number
  disk_total_gb: number
  status: 'online' | 'offline'
  extra?: NodeExtra
  last_heartbeat?: string
  created_at: string
  metrics?: NodeMetrics
  groups?: string[]     // node group names
  my_level?: NodeLevel  // caller's effective level
}

export interface NodeMetrics {
  cpu: number
  memory: number
  disk: number
  uptime: number
  load_avg: [number, number, number]
}

export interface UpdateNodeRequest {
  alias?: string
  extra?: Record<string, unknown>  // partial-merged on the server
}

export interface NodeCommandItem {
  id: number
  command: string
  exit_code?: number
  duration_ms?: number
  created_at: string
}

// ============================================================================
// Settings
// ============================================================================

export interface LLMSettings {
  api_base_url: string
  api_key: string          // masked on GET: "sk-****abcd"
  default_model: string
  max_rounds: number
  temperature: number
  interleaved_thinking: boolean
}

export interface VerifyLLMResponse {
  success: boolean
  models?: string[]
  error?: string
}

export interface SecuritySettings {
  confirm_enabled: boolean
  sensitive_keywords: string[]
  command_blacklist: string[]
}

export interface AgentSettings {
  heartbeat_interval: number
  command_timeout: number
}

export interface ChatSettings {
  context_rounds: number
  output_truncate_lines: number
  custom_system_prompt?: string
}

export interface WebFetchSettings {
  mode: 'jina' | 'local'
  jina_api_key: string         // masked on GET: "jina_****abcd"
  timeout_sec: number
  max_kb: number
}

export interface VerifyWebFetchResponse {
  success: boolean
  error?: string
  sample?: string
}

// --- Notifications ---

export interface NotifyJSONMatch {
  json_path: string
  values?: unknown[]
}

export interface NotifyHTTPRequest {
  method?: string
  url: string
  headers?: Record<string, string>
  body?: string
}

export interface NotifyTokenExtract {
  token_path: string
  expires_path?: string
  ttl_fallback_seconds?: number
}

export interface NotifyTokenSource {
  name: string
  request: NotifyHTTPRequest
  params?: Record<string, string>
  extract: NotifyTokenExtract
  invalidate_on?: NotifyJSONMatch
}

export interface NotifyWebhookSpec {
  method?: string
  url?: string
  headers?: Record<string, string>
  body_template?: string
  success_check?: NotifyJSONMatch
}

export interface NotifyChannel {
  name: string
  enabled: boolean
  preset: string
  token_source?: string
  params?: Record<string, string>
  webhook?: NotifyWebhookSpec
}

export interface NotifySettings {
  offline_threshold_seconds: number
  recover_notify: boolean
  startup_grace_seconds: number
  token_sources: NotifyTokenSource[]
  channels: NotifyChannel[]
}

export interface NotifyPreset {
  preset: string
  label: string
  params: string[]
  token_source?: NotifyTokenSource
  source_params?: string[]
}

// ============================================================================
// Audit Logs
// ============================================================================

export interface AuditLogQuery extends PaginationQuery {
  id?: number
  node_id?: string
  keyword?: string
  from?: string  // RFC3339
  to?: string    // RFC3339
  metadata?: Record<string, string> // sent as metadata.<key>=<value>, all must match
}

export interface OutputDigest {
  bytes: number
  sha256: string // hex
}

export interface AuditLogItem {
  id: number
  node_id: string
  node_name: string
  actor?: string // username that ran it
  command: string
  exit_code?: number
  stdout?: string
  stderr?: string
  // The caller kept stdout/stderr out of the log; only these are left of them.
  output_redacted: boolean
  stdout_digest?: OutputDigest
  stderr_digest?: OutputDigest
  // command, stdout or stderr holds only its beginning; query by id for the rest.
  truncated?: boolean
  duration_ms?: number
  confirmed: boolean
  source: 'webui' | 'terminal' | 'terminal/file_op' | 'api' | 'cli' | 'server-cli' | 'agent'
  source_ip: string // empty if not known
  // Tags the API caller attached to the call. On a row without a node_id it is
  // the server's own description of an account event: event, method, result, ...
  metadata?: Record<string, string>
  created_at: string
}

// ============================================================================
// External API (v1)
// ============================================================================

export interface ExecuteCommandRequest {
  command: string
  timeout?: number
  confirm?: boolean
  stream?: boolean
  metadata?: Record<string, string>
  redact_output?: boolean // audit row keeps only length + sha256 of the output
}

export interface ExecuteCommandResponse {
  id: number | null // the audit row; null if it could not be written
  node_id: string
  command: string
  exit_code: number
  stdout: string
  stderr: string
  duration_ms: number
}

export interface SensitiveOperationError {
  error: 'sensitive_operation'
  message: string
  matched_rule: string
}

// ============================================================================
// API Key Management
// ============================================================================

export type APIKeyPermission = 'readonly' | 'writable'

export interface CreateAPIKeyRequest {
  name: string
  permission: APIKeyPermission
  expires_in_days: number // 1 to 365
}

export interface CreateAPIKeyResponse {
  id: string
  name: string
  key: string            // full key, only shown once
  key_prefix: string
  permission: APIKeyPermission
  expires_at: string
}

export interface APIKeyListItem {
  id: string
  name: string
  owner_username?: string // present for admins, who see every user's keys
  key_prefix: string
  permission: APIKeyPermission
  status: 'active' | 'expired' | 'revoked'
  expires_at?: string // absent on keys from before keys had to expire
  last_used_at?: string
  created_at: string
}

// ============================================================================
// NodeProbe
// ============================================================================

export interface ProbeNodeItem {
  id: string
  name: string
  role?: 'entry' | 'relay' | 'landing'
  status: 'online' | 'offline'
  canvas_x?: number
  canvas_y?: number
  last_seen?: string
}

export interface UpdateProbeNodeRequest {
  role?: 'entry' | 'relay' | 'landing'
  canvas_x?: number
  canvas_y?: number
}

export interface CreateProbeLinkRequest {
  source_id: string
  target_id: string
}

export type ProbeLinkStatus = 'normal' | 'warning' | 'alert' | 'no_data'

export interface ProbeLinkItem {
  id: string
  source_id: string
  source_name: string
  target_id: string
  target_name: string
  status: ProbeLinkStatus
  latest?: ProbeMetricSnapshot
}

export interface ProbeMetricSnapshot {
  latency_avg?: number
  packet_loss?: number
  tcp_connect_time?: number
  bandwidth_mbps?: number
  timestamp: string
}

export interface ProbeMetricQuery {
  from?: string  // RFC3339
  to?: string    // RFC3339
}

export interface ProbeMetricItem {
  timestamp: string
  latency_min?: number
  latency_avg?: number
  latency_max?: number
  packet_loss?: number
  tcp_connect_time?: number
  bandwidth_mbps?: number
}

export interface ProbeAlertQuery extends PaginationQuery {
  link_id?: string
  type?: ProbeAlertType
  status?: 'all' | 'unresolved' | 'resolved'
}

export type ProbeAlertType = 'latency' | 'packet_loss' | 'tcp' | 'bandwidth' | 'offline'

export interface ProbeAlertItem {
  id: number
  link_id: string
  link_name: string
  type: ProbeAlertType
  message: string
  status: 'unresolved' | 'resolved'
  duration?: string
  triggered_at: string
  resolved_at?: string
}

// --- CLI login (loopback + PKCE) ---

export interface CLIAuthorizeRequest {
  redirect_uri: string
  code_challenge: string
  label?: string
  permission?: 'readonly' | 'writable'
  expires_in_days: number // 1 to 365
}

export interface CLIAuthorizeResponse {
  /** One-time, one-minute code. Exchanged by the CLI for the actual key. */
  code: string
}
