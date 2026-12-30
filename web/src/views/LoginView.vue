<script setup lang="ts">
import { computed, ref, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Zap, Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Separator } from '@/components/ui/separator'
import FormError from '@/components/auth/FormError.vue'
import RecoveryCodes from '@/components/auth/RecoveryCodes.vue'
import TotpEnroll from '@/components/auth/TotpEnroll.vue'
import TotpVerify from '@/components/auth/TotpVerify.vue'
import { getOIDCStatus, login, takeOIDCChallenge } from '@/services/api'
import { useAppStore } from '@/stores/app'
import { errorCode, secondFactorError } from '@/lib/secondFactor'
import type { LoginChallenge, LoginResponse } from '@/types/api'

const { t } = useI18n()
const appStore = useAppStore()
const route = useRoute()
const router = useRouter()

const username = ref('')
const password = ref('')
const loading = ref(false)
const error = ref('')

/**
 * Where to land once signed in. Only same-origin paths are honoured — a value
 * that could name another site would turn the login page into an open
 * redirect, and `//evil.example` is a path to the browser but an origin to the
 * navigator, so it has to be rejected explicitly.
 */
function safeRedirect(value: unknown): string | null {
  if (typeof value !== 'string') return null
  if (!value.startsWith('/') || value.startsWith('//')) return null
  return value
}

/**
 * SSO leaves and comes back through the identity provider, and the callback
 * lands on a URL of the server's choosing — any query we were carrying is gone
 * by then. Park the destination where the round trip cannot touch it.
 */
const POST_LOGIN_KEY = 'tolato_post_login'

// --- Single sign-on ---

const ssoEnabled = ref(false)
const ssoReturning = ref(false)

/** Server-side failures arrive as a fixed code, never a raw error string. */
const SSO_ERRORS: Record<string, string> = {
  sso_unavailable: 'login.sso.errorUnavailable',
  sso_denied: 'login.sso.errorDenied',
  sso_state: 'login.sso.errorState',
  sso_no_account: 'login.sso.errorNoAccount',
  sso_disabled: 'login.sso.errorDisabled',
  sso_failed: 'login.sso.errorFailed',
}

/**
 * Picks up where the identity provider left off. Its word earns the same thing
 * a correct password does: a challenge for the second step.
 */
async function resumeSSO() {
  ssoReturning.value = true
  try {
    challenge.value = await takeOIDCChallenge()
  } catch (err) {
    switch (errorCode(err)) {
      case 'challenge_invalid':
        error.value = t('login.sso.errorState')
        break
      case 'rate_limited':
        error.value = secondFactorError(err)
        break
      default:
        error.value = t('login.sso.errorFailed')
    }
  } finally {
    ssoReturning.value = false
  }
}

function startSSO() {
  const target = safeRedirect(route.query.redirect)
  if (target) sessionStorage.setItem(POST_LOGIN_KEY, target)
  else sessionStorage.removeItem(POST_LOGIN_KEY)
  // A full navigation, not fetch: the browser has to follow the redirect to
  // the identity provider and carry the state cookie back.
  window.location.href = '/api/auth/oidc/login'
}

onMounted(async () => {
  const { sso, sso_error: code, ...rest } = route.query
  if (sso !== undefined || code !== undefined) {
    // Back from SSO, successfully or not. Put the destination back where every
    // way of finishing the login looks for it, or a retry would strand a CLI
    // login on the home page.
    const parked = safeRedirect(sessionStorage.getItem(POST_LOGIN_KEY))
    sessionStorage.removeItem(POST_LOGIN_KEY)
    await router.replace({ query: parked ? { ...rest, redirect: parked } : rest })
  }
  if (typeof code === 'string') {
    error.value = t(SSO_ERRORS[code] ?? 'login.sso.errorFailed')
  } else if (sso !== undefined) {
    await resumeSSO()
  }

  try {
    ssoEnabled.value = (await getOIDCStatus()).enabled
  } catch {
    // Older server or a transient failure — just leave the button hidden.
  }
})

// --- Password sign-in, and the second step ---
//
// The password, or SSO, earns a challenge; a code (or enrolling an
// authenticator) turns that into a session. Until the last step nothing is
// stored, so a reload just starts over.

const challenge = ref<LoginChallenge | null>(null)
/** The finished session, held back while its recovery codes are on screen. */
const session = ref<LoginResponse | null>(null)

const stepTitle = computed(() => {
  if (session.value) return t('login.totp.recoveryTitle')
  return challenge.value?.enrollment ? t('login.totp.enrollTitle') : t('login.totp.verifyTitle')
})

function finishLogin(res: LoginResponse) {
  appStore.adoptSession(res)
  router.push(safeRedirect(route.query.redirect) ?? '/')
}

function handleEnrolled(res: LoginResponse) {
  session.value = res
}

function startOver(message = '') {
  challenge.value = null
  password.value = ''
  error.value = message
}

async function handleLogin() {
  if (!username.value || !password.value) {
    error.value = t('login.errorRequired')
    return
  }

  loading.value = true
  error.value = ''

  try {
    challenge.value = await login({
      username: username.value,
      password: password.value,
    })
    password.value = ''
  } catch (err: unknown) {
    if (errorCode(err) === 'rate_limited') {
      error.value = secondFactorError(err)
    } else if (err && typeof err === 'object' && 'response' in err) {
      const axiosErr = err as { response?: { data?: { message?: string } } }
      error.value = axiosErr.response?.data?.message || t('login.errorFailed')
    } else {
      error.value = t('login.errorNetwork')
    }
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <div
    class="relative flex min-h-screen w-full items-center justify-center overflow-hidden py-8"
    style="background-color: var(--background)"
  >
    <!-- Dot grid texture, faded toward edges -->
    <div
      class="pointer-events-none absolute inset-0 opacity-60"
      style="
        background-image: radial-gradient(circle, var(--border) 1px, transparent 1px);
        background-size: 22px 22px;
        -webkit-mask-image: radial-gradient(ellipse 60% 55% at center, black 0%, transparent 75%);
                mask-image: radial-gradient(ellipse 60% 55% at center, black 0%, transparent 75%);
      "
    />

    <!-- Warm glow behind the brand -->
    <div
      class="pointer-events-none absolute left-1/2 top-1/2 h-[440px] w-[440px] -translate-x-1/2 rounded-full"
      style="
        transform: translate(-50%, calc(-50% - 150px));
        background: radial-gradient(circle, color-mix(in oklab, var(--primary) 22%, transparent) 0%, transparent 65%);
        filter: blur(36px);
      "
    />

    <!-- Hairline frame -->
    <div class="pointer-events-none absolute inset-x-0 top-0 h-px" style="background-color: var(--border)" />
    <div class="pointer-events-none absolute inset-x-0 bottom-0 h-px" style="background-color: var(--border)" />

    <div class="relative z-10 w-full max-w-sm px-6">
      <!-- Brand -->
      <div class="mb-8 flex flex-col items-center gap-4">
        <div
          class="flex h-12 w-12 items-center justify-center rounded-2xl"
          style="
            background-color: var(--primary);
            box-shadow: 0 10px 32px -10px color-mix(in oklab, var(--primary) 65%, transparent);
          "
        >
          <Zap class="h-6 w-6" style="color: var(--primary-foreground)" />
        </div>
        <div class="flex flex-col items-center gap-1.5">
          <h1
            class="text-2xl font-semibold tracking-tight"
            style="color: var(--foreground)"
          >
            {{ $t('login.title') }}
          </h1>
          <p class="text-sm" style="color: var(--muted-foreground)">
            {{ $t('login.subtitle') }}
          </p>
        </div>
      </div>

      <!-- Second step -->
      <div
        v-if="challenge"
        class="space-y-4 rounded-2xl border p-6"
        style="
          background-color: color-mix(in oklab, var(--card) 92%, transparent);
          border-color: var(--border);
          backdrop-filter: blur(8px);
          box-shadow: 0 1px 0 color-mix(in oklab, var(--foreground) 4%, transparent) inset, 0 20px 40px -24px rgba(0,0,0,0.5);
        "
      >
        <h2 class="text-base font-semibold">{{ stepTitle }}</h2>
        <RecoveryCodes
          v-if="session"
          :codes="session.recovery_codes ?? []"
          @done="finishLogin(session)"
        />
        <template v-else>
          <TotpEnroll
            v-if="challenge.enrollment"
            :challenge-token="challenge.challenge_token"
            :enrollment="challenge.enrollment"
            @enrolled="handleEnrolled"
            @expired="startOver"
          />
          <TotpVerify
            v-else
            :challenge-token="challenge.challenge_token"
            @verified="finishLogin"
            @expired="startOver"
          />
          <Button type="button" variant="ghost" size="sm" class="w-full" @click="startOver()">
            {{ $t('login.totp.back') }}
          </Button>
        </template>
      </div>

      <!-- Form -->
      <form
        v-else
        class="space-y-4 rounded-2xl border p-6"
        style="
          background-color: color-mix(in oklab, var(--card) 92%, transparent);
          border-color: var(--border);
          backdrop-filter: blur(8px);
          box-shadow: 0 1px 0 color-mix(in oklab, var(--foreground) 4%, transparent) inset, 0 20px 40px -24px rgba(0,0,0,0.5);
        "
        @submit.prevent="handleLogin"
      >
        <div class="space-y-1.5">
          <label
            for="login-username"
            class="text-xs font-medium"
            style="color: var(--muted-foreground)"
          >
            {{ $t('login.username') }}
          </label>
          <Input
            id="login-username"
            v-model="username"
            type="text"
            autocomplete="username"
          />
        </div>
        <div class="space-y-1.5">
          <label
            for="login-password"
            class="text-xs font-medium"
            style="color: var(--muted-foreground)"
          >
            {{ $t('login.password') }}
          </label>
          <Input
            id="login-password"
            v-model="password"
            type="password"
            autocomplete="current-password"
          />
        </div>

        <FormError v-if="error">{{ error }}</FormError>

        <Button type="submit" class="w-full" :disabled="loading">
          <span class="inline-flex items-center gap-2">
            {{ loading ? $t('login.signingIn') : $t('login.signIn') }}
            <kbd
              v-if="!loading"
              class="hidden h-4 min-w-4 items-center justify-center rounded border px-1 font-mono text-[10px] leading-none sm:inline-flex"
              style="
                border-color: color-mix(in oklab, var(--primary-foreground) 35%, transparent);
                color: color-mix(in oklab, var(--primary-foreground) 85%, transparent);
              "
            >↵</kbd>
          </span>
        </Button>
        <template v-if="ssoEnabled">
          <div class="relative py-1">
            <Separator />
            <span
              class="absolute left-1/2 top-1/2 -translate-x-1/2 -translate-y-1/2 px-2 text-[11px]"
              style="background-color: var(--card); color: var(--muted-foreground)"
            >
              {{ $t('login.sso.divider') }}
            </span>
          </div>
          <Button
            type="button"
            variant="outline"
            class="w-full"
            :disabled="ssoReturning"
            @click="startSSO"
          >
            <Loader2 v-if="ssoReturning" class="mr-2 h-4 w-4 animate-spin" />
            {{ $t('login.sso.signIn') }}
          </Button>
        </template>
      </form>

      <!-- Tiny meta line -->
      <p
        class="mt-6 text-center text-[11px] tracking-wide"
        style="color: color-mix(in oklab, var(--muted-foreground) 70%, transparent)"
      >
        {{ $t('login.meta') }}
      </p>
    </div>
  </div>
</template>
