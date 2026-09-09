<script setup lang="ts">
import { AlertCircle } from "lucide-vue-next";
import { dateTime } from "../format";
defineProps<{
  loading: boolean;
  error: string;
  hasData: boolean;
  updated?: string;
}>();
defineEmits<{ retry: [] }>();
</script>
<template>
  <div v-if="error" class="error-banner" role="alert">
    <AlertCircle :size="18" />
    <div>
      <strong>{{ error }}</strong>
      <p v-if="hasData && updated">
        更新失败，当前显示 {{ dateTime(updated) }} 的数据。
      </p>
    </div>
    <button class="button secondary small" @click="$emit('retry')">重试</button>
  </div>
  <div
    v-else-if="loading && !hasData"
    class="skeleton-panel"
    role="status"
    aria-label="正在加载"
  >
    <div class="skeleton short" />
    <div class="skeleton" />
    <div class="skeleton" />
  </div>
</template>
