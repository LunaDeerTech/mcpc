<script setup lang="ts">
import { FolderOpen } from "lucide-vue-next";
defineProps<{ title: string; description: string }>();
</script>

<template>
  <div class="empty-state">
    <span class="empty-icon"><FolderOpen :size="22" /></span>
    <h3>{{ title }}</h3>
    <p>{{ description }}</p>
    <slot />
  </div>
</template>
