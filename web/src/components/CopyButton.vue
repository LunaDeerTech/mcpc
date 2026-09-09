<script setup lang="ts">
import { Check, Copy } from "lucide-vue-next";
import { ref, onBeforeUnmount } from "vue";
const props = withDefaults(defineProps<{ value: string; label?: string }>(), {
  label: "复制",
});
const emit = defineEmits<{ copied: [] }>();
const copied = ref(false),
  failed = ref(false);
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
  <span class="copy-control"
    ><button
      class="button secondary small copy-button"
      type="button"
      :aria-label="label"
      @click="copy"
    >
      <Check v-if="copied" :size="15" /><Copy v-else :size="15" /><span
        aria-live="polite"
        >{{ copied ? "已复制" : label }}</span
      ></button
    ><small v-if="failed" class="form-error" role="alert"
      >复制失败，请展开并手动选择文本。</small
    ></span
  >
</template>
