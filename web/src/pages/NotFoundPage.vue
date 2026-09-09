<script setup lang="ts">
import EmptyState from "../components/EmptyState.vue";
</script>
<template>
  <EmptyState
    title="页面不存在"
    description="此地址不存在，请从导航中选择一个页面。"
    ><RouterLink class="button primary" to="/">返回概览</RouterLink></EmptyState
  >
</template>
