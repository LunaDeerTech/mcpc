<script setup lang="ts">
import { computed, ref, watch } from "vue";
import AppModal from "./AppModal.vue";
import CopyButton from "./CopyButton.vue";
import ValueField from "./ValueField.vue";
const props = defineProps<{
  result: {
    token: string;
    install_command: string;
    windows_install_command?: string;
  } | null;
  name: string;
  lunaId: string;
}>();
const emit = defineEmits<{ close: [] }>();
const target = ref("unix");
const command = computed(() =>
  target.value === "windows"
    ? props.result?.windows_install_command || ""
    : props.result?.install_command || "",
);
const copied = ref(false),
  confirmClose = ref(false);
watch(
  () => props.result,
  () => {
    copied.value = false;
    target.value = "unix";
    confirmClose.value = false;
  },
);
function close() {
  if (!copied.value) {
    confirmClose.value = true;
    return;
  }
  emit("close");
}
</script>
<template>
  <AppModal
    :open="Boolean(result)"
    :title="`${name} · 安装 Luna`"
    wide
    @close="close"
    ><div v-if="result" class="stack">
      <p class="success-banner">
        安装命令已生成，有效期 15 分钟，仅可使用一次。
      </p>
      <label v-if="result.windows_install_command"
        >目标系统
        <select v-model="target" @change="copied = false">
          <option value="unix">macOS / Linux</option>
          <option value="windows">Windows（PowerShell）</option>
        </select>
      </label>
      <div class="command-block">
        <div class="command-heading">
          <strong>安装命令</strong
          ><CopyButton
            :value="command"
            label="复制命令"
            @copied="copied = true"
          />
        </div>
        <code tabindex="0">{{ command }}</code>
      </div>
      <ol class="install-steps">
        <li>
          在目标电脑的{{
            target === "windows" ? " PowerShell " : "终端"
          }}运行安装命令。
        </li>
        <li>运行完成后查看设备状态，确认 Luna 已在线。</li>
      </ol>
      <RouterLink class="text-link" :to="`/lunas/${lunaId}`" target="_blank"
        >在新标签页查看设备状态</RouterLink
      >
      <details class="advanced-details">
        <summary>高级信息：原始令牌</summary>
        <ValueField :value="result.token" label="令牌" />
      </details>
      <div v-if="confirmClose" class="error-banner" role="alert">
        <div>
          <strong>令牌只在本次显示</strong>
          <p>尚未复制安装命令。关闭后如需安装，必须重新生成令牌。</p>
        </div>
      </div>
    </div>
    <template #footer
      ><div class="modal-actions">
        <button
          v-if="confirmClose"
          class="button secondary"
          @click="confirmClose = false"
        >
          继续保存</button
        ><button
          class="button primary"
          @click="confirmClose ? $emit('close') : close()"
        >
          {{ confirmClose ? "确认关闭" : "完成" }}
        </button>
      </div></template
    ></AppModal
  >
</template>
