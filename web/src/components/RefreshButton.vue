<script setup lang="ts">
import { RefreshCw } from "lucide-vue-next";
defineProps<{ loading?: boolean }>();
</script>
<template>
  <button
    class="icon-button bordered"
    type="button"
    :disabled="loading"
    aria-label="刷新"
    title="刷新"
  >
    <RefreshCw :size="18" :class="{ spinning: loading }" />
  </button>
</template>
