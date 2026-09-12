<script setup lang="ts">
import { ref, onBeforeUnmount } from "vue";

const props = withDefaults(
  defineProps<{
    value: string;
    copyLabel?: string;
    copiedLabel?: string;
    full?: boolean;
    tooltip?: boolean;
  }>(),
  {
    copyLabel: "复制",
    copiedLabel: "已复制",
    full: false,
    tooltip: false,
  },
);

const emit = defineEmits<{ copied: [] }>();
const copied = ref(false);
const failed = ref(false);
let timer: ReturnType<typeof setTimeout>;

async function copy() {
  try {
    await navigator.clipboard.writeText(props.value);
    copied.value = true;
    failed.value = false;
    emit("copied");
    clearTimeout(timer);
    timer = setTimeout(() => (copied.value = false), 1800);
  } catch {
    failed.value = true;
  }
}

onBeforeUnmount(() => clearTimeout(timer));
</script>

<template>
  <span class="inline-copy-value" :class="{ full }">
    <code
      class="inline-copy-code"
      :title="tooltip ? value : undefined"
      tabindex="0"
      >{{ value }}</code
    >
    <button
      class="text-button inline-copy-button"
      type="button"
      :aria-label="copyLabel"
      @click="copy"
    >
      {{ copied ? copiedLabel : copyLabel }}
    </button>
    <small v-if="failed" class="form-error inline-copy-error" role="alert"
      >复制失败，请手动选择文本。</small
    >
  </span>
</template>
