<script setup lang="ts">
/**
 * Shows new recovery codes, once. `done` fires only after the user has said
 * they saved them; until then leaving the page asks for confirmation.
 */
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { toast } from 'vue-sonner'
import { Check, Copy, Download } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { copyText } from '@/lib/clipboard'

const props = defineProps<{ codes: string[] }>()
const emit = defineEmits<{ done: [] }>()
const { t } = useI18n()

const saved = ref(false)
const copied = ref(false)

async function copy() {
  copied.value = await copyText(props.codes.join('\n'))
  if (!copied.value) toast.error(t('common.copyFailed'))
}

function download() {
  const url = URL.createObjectURL(new Blob([props.codes.join('\n') + '\n'], { type: 'text/plain' }))
  const a = document.createElement('a')
  a.href = url
  a.download = 'tolato-recovery-codes.txt'
  a.click()
  URL.revokeObjectURL(url)
}

function confirmLeave(e: BeforeUnloadEvent) {
  e.preventDefault()
}
onMounted(() => window.addEventListener('beforeunload', confirmLeave))
onBeforeUnmount(() => window.removeEventListener('beforeunload', confirmLeave))
</script>

<template>
  <div class="space-y-4">
    <p class="text-sm" style="color: var(--muted-foreground)">{{ $t('login.totp.recoverySave') }}</p>
    <ul
      class="space-y-1 rounded-lg border p-3 text-center font-mono text-sm"
      style="border-color: var(--border); background-color: var(--muted)"
    >
      <li v-for="code in codes" :key="code" class="select-all">{{ code }}</li>
    </ul>
    <div class="flex gap-2">
      <Button type="button" variant="outline" class="flex-1" @click="copy">
        <component :is="copied ? Check : Copy" class="mr-2 h-4 w-4" />
        {{ copied ? $t('login.totp.copied') : $t('login.totp.copyAll') }}
      </Button>
      <Button type="button" variant="outline" class="flex-1" @click="download">
        <Download class="mr-2 h-4 w-4" />
        {{ $t('login.totp.download') }}
      </Button>
    </div>
    <label class="flex cursor-pointer items-center gap-2 text-sm">
      <input v-model="saved" type="checkbox" class="h-4 w-4" />
      {{ $t('login.totp.acknowledge') }}
    </label>
    <Button type="button" class="w-full" :disabled="!saved" @click="emit('done')">
      {{ $t('login.totp.continue') }}
    </Button>
  </div>
</template>
