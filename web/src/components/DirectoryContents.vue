<script setup lang="ts">
import { computed } from "vue";
import { Folder, File } from "lucide-vue-next";
import type { DirectoryResult } from "../types";
import { fileSize } from "../format";
import ValueField from "./ValueField.vue";
defineProps<{ result: DirectoryResult }>();
const sortEntries = (result: DirectoryResult) =>
  [...result.entries].sort(
    (a, b) =>
      Number(b.directory) - Number(a.directory) || a.name.localeCompare(b.name),
  );
</script>
<template>
  <div class="directory-result">
    <div class="directory-toolbar">
      <ValueField
        :value="result.canonical_mount_path || result.path"
        label="路径"
      /><span class="muted">{{ result.entries.length }} 个条目</span>
    </div>
    <div
      v-if="result.entries.length"
      class="directory-list"
      tabindex="0"
      aria-label="目录内容"
    >
      <div
        v-for="entry in sortEntries(result)"
        :key="entry.name"
        class="directory-row"
      >
        <Folder v-if="entry.directory" :size="18" class="directory-icon" /><File
          v-else
          :size="18"
          class="muted"
        /><span class="file-name">{{ entry.name }}</span
        ><span class="directory-size">{{
          entry.directory ? "目录" : fileSize(entry.size)
        }}</span>
      </div>
    </div>
    <p v-else class="empty-inline">此目录为空。</p>
  </div>
</template>
