<script setup lang="ts">
/**
 * Settings → Account: replace the authenticator or the recovery codes. There is
 * no switch to turn two-factor off, because signing in requires it.
 */
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { toast } from 'vue-sonner'
import { Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { getTOTPStatus, rebindTOTP, regenerateRecoveryCodes } from '@/services/api'
import { isAuthenticatorCode, secondFactorError } from '@/lib/secondFactor'
import { useAppStore } from '@/stores/app'
import type { LoginChallenge, LoginResponse, TOTPStatus } from '@/types/api'
import CodeInput from './CodeInput.vue'
import FormError from './FormError.vue'
import RecoveryCodes from './RecoveryCodes.vue'
import TotpEnroll from './TotpEnroll.vue'

const { t } = useI18n()
const appStore = useAppStore()

const emit = defineEmits<{ status: [status: TOTPStatus] }>()

const status = ref<TOTPStatus | null>(null)

async function load() {
  try {
    status.value = await getTOTPStatus()
    emit('status', status.value)
  } catch {
    toast.error(t('settings.account.totp.failedToLoad'))
  }
}
onMounted(load)

/** What the open dialog is for; null when it is closed. */
const action = ref<'rebind' | 'codes' | null>(null)
const password = ref('')
const code = ref('')
const busy = ref(false)
const error = ref('')

/** Single sign-on accounts prove themselves with an authenticator code alone. */
const hasPassword = computed(() => appStore.user?.auth_source !== 'oidc')
const ready = computed(() =>
  hasPassword.value ? password.value !== '' && code.value.trim() !== '' : isAuthenticatorCode(code.value),
)

const challenge = ref<LoginChallenge | null>(null)
const codes = ref<string[]>([])

function open(what: 'rebind' | 'codes') {
  action.value = what
  password.value = ''
  code.value = ''
  error.value = ''
  challenge.value = null
  codes.value = []
}

function close() {
  // The codes are shown once; only their own button dismisses them.
  if (codes.value.length > 0) return
  action.value = null
}

async function reauthenticate() {
  if (busy.value || !ready.value) return
  busy.value = true
  error.value = ''
  const req = { password: hasPassword.value ? password.value : undefined, code: code.value }
  try {
    if (action.value === 'rebind') challenge.value = await rebindTOTP(req)
    else codes.value = await regenerateRecoveryCodes(req)
    password.value = ''
    code.value = ''
  } catch (err) {
    error.value = secondFactorError(err, req.code)
    code.value = ''
  } finally {
    busy.value = false
  }
}

function enrolled(session: LoginResponse) {
  // Enrolling ended the session this page was using.
  appStore.adoptSession(session)
  codes.value = session.recovery_codes ?? []
  toast.success(t('settings.account.totp.changed'))
}

function expired(message: string) {
  open('rebind')
  error.value = message
}

function finish() {
  codes.value = []
  close()
  void load()
}
</script>

<template>
  <div class="space-y-3">
    <h3 class="text-sm font-semibold">{{ $t('settings.account.totp.title') }}</h3>
    <p class="text-sm" style="color: var(--muted-foreground)">{{ $t('settings.account.totp.description') }}</p>
    <template v-if="status?.enabled">
      <p class="text-sm">{{ $t('settings.account.totp.remaining', { count: status.recovery_codes_remaining }) }}</p>
      <p v-if="status.recovery_codes_remaining <= 3" class="text-sm" style="color: var(--color-error-foreground)">
        {{ $t('settings.account.totp.low') }}
      </p>
      <div class="flex flex-wrap gap-2">
        <Button variant="outline" @click="open('rebind')">{{ $t('settings.account.totp.rebind') }}</Button>
        <Button variant="outline" @click="open('codes')">{{ $t('settings.account.totp.newCodes') }}</Button>
      </div>
    </template>
    <p v-else-if="status" class="text-sm">{{ $t('settings.account.totp.notYet') }}</p>

    <Dialog :open="action !== null" @update:open="(v) => { if (!v) close() }">
      <DialogContent class="max-h-[90vh] max-w-md overflow-y-auto" :show-close-button="codes.length === 0">
        <DialogHeader>
          <DialogTitle>
            {{
              codes.length > 0
                ? $t('login.totp.recoveryTitle')
                : action === 'rebind'
                  ? $t('settings.account.totp.rebind')
                  : $t('settings.account.totp.newCodes')
            }}
          </DialogTitle>
        </DialogHeader>

        <RecoveryCodes v-if="codes.length > 0" :codes="codes" @done="finish" />
        <TotpEnroll
          v-else-if="challenge?.enrollment"
          :challenge-token="challenge.challenge_token"
          :enrollment="challenge.enrollment"
          @enrolled="enrolled"
          @expired="expired"
        />
        <form v-else class="space-y-4" @submit.prevent="reauthenticate">
          <p class="text-sm" style="color: var(--muted-foreground)">
            {{ action === 'rebind' ? $t('settings.account.totp.rebindHelp') : $t('settings.account.totp.newCodesHelp') }}
          </p>
          <div v-if="hasPassword">
            <label for="reauth-password" class="text-sm font-medium">{{ $t('settings.account.currentPassword') }}</label>
            <Input id="reauth-password" v-model="password" type="password" class="mt-1.5" autocomplete="current-password" />
          </div>
          <div>
            <label for="reauth-code" class="text-sm font-medium">{{ hasPassword ? $t('settings.account.totp.codeOrRecovery') : $t('settings.account.totp.currentCode') }}</label>
            <CodeInput id="reauth-code" v-model="code" :recovery="hasPassword" class="mt-1.5" />
          </div>
          <FormError v-if="error">{{ error }}</FormError>
          <Button type="submit" class="w-full" :disabled="busy || !ready">
            <Loader2 v-if="busy" class="mr-2 h-4 w-4 animate-spin" />
            {{ $t('settings.account.totp.next') }}
          </Button>
        </form>
      </DialogContent>
    </Dialog>
  </div>
</template>
