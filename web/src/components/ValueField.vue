<script setup lang="ts">
import CopyButton from "./CopyButton.vue";
withDefaults(
  defineProps<{
    value: string;
    label?: string;
    compact?: boolean;
    full?: boolean;
  }>(),
  { label: "完整内容", compact: false, full: false },
);
</script>
<template>
  <div class="value-field" :class="{ compact, full }">
    <details>
      <summary :aria-label="`查看${label}`">
        <code>{{ value }}</code
        ><span class="value-expand">展开</span>
      </summary>
      <code class="full-value" tabindex="0">{{ value }}</code>
    </details>
    <CopyButton
      :value="value"
      :label="`复制${label === '完整内容' ? '' : label}`"
    />
  </div>
</template>
