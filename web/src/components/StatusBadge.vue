<script setup lang="ts">
withDefaults(
  defineProps<{
    tone?: "success" | "warning" | "danger" | "neutral";
    label: string;
  }>(),
  { tone: "neutral" },
);
</script>

<template>
  <span class="status-badge" :class="`tone-${tone}`"
    ><span class="status-dot" />{{ label }}</span
  >
</template>
