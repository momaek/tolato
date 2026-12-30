<script setup lang="ts">
import { nextTick, onMounted, watch } from 'vue'
import { Input } from '@/components/ui/input'

/** Input for an authenticator code, or with `recovery` for a recovery code. */
const props = defineProps<{ id: string; recovery?: boolean; autofocus?: boolean }>()
const model = defineModel<string>({ required: true })

function focus() {
  if (props.autofocus) document.getElementById(props.id)?.focus()
}
onMounted(focus)
watch(() => props.recovery, () => nextTick(focus))
</script>

<template>
  <Input
    :id="id"
    v-model="model"
    type="text"
    class="font-mono tracking-widest"
    :inputmode="recovery ? 'text' : 'numeric'"
    :autocomplete="recovery ? 'off' : 'one-time-code'"
    :placeholder="recovery ? 'XXXXX-XXXXX-XXXXX-XXXXX' : '000000'"
    :maxlength="recovery ? 32 : 7"
    autocapitalize="off"
    spellcheck="false"
  />
</template>
