import type { APIKeyListItem } from '@/types/api'

/** Lifetimes offered for a new API key. The server takes any 1 to 365 days. */
export const API_KEY_DAYS = [7, 30, 90, 180, 365] as const
export const DEFAULT_API_KEY_DAYS = 90

const EXPIRING_SOON_MS = 7 * 24 * 60 * 60 * 1000

export type APIKeyState = 'active' | 'expiring' | 'expired' | 'revoked'

/** The key's status, with a warning state for its last week. */
export function apiKeyState(key: APIKeyListItem): APIKeyState {
  if (key.status !== 'active' || !key.expires_at) return key.status
  return new Date(key.expires_at).getTime() - Date.now() < EXPIRING_SOON_MS ? 'expiring' : 'active'
}

/** A working key from before keys had to expire. */
export function isUnlimitedKey(key: APIKeyListItem): boolean {
  return key.status === 'active' && !key.expires_at
}
