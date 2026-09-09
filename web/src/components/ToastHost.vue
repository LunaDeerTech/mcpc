<script setup lang="ts">
import { CheckCircle2, Info, X, XCircle } from "lucide-vue-next";
import { useToast } from "../composables/toast";

const { items, dismiss } = useToast();
</script>

<template>
  <div class="toast-host" aria-live="polite">
    <div
      v-for="toast in items"
      :key="toast.id"
      class="toast"
      :class="`toast-${toast.tone}`"
    >
      <CheckCircle2 v-if="toast.tone === 'success'" :size="17" /><XCircle
        v-else-if="toast.tone === 'danger'"
        :size="17"
      /><Info v-else :size="17" /><span>{{ toast.message }}</span
      ><button
        class="toast-close"
        type="button"
        aria-label="关闭提示"
        @click="dismiss(toast.id)"
      >
        <X :size="15" />
      </button>
    </div>
  </div>
</template>
