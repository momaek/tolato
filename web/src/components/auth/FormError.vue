<template>
  <div
    role="alert"
    class="rounded-lg border px-3 py-2 text-sm"
    style="
      background-color: var(--color-error);
      color: var(--color-error-foreground);
      border-color: color-mix(in oklab, var(--color-error-foreground) 25%, transparent);
    "
  >
    <slot />
  </div>
</template>
