<script setup lang="ts">
import AppToggle from "./AppToggle.vue";
type Permissions = {
  read: boolean;
  write: boolean;
  execute: boolean;
  http_fetch: boolean;
  tunnel: boolean;
  computer_use: boolean;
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
  {
    key: "computer_use",
    label: "桌面操作",
    description:
      "允许截图、鼠标和键盘操作，覆盖 Luna 当前用户的整个桌面，不受挂载目录限制",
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
        :danger="
          item.key === 'execute' ||
          item.key === 'tunnel' ||
          item.key === 'computer_use'
        "
        :disabled="disabled"
        @update:model-value="update(item.key, $event)"
      />
    </div>
    <p v-if="modelValue.computer_use" class="inline-warning">
      需要 Luna
      所在设备已登录桌面并授予系统截图和输入权限。已有客户端凭据需重新授权
      computer.use 或生成新令牌。
    </p>
    <p v-if="modelValue.execute || modelValue.tunnel" class="inline-warning">
      执行权限可运行任意命令；公网隧道会生成无需登录即可访问的临时 bearer
      URL。请仅向可信项目开放。
    </p>
  </fieldset>
</template>
