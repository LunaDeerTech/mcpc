<script setup lang="ts">
import AppToggle from "./AppToggle.vue";
type Permissions = {
  read: boolean;
  write: boolean;
  execute: boolean;
  http_fetch: boolean;
  tunnel: boolean;
};
const props = defineProps<{ modelValue: Permissions; disabled?: boolean }>();
const emit = defineEmits<{ "update:modelValue": [value: Permissions] }>();
const items = [
  { key: "read", label: "读取", description: "浏览、搜索和读取文件" },
  { key: "write", label: "写入", description: "创建、修改和移动文件" },
  {
    key: "execute",
    label: "执行",
    description: "以 Luna 系统用户权限运行命令",
  },
  {
    key: "http_fetch",
    label: "本地服务访问",
    description: "访问 Luna 托管进程提供的本地 HTTP 服务",
  },
  {
    key: "tunnel",
    label: "公网隧道",
    description: "允许将 MCPC 托管进程临时暴露到公网",
  },
] as const;
function update(key: keyof Permissions, value: boolean) {
  emit("update:modelValue", { ...props.modelValue, [key]: value });
}
</script>
<template>
  <fieldset class="permission-fieldset" :disabled="disabled">
    <legend>访问权限</legend>
    <div class="permission-grid">
      <AppToggle
        v-for="item in items"
        :key="item.key"
        :model-value="modelValue[item.key]"
        :label="item.label"
        :description="item.description"
        :danger="item.key === 'execute' || item.key === 'tunnel'"
        :disabled="disabled"
        @update:model-value="update(item.key, $event)"
      />
    </div>
    <p v-if="modelValue.execute || modelValue.tunnel" class="inline-warning">
      执行权限可运行任意命令；公网隧道会生成无需登录即可访问的临时 bearer URL。请仅向可信项目开放。
    </p>
  </fieldset>
</template>
