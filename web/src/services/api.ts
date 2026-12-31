import axios from 'axios'
import type {
  LoginRequest,
  LoginChallenge,
  LoginResponse,
  SecondStepRequest,
  TOTPReauthRequest,
  TOTPStatus,
  ConversationSummary,
  ConversationDetail,
  CreateConversationRequest,
  UpdateConversationRequest,
  NodeListItem,
  NodeDetail,
  CreateNodeRequest,
  CreateNodeResponse,
  UpdateNodeRequest,
  LLMSettings,
  VerifyLLMResponse,
  SecuritySettings,
  AgentSettings,
  ChatSettings,
  WebFetchSettings,
  VerifyWebFetchResponse,
  NotifySettings,
  NotifyPreset,
  AuditLogQuery,
  AuditLogItem,
  PaginatedResponse,
  PaginationQuery,
  NodeCommandItem,
  ToolCallOutputResponse,
  UserItem,
  CreateUserRequest,
  UpdateUserRequest,
  ChangePasswordRequest,
  APIKeyListItem,
  CreateAPIKeyRequest,
  CreateAPIKeyResponse,
  CLIAuthorizeRequest,
  CLIAuthorizeResponse,
  OIDCSettings,
  OIDCSettingsResponse,
  OIDCStatusResponse,
  VerifyOIDCResponse,
  GroupItem,
  GroupRequest,
  GrantItem,
  CreateGrantRequest,
  UserAccessResponse,
  UserAccessItem,
} from '@/types/api'

const api = axios.create({
  baseURL: '/api',
  timeout: 30000,
  headers: {
    'Content-Type': 'application/json',
  },
})

// Request interceptor: attach JWT
api.interceptors.request.use((config) => {
  const token = localStorage.getItem('token')
  if (token) {
    config.headers.Authorization = `Bearer ${token}`
  }
  return config
})

// Response interceptor: a 401 for the session we hold means it has ended. A 401
// without one (wrong password on the login page), or for a token that has been
// replaced meanwhile, says nothing about the current session.
api.interceptors.response.use(
  (response) => response,
  (error) => {
    const token = localStorage.getItem('token')
    const headers = error.config?.headers
    const sent = headers?.get?.('Authorization') ?? headers?.Authorization
    if (error.response?.status === 401 && token && sent === `Bearer ${token}`) {
      localStorage.removeItem('token')
      localStorage.removeItem('user')
      // A full navigation, as in the store's logout(): it also drops the copy
      // of the token in memory, with which the router would bounce us off the
      // login page again.
      const { pathname, search } = window.location
      if (pathname !== '/login') {
        window.location.assign(`/login?redirect=${encodeURIComponent(pathname + search)}`)
      }
    }
    return Promise.reject(error)
  }
)

// --- Auth ---

/** A correct password only earns a challenge for the second step. */
export async function login(data: LoginRequest): Promise<LoginChallenge> {
  const res = await api.post<LoginChallenge>('/auth/login', data)
  return res.data
}

/** Second step with an authenticator code or a recovery code. */
export async function verifyTOTP(data: SecondStepRequest): Promise<LoginResponse> {
  const res = await api.post<LoginResponse>('/auth/totp/verify', data)
  return res.data
}

/** Second step that activates the secret from the challenge's enrollment. */
export async function enrollTOTP(data: SecondStepRequest): Promise<LoginResponse> {
  const res = await api.post<LoginResponse>('/auth/totp/enroll', data)
  return res.data
}

export async function getTOTPStatus(): Promise<TOTPStatus> {
  const res = await api.get<TOTPStatus>('/auth/totp')
  return res.data
}

/** Starts moving to a new authenticator; finish with enrollTOTP. */
export async function rebindTOTP(data: TOTPReauthRequest): Promise<LoginChallenge> {
  const res = await api.post<LoginChallenge>('/auth/totp/rebind', data)
  return res.data
}

export async function regenerateRecoveryCodes(data: TOTPReauthRequest): Promise<string[]> {
  const res = await api.post<{ recovery_codes: string[] }>('/auth/totp/recovery-codes', data)
  return res.data.recovery_codes
}

export async function getCurrentUser(): Promise<UserItem> {
  const res = await api.get<UserItem>('/auth/me')
  return res.data
}

/** Ends every session of the user, this one included, and returns a new one. */
export async function changeOwnPassword(data: ChangePasswordRequest): Promise<LoginResponse> {
  const res = await api.put<LoginResponse>('/auth/password', data)
  return res.data
}

// --- Single sign-on ---

/** Unauthenticated: drives the SSO button on the login page. */
export async function getOIDCStatus(): Promise<OIDCStatusResponse> {
  const res = await api.get<OIDCStatusResponse>('/auth/oidc/status')
  return res.data
}

/**
 * Back from the identity provider: picks up the challenge for the second step.
 * What proves the sign-on is an HttpOnly cookie, and it works once.
 */
export async function takeOIDCChallenge(): Promise<LoginChallenge> {
  const res = await api.post<LoginChallenge>('/auth/oidc/challenge')
  return res.data
}

export async function getOIDCSettings(): Promise<OIDCSettingsResponse> {
  const res = await api.get<OIDCSettingsResponse>('/settings/oidc')
  return res.data
}

export async function updateOIDCSettings(data: OIDCSettings): Promise<void> {
  await api.put('/settings/oidc', data)
}

export async function verifyOIDC(data: OIDCSettings): Promise<VerifyOIDCResponse> {
  const res = await api.post<VerifyOIDCResponse>('/settings/oidc/verify', data)
  return res.data
}

// --- Groups and grants (admin only) ---

export async function getUserGroups(): Promise<GroupItem[]> {
  const res = await api.get<{ items: GroupItem[] }>('/user-groups')
  return res.data.items ?? []
}

export async function createUserGroup(data: GroupRequest): Promise<GroupItem> {
  const res = await api.post<GroupItem>('/user-groups', data)
  return res.data
}

export async function updateUserGroup(id: string, data: GroupRequest): Promise<void> {
  await api.put(`/user-groups/${id}`, data)
}

export async function deleteUserGroup(id: string): Promise<void> {
  await api.delete(`/user-groups/${id}`)
}

export async function getNodeGroups(): Promise<GroupItem[]> {
  const res = await api.get<{ items: GroupItem[] }>('/node-groups')
  return res.data.items ?? []
}

export async function createNodeGroup(data: GroupRequest): Promise<GroupItem> {
  const res = await api.post<GroupItem>('/node-groups', data)
  return res.data
}

export async function updateNodeGroup(id: string, data: GroupRequest): Promise<void> {
  await api.put(`/node-groups/${id}`, data)
}

export async function deleteNodeGroup(id: string): Promise<void> {
  await api.delete(`/node-groups/${id}`)
}

export async function getGrants(): Promise<GrantItem[]> {
  const res = await api.get<{ items: GrantItem[] }>('/grants')
  return res.data.items ?? []
}

export async function createGrant(data: CreateGrantRequest): Promise<void> {
  await api.post('/grants', data)
}

export async function deleteGrant(id: string): Promise<void> {
  await api.delete(`/grants/${id}`)
}

/** What one user can reach, with grants resolved. Admin only. */
export async function getUserAccess(id: string): Promise<UserAccessResponse> {
  const res = await api.get<UserAccessResponse>(`/users/${id}/access`)
  return res.data
}

/** Who can reach one node, with grants resolved. Admin only. */
export async function getNodeAccess(id: string): Promise<UserAccessItem[]> {
  const res = await api.get<{ items: UserAccessItem[] }>(`/nodes/${id}/access`)
  return res.data.items ?? []
}

// --- User management (admin only) ---

export async function getUsers(): Promise<UserItem[]> {
  const res = await api.get<{ items: UserItem[] }>('/users')
  return res.data.items ?? []
}

export async function createUser(data: CreateUserRequest): Promise<UserItem> {
  const res = await api.post<UserItem>('/users', data)
  return res.data
}

export async function updateUser(id: string, data: UpdateUserRequest): Promise<UserItem> {
  const res = await api.put<UserItem>(`/users/${id}`, data)
  return res.data
}

export async function deleteUser(id: string): Promise<void> {
  await api.delete(`/users/${id}`)
}

/** For a user who lost their authenticator: they enroll a new one next login. */
export async function resetUserTOTP(id: string): Promise<void> {
  await api.post(`/users/${id}/reset-totp`)
}

export interface VersionInfo {
  current: string
  latest: string
  has_update: boolean
  release_url: string
  self_node?: string
}

export async function getVersionInfo(): Promise<VersionInfo> {
  const res = await api.get<VersionInfo>('/version')
  return res.data
}

// --- Onboarding ---

// What the home checklist needs beyond the node list: whether this user has
// finished a `tolato auth login`, and whether web chat can run at all.
export interface OnboardingStatus {
  cli_connected: boolean
  llm_configured: boolean
}

export async function getOnboarding(): Promise<OnboardingStatus> {
  const res = await api.get<OnboardingStatus>('/onboarding')
  return res.data
}

// --- Conversations ---

export async function getConversations(): Promise<ConversationSummary[]> {
  const res = await api.get<PaginatedResponse<ConversationSummary>>('/conversations')
  return res.data.items ?? []
}

export async function getConversation(id: string): Promise<ConversationDetail> {
  const res = await api.get<ConversationDetail>(`/conversations/${id}`)
  return res.data
}

export async function createConversation(data: CreateConversationRequest): Promise<ConversationSummary> {
  const res = await api.post<ConversationSummary>('/conversations', data)
  return res.data
}

export async function updateConversation(id: string, data: UpdateConversationRequest): Promise<void> {
  await api.put(`/conversations/${id}`, data)
}

export async function deleteConversation(id: string): Promise<void> {
  await api.delete(`/conversations/${id}`)
}

export async function deleteMessage(conversationId: string, messageId: string): Promise<void> {
  await api.delete(`/conversations/${conversationId}/messages/${messageId}`)
}

// Fetch the full, untruncated stdout/stderr for one tool call. Used by
// ToolCallCard when the conversation payload only delivered a head preview.
export async function getToolCallOutput(
  conversationId: string,
  toolCallId: string
): Promise<ToolCallOutputResponse> {
  const res = await api.get<ToolCallOutputResponse>(
    `/conversations/${conversationId}/tool-calls/${toolCallId}/output`
  )
  return res.data
}

// --- Nodes ---

// Server caps page_size at 100 (anything larger falls back to 20).
const NODES_PAGE_SIZE = 100

// Returns every node the caller can see. /nodes is paginated, but callers
// (node page search/filters, chat node picker, audit-log filter, onboarding)
// all need the full list, so walk every page and merge.
export async function getNodes(): Promise<NodeListItem[]> {
  const all: NodeListItem[] = []
  for (let page = 1; ; page++) {
    const res = await api.get<PaginatedResponse<NodeListItem>>('/nodes', {
      params: { page, page_size: NODES_PAGE_SIZE },
    })
    const items = res.data.items ?? []
    all.push(...items)
    if (items.length === 0 || page >= (res.data.total_pages ?? 0)) break
  }
  return all
}

export async function getNode(id: string): Promise<NodeDetail> {
  const res = await api.get<NodeDetail>(`/nodes/${id}`)
  return res.data
}

export async function createNode(data: CreateNodeRequest): Promise<CreateNodeResponse> {
  const res = await api.post<CreateNodeResponse>('/nodes', data)
  return res.data
}

export async function updateNode(id: string, data: UpdateNodeRequest): Promise<void> {
  await api.put(`/nodes/${id}`, data)
}

export async function deleteNode(id: string): Promise<void> {
  await api.delete(`/nodes/${id}`)
}

export interface UpdateAgentResponse {
  message: string
  old_version: string
  new_version: string
}

export async function updateNodeAgent(id: string): Promise<UpdateAgentResponse> {
  // The agent downloads + verifies + swaps the binary then restarts, so this
  // can take a while; give it a generous client timeout.
  const res = await api.post<UpdateAgentResponse>(`/nodes/${id}/update`, null, {
    timeout: 6 * 60 * 1000,
  })
  return res.data
}

export interface RotateNodeSecretResponse {
  // "pending": the agent has not come back with the new secret yet.
  status: 'rotated' | 'pending'
  rotation_id: string
  expires_at?: string
}

export async function rotateNodeSecret(id: string): Promise<RotateNodeSecretResponse> {
  // The server waits for the agent to save the secret and reconnect with it.
  const res = await api.post<RotateNodeSecretResponse>(`/nodes/${id}/rotate-secret`, null, {
    timeout: 60 * 1000,
  })
  return res.data
}

// --- Settings ---

export async function getLLMSettings(): Promise<LLMSettings> {
  const res = await api.get<LLMSettings>('/settings/llm')
  return res.data
}

export async function updateLLMSettings(data: Partial<LLMSettings>): Promise<void> {
  await api.put('/settings/llm', data)
}

export async function verifyLLM(
  payload?: { api_base_url?: string; api_key?: string }
): Promise<VerifyLLMResponse> {
  const res = await api.post<VerifyLLMResponse>('/settings/llm/verify', payload ?? {})
  return res.data
}

export async function getLLMModels(): Promise<string[]> {
  const res = await api.get<{ models: string[] }>('/settings/llm/models')
  return res.data.models || []
}

export async function getSecuritySettings(): Promise<SecuritySettings> {
  const res = await api.get<SecuritySettings>('/settings/security')
  return res.data
}

export async function updateSecuritySettings(data: Partial<SecuritySettings>): Promise<void> {
  await api.put('/settings/security', data)
}

export async function getAgentSettings(): Promise<AgentSettings> {
  const res = await api.get<AgentSettings>('/settings/agent')
  return res.data
}

export async function updateAgentSettings(data: Partial<AgentSettings>): Promise<void> {
  await api.put('/settings/agent', data)
}

export async function getChatSettings(): Promise<ChatSettings> {
  const res = await api.get<ChatSettings>('/settings/chat')
  return res.data
}

export async function updateChatSettings(data: Partial<ChatSettings>): Promise<void> {
  await api.put('/settings/chat', data)
}

export async function getWebFetchSettings(): Promise<WebFetchSettings> {
  const res = await api.get<WebFetchSettings>('/settings/webfetch')
  return res.data
}

export async function updateWebFetchSettings(data: Partial<WebFetchSettings>): Promise<void> {
  await api.put('/settings/webfetch', data)
}

export async function verifyWebFetch(
  payload?: { mode?: string; jina_api_key?: string }
): Promise<VerifyWebFetchResponse> {
  const res = await api.post<VerifyWebFetchResponse>('/settings/webfetch/verify', payload ?? {})
  return res.data
}

export async function getNotifySettings(): Promise<NotifySettings> {
  const res = await api.get<NotifySettings>('/settings/notify')
  return res.data
}

export async function updateNotifySettings(data: NotifySettings): Promise<void> {
  await api.put('/settings/notify', data)
}

export async function getNotifyPresets(): Promise<NotifyPreset[]> {
  const res = await api.get<{ presets: NotifyPreset[] }>('/settings/notify/presets')
  return res.data.presets || []
}

export async function testNotifyChannel(name: string): Promise<void> {
  await api.post('/settings/notify/test', { name })
}

// --- Audit Logs ---

export async function getAuditLogs(query: AuditLogQuery): Promise<PaginatedResponse<AuditLogItem>> {
  const { metadata, ...rest } = query
  const params: Record<string, unknown> = { ...rest }
  for (const [k, v] of Object.entries(metadata ?? {})) params[`metadata.${k}`] = v
  const res = await api.get<PaginatedResponse<AuditLogItem>>('/audit-logs', { params })
  return res.data
}

// --- API Keys ---

export async function getAPIKeys(): Promise<APIKeyListItem[]> {
  const res = await api.get<APIKeyListItem[]>('/api-keys')
  return res.data
}

export async function createAPIKey(data: CreateAPIKeyRequest): Promise<CreateAPIKeyResponse> {
  const res = await api.post<CreateAPIKeyResponse>('/api-keys', data)
  return res.data
}

export async function deleteAPIKey(id: string): Promise<void> {
  await api.delete(`/api-keys/${id}`)
}

/**
 * Approves a `tolato auth login`, returning the one-time code the browser
 * hands back to the CLI's loopback listener. Never returns the key itself.
 */
export async function authorizeCLI(data: CLIAuthorizeRequest): Promise<CLIAuthorizeResponse> {
  const res = await api.post<CLIAuthorizeResponse>('/auth/cli/authorize', data)
  return res.data
}

// --- Node Commands ---

export async function getNodeCommands(
  nodeId: string,
  query: PaginationQuery = {}
): Promise<PaginatedResponse<NodeCommandItem>> {
  const res = await api.get<PaginatedResponse<NodeCommandItem>>(`/nodes/${nodeId}/commands`, { params: query })
  return res.data
}

export default api
