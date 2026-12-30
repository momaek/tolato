<script setup lang="ts">
/** Loads a new secret into the user's authenticator and proves it with a code. */
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { toast } from 'vue-sonner'
import { Check, Copy, Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { enrollTOTP } from '@/services/api'
import { copyText } from '@/lib/clipboard'
import { errorCode, isAuthenticatorCode, secondFactorError } from '@/lib/secondFactor'
import type { LoginResponse, TOTPEnrollment } from '@/types/api'
import CodeInput from './CodeInput.vue'
import FormError from './FormError.vue'
import QrCode from './QrCode.vue'

const props = defineProps<{ challengeToken: string; enrollment: TOTPEnrollment }>()
const emit = defineEmits<{
  enrolled: [session: LoginResponse]
  /** The challenge is used up or expired; start over. */
  expired: [message: string]
}>()
const { t } = useI18n()

const code = ref('')
const busy = ref(false)
const error = ref('')
const copied = ref(false)

const groupedSecret = computed(() => props.enrollment.secret.replace(/(.{4})(?=.)/g, '$1 '))

async function copySecret() {
  copied.value = await copyText(props.enrollment.secret)
  if (!copied.value) toast.error(t('common.copyFailed'))
}

async function submit() {
  if (busy.value || !isAuthenticatorCode(code.value)) return
  busy.value = true
  error.value = ''
  try {
    emit('enrolled', await enrollTOTP({ challenge_token: props.challengeToken, code: code.value }))
  } catch (err) {
    const message = secondFactorError(err, code.value)
    code.value = ''
    if (errorCode(err) === 'challenge_invalid') emit('expired', message)
    else error.value = message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <form class="space-y-4" @submit.prevent="submit">
    <p class="text-sm" style="color: var(--muted-foreground)">{{ $t('login.totp.enrollHelp') }}</p>
    <QrCode :value="enrollment.otpauth_uri" :label="$t('login.totp.qrLabel')" class="mx-auto h-48 w-48" />
    <div class="space-y-1.5">
      <p class="text-xs font-medium" style="color: var(--muted-foreground)">{{ $t('login.totp.manual') }}</p>
      <div class="flex items-center gap-2">
        <code class="flex-1 select-all break-words font-mono text-xs">{{ groupedSecret }}</code>
        <Button type="button" size="sm" variant="outline" @click="copySecret">
          <component :is="copied ? Check : Copy" class="mr-1.5 h-3.5 w-3.5" />
          {{ copied ? $t('login.totp.copied') : $t('common.copy') }}
        </Button>
      </div>
    </div>
    <div class="space-y-1.5">
      <label for="totp-enroll-code" class="text-xs font-medium" style="color: var(--muted-foreground)">
        {{ $t('login.totp.enterCode') }}
      </label>
      <CodeInput id="totp-enroll-code" v-model="code" autofocus />
    </div>
    <FormError v-if="error">{{ error }}</FormError>
    <Button type="submit" class="w-full" :disabled="busy || !isAuthenticatorCode(code)">
      <Loader2 v-if="busy" class="mr-2 h-4 w-4 animate-spin" />
      {{ $t('login.totp.activate') }}
    </Button>
  </form>
</template>
