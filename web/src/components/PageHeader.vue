<script setup lang="ts">
import { watchEffect } from "vue";
import { ChevronLeft } from "lucide-vue-next";
const props = defineProps<{
  title: string;
  count?: number;
  back?: string;
  backLabel?: string;
}>();
watchEffect(() => {
  document.title = `${props.title} · MCPC`;
});
</script>
<template>
  <header class="page-heading" :class="{ 'with-back': back }">
    <RouterLink v-if="back" class="breadcrumb" :to="back"
      ><ChevronLeft :size="16" />{{ backLabel }}</RouterLink
    >
    <div class="heading-main">
      <div class="heading-title">
        <slot name="icon" />
        <div class="heading-label">
          <h1>{{ title }}</h1>
          <span v-if="count !== undefined" class="count-chip">{{ count }}</span>
          <slot name="status" />
        </div>
      </div>
      <div v-if="$slots.subtitle" class="heading-subtitle">
        <slot name="subtitle" />
      </div>
    </div>
    <div v-if="$slots.default" class="page-actions"><slot /></div>
  </header>
</template>
