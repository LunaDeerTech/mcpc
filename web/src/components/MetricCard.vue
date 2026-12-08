<script setup lang="ts">
import { ChevronRight, type LucideIcon } from "lucide-vue-next";
import { RouterLink } from "vue-router";

defineProps<{
  label: string;
  value: number;
  icon: LucideIcon;
  tone?: "online" | "project" | "neutral";
  to?: string;
}>();
</script>

<template>
  <component :is="to ? RouterLink : 'article'" :to="to" class="stat-card">
    <span class="stat-label">
      {{ label }}<ChevronRight v-if="to" :size="13" aria-hidden="true" />
    </span>
    <strong>{{ value }}</strong>
    <span class="stat-icon" :class="tone" aria-hidden="true">
      <component :is="icon" :size="20" />
    </span>
  </component>
</template>
