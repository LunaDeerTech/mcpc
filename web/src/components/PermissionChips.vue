<script setup lang="ts">
import { hasPermission } from "../format";
defineProps<{
  permissions: {
    read: boolean;
    write: boolean;
    execute: boolean;
    http_fetch: boolean;
    tunnel: boolean;
    computer_use: boolean;
  };
}>();
</script>
<template>
  <div class="permission-chips">
    <span v-if="permissions.read" class="permission-chip">读取</span
    ><span v-if="permissions.write" class="permission-chip">写入</span
    ><span v-if="permissions.execute" class="permission-chip danger">执行</span
    ><span v-if="permissions.http_fetch" class="permission-chip">本地服务</span
    ><span v-if="permissions.tunnel" class="permission-chip danger"
      >公网隧道</span
    ><span v-if="permissions.computer_use" class="permission-chip danger"
      >桌面操作</span
    ><span v-if="!hasPermission(permissions)" class="muted">无权限</span>
  </div>
</template>
