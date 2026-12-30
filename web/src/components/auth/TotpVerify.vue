<script setup lang="ts">
/** Second step of a login for a user who has an authenticator. */
import { computed, ref } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { verifyTOTP } from '@/services/api'
import { errorCode, isAuthenticatorCode, secondFactorError } from '@/lib/secondFactor'
import type { LoginResponse } from '@/types/api'
import CodeInput from './CodeInput.vue'
import FormError from './FormError.vue'

const props = defineProps<{ challengeToken: string }>()
const emit = defineEmits<{
  verified: [session: LoginResponse]
  expired: [message: string]
}>()

const recovery = ref(false)
const code = ref('')
const busy = ref(false)
const error = ref('')

const ready = computed(() => (recovery.value ? code.value.trim() !== '' : isAuthenticatorCode(code.value)))

function toggle() {
  recovery.value = !recovery.value
  code.value = ''
  error.value = ''
}

async function submit() {
  if (busy.value || !ready.value) return
  busy.value = true
  error.value = ''
  try {
    emit('verified', await verifyTOTP({ challenge_token: props.challengeToken, code: code.value }))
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
    <p class="text-sm" style="color: var(--muted-foreground)">
      {{ recovery ? $t('login.totp.recoveryHelp') : $t('login.totp.verifyHelp') }}
    </p>
    <div class="space-y-1.5">
      <label for="totp-code" class="text-xs font-medium" style="color: var(--muted-foreground)">
        {{ recovery ? $t('login.totp.recoveryCode') : $t('login.totp.code') }}
      </label>
      <CodeInput id="totp-code" v-model="code" :recovery="recovery" autofocus />
    </div>
    <FormError v-if="error">{{ error }}</FormError>
    <Button type="submit" class="w-full" :disabled="busy || !ready">
      <Loader2 v-if="busy" class="mr-2 h-4 w-4 animate-spin" />
      {{ $t('login.totp.verify') }}
    </Button>
    <Button type="button" variant="ghost" size="sm" class="w-full" @click="toggle">
      {{ recovery ? $t('login.totp.useAuthenticator') : $t('login.totp.useRecovery') }}
    </Button>
    <p v-if="recovery" class="text-center text-xs" style="color: var(--muted-foreground)">
      {{ $t('login.totp.lost') }}
    </p>
  </form>
</template>
