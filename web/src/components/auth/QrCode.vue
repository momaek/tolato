<script setup lang="ts">
/**
 * Draws a QR code in the browser. What it encodes here is a secret, so it must
 * never go through an image service.
 */
import { computed } from 'vue'
import { encode } from 'uqr'

const props = defineProps<{ value: string; label: string }>()

// Border 4 is the quiet zone the QR standard asks for.
const qr = computed(() => encode(props.value, { ecc: 'M', border: 4 }))
const path = computed(() =>
  qr.value.data
    .flatMap((row, y) => row.map((dark, x) => (dark ? `M${x} ${y}h1v1h-1z` : '')))
    .join(''),
)
</script>

<template>
  <!-- Black on white in dark mode too: many scanners can't read it inverted. -->
  <svg
    :viewBox="`0 0 ${qr.size} ${qr.size}`"
    role="img"
    :aria-label="label"
    shape-rendering="crispEdges"
    class="rounded-lg"
  >
    <rect width="100%" height="100%" fill="#fff" />
    <path :d="path" fill="#000" />
  </svg>
</template>
