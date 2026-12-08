<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { browseLuna } from "../api";
import { Folder, File } from "lucide-vue-next";
import type { DirectoryResult } from "../types";
import { fileSize } from "../format";
import ValueField from "./ValueField.vue";
const props = defineProps<{ lunaId: string; result: DirectoryResult }>();
const pages = ref<DirectoryResult[]>([]);
const busy = ref(false);
const error = ref("");
watch(
  () => [props.result, props.lunaId],
  () => {
    pages.value = [];
    busy.value = false;
    error.value = "";
  },
);
const cursor = computed(
  () => (pages.value[pages.value.length - 1] ?? props.result).next_cursor,
);
const entries = computed(() =>
  [props.result, ...pages.value]
    .flatMap((page) => page.entries)
    .sort(
      (a, b) =>
        Number(b.directory) - Number(a.directory) ||
        a.name.localeCompare(b.name),
    ),
);
async function more() {
  const first = props.result,
    id = props.lunaId;
  if (!cursor.value || !first.canonical_mount_path || busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    const page = await browseLuna(id, first.canonical_mount_path, cursor.value);
    if (props.result === first && props.lunaId === id) pages.value.push(page);
  } catch (cause) {
    if (props.result === first && props.lunaId === id)
      error.value = cause instanceof Error ? cause.message : "无法读取下一页。";
  } finally {
    if (props.result === first && props.lunaId === id) busy.value = false;
  }
}
</script>
<template>
  <div class="directory-result">
    <div class="directory-toolbar">
      <ValueField
        :value="result.canonical_mount_path || result.path"
        label="路径"
      />
      <span class="muted" role="status">
        {{ cursor ? "已显示 " : "" }}{{ entries.length }} 个条目
      </span>
    </div>
    <div
      v-if="entries.length"
      class="directory-list"
      tabindex="0"
      aria-label="目录内容"
    >
      <div v-for="entry in entries" :key="entry.name" class="directory-row">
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
    <p v-if="error" class="form-error" role="alert">{{ error }}</p>
    <button
      v-if="cursor"
      class="button secondary more-entries"
      type="button"
      :disabled="busy"
      @click="more"
    >
      {{ busy ? "读取中…" : "加载更多" }}
    </button>
  </div>
</template>

<style scoped>
.more-entries {
  margin-top: 12px;
}
</style>
