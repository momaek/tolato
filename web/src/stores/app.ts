import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { getCurrentUser } from '@/services/api'
import { wsService } from '@/services/ws'
import type { LoginResponse, UserItem } from '@/types/api'

const USER_KEY = 'user'

function loadStoredUser(): UserItem | null {
  const raw = localStorage.getItem(USER_KEY)
  if (!raw) return null
  try {
    return JSON.parse(raw) as UserItem
  } catch {
    localStorage.removeItem(USER_KEY)
    return null
  }
}

export const useAppStore = defineStore('app', () => {
  const token = ref<string | null>(localStorage.getItem('token'))
  // Cached so a page reload renders the right navigation immediately instead of
  // flashing the member view while /auth/me is in flight. The server re-checks
  // the role on every request, so a stale copy here can't grant anything.
  const user = ref<UserItem | null>(loadStoredUser())

  const isAuthenticated = computed(() => !!token.value)
  const isAdmin = computed(() => user.value?.role === 'admin')

  function setUser(u: UserItem | null) {
    user.value = u
    if (u) {
      localStorage.setItem(USER_KEY, JSON.stringify(u))
    } else {
      localStorage.removeItem(USER_KEY)
    }
  }

  // Takes over the session that a completed second step returned.
  function adoptSession(res: LoginResponse) {
    token.value = res.token
    localStorage.setItem('token', res.token)
    setUser(res.user)
    // After a change of authenticator the open chat socket holds a dead token.
    wsService.renew(res.token)
  }

  // Adopts a token minted by the single sign-on callback, then fetches the
  // identity behind it. Unlike a password login there is no second step — the
  // server already authenticated the user against the identity provider.
  async function adoptToken(newToken: string) {
    token.value = newToken
    localStorage.setItem('token', newToken)
    try {
      setUser(await getCurrentUser())
    } catch (err) {
      token.value = null
      localStorage.removeItem('token')
      throw err
    }
  }

  // Refreshes the cached identity from the server. Called on app start so a
  // role change made while the user was away takes effect on the next load.
  async function refreshUser() {
    if (!token.value) return
    try {
      setUser(await getCurrentUser())
    } catch {
      // 401 is already handled by the axios interceptor, which redirects to
      // login; anything else leaves the cached copy in place.
    }
  }

  function logout() {
    token.value = null
    setUser(null)
    localStorage.removeItem('token')
    // A hard navigation rather than router.push: it drops every in-memory
    // store along with the token, so the next person to sign in on this
    // browser doesn't inherit the previous one's conversations or node list.
    // The unload also closes the chat WS through AppLayout's beforeunload.
    window.location.assign('/login')
  }

  return {
    token,
    user,
    isAuthenticated,
    isAdmin,
    adoptSession,
    logout,
    adoptToken,
    refreshUser,
  }
})
