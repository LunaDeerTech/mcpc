<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { getLunaUpdate, startLunaUpdate } from "../api";
import { useToast } from "../composables/toast";
import type { Luna, LunaUpdateView } from "../types";
import AppModal from "./AppModal.vue";
import CommandPlatformPicker from "./CommandPlatformPicker.vue";
import CopyButton from "./CopyButton.vue";

const props = defineProps<{ open: boolean; luna: Luna }>();
const emit = defineEmits<{ close: []; version: [value: string] }>();
const { show } = useToast();
const view = ref<LunaUpdateView | null>(null);
const error = ref("");
const busy = ref<"reading" | "starting" | null>(null);
const target = ref<"unix" | "windows">("unix");
let session: AbortController | undefined;
let poll: ReturnType<typeof setTimeout> | undefined;

const stateLabels: Record<LunaUpdateView["state"], string> = {
  unavailable: "此设备暂时无法远程更新。",
  ready: "",
  current: "设备已是当前发布版本。",
  updating: "正在更新，等待 Luna 重新连接并报告版本…",
  succeeded: "更新成功，Luna 已使用新版本连接。",
  failed: "本次更新未完成。",
  unconfirmed: "更新结果待确认。",
};

const command = computed(() => {
  const device = props.luna;
  const selected =
    target.value === "windows"
      ? device.windows_update_command
      : device.unix_update_command;
  if (selected) return selected;
  const legacy = device.update_command || "";
  if (target.value === "windows")
    return device.os === "windows" && !/^\s*curl\b/i.test(legacy) ? legacy : "";
  return !device.os || device.os === "darwin" || device.os === "linux"
    ? legacy
    : "";
});

function accept(next: LunaUpdateView) {
  view.value = next;
  if (next.current_version) emit("version", next.current_version);
}

function schedulePoll() {
  clearTimeout(poll);
  if (view.value?.state === "updating" && session) {
    poll = setTimeout(() => void read(), error.value ? 5000 : 2000);
  }
}

async function read() {
  const signal = session?.signal;
  if (!signal || signal.aborted || busy.value) return;
  clearTimeout(poll);
  busy.value = "reading";
  try {
    const next = await getLunaUpdate(props.luna.id, signal);
    if (signal.aborted) return;
    accept(next);
    error.value = "";
  } catch (cause) {
    if (!signal.aborted) {
      error.value =
        cause instanceof Error ? cause.message : "无法读取更新状态。";
    }
  } finally {
    if (!signal.aborted) {
      busy.value = null;
      schedulePoll();
    }
  }
}

async function start() {
  const signal = session?.signal;
  if (
    !signal ||
    signal.aborted ||
    busy.value ||
    error.value ||
    !view.value?.can_update ||
    props.luna.revoked
  )
    return;
  busy.value = "starting";
  try {
    const next = await startLunaUpdate(props.luna.id);
    if (!signal.aborted) accept(next);
  } catch (cause) {
    if (!signal.aborted) {
      // A lost response can follow a successful dispatch. Read status before
      // offering another start, and never repeat the POST automatically.
      view.value = null;
      error.value =
        cause instanceof Error ? cause.message : "未能确认更新请求。";
    }
  } finally {
    if (!signal.aborted) {
      busy.value = null;
      schedulePoll();
    }
  }
}

watch(
  () => props.open,
  (open, _, onCleanup) => {
    if (!open) return;
    session = new AbortController();
    view.value = null;
    busy.value = null;
    error.value = "";
    target.value = props.luna.os === "windows" ? "windows" : "unix";
    onCleanup(() => {
      clearTimeout(poll);
      session?.abort();
      session = undefined;
    });
    void read();
  },
  { immediate: true },
);
</script>

<template>
  <AppModal
    :open="open"
    :title="`更新 Luna 客户端 · ${luna.name}`"
    wide
    :busy="busy === 'starting'"
    @close="emit('close')"
  >
    <div class="stack">
      <dl class="update-versions">
        <div>
          <dt>运行版本</dt>
          <dd>{{ view?.current_version || luna.version || "未上报" }}</dd>
        </div>
        <div>
          <dt>目标版本</dt>
          <dd>{{ view?.target_version || "—" }}</dd>
        </div>
      </dl>
      <div
        v-if="view && (view.state !== 'ready' || view.message)"
        role="status"
        :class="
          view.state === 'failed'
            ? 'error-banner'
            : view.state === 'succeeded'
              ? 'success-banner'
              : 'notice'
        "
      >
        <span>{{
          view.state === "unconfirmed"
            ? stateLabels.unconfirmed + (view.message || "")
            : view.message || stateLabels[view.state]
        }}</span>
        <button
          v-if="view.state === 'unconfirmed' && !error"
          type="button"
          class="text-button"
          :disabled="Boolean(busy)"
          @click="read"
        >
          刷新状态
        </button>
      </div>
      <p v-else-if="busy === 'reading'" role="status">正在读取更新状态…</p>
      <p v-if="view?.can_update && !luna.revoked" class="notice">
        更新会重启 Luna，停止此设备上由 Luna 托管的进程，并断开活动隧道。
      </p>
      <div v-if="error" class="error-banner" role="alert">
        <span>{{ error }}</span>
        <button
          type="button"
          class="text-button"
          :disabled="Boolean(busy)"
          @click="read"
        >
          刷新状态
        </button>
      </div>
      <details
        v-if="
          !luna.revoked && view?.state !== 'updating' && busy !== 'starting'
        "
        class="advanced-details"
        :open="view?.state === 'unavailable'"
      >
        <summary>手动更新</summary>
        <CommandPlatformPicker v-model="target" name="update-platform">
          <p>
            用安装 Luna 时的用户在目标设备的{{
              target === "windows" ? " PowerShell " : "终端"
            }}运行。更新会保留设备身份。
          </p>
          <p v-if="!command" class="error-banner" role="alert">
            Terra 未提供此系统的更新命令。请升级 Terra 并刷新页面后重试。
          </p>
          <div v-else class="command-block">
            <div class="command-heading">
              <strong>更新命令</strong>
              <CopyButton
                :key="command"
                :value="command"
                label="复制命令"
                @copied="show('更新命令已复制', 'success')"
              />
            </div>
            <code tabindex="0">{{ command }}</code>
          </div>
        </CommandPlatformPicker>
      </details>
    </div>
    <template #footer>
      <div class="modal-actions">
        <button
          type="button"
          class="button secondary"
          :disabled="busy === 'starting'"
          @click="emit('close')"
        >
          关闭
        </button>
        <button
          v-if="view?.can_update && !luna.revoked"
          type="button"
          class="button primary"
          :disabled="Boolean(busy) || Boolean(error)"
          @click="start"
        >
          {{
            busy === "starting"
              ? "正在提交…"
              : view.state === "failed" || view.state === "unconfirmed"
                ? "重试更新"
                : "远程更新"
          }}
        </button>
      </div>
    </template>
  </AppModal>
</template>

<style scoped>
.update-versions {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 12rem), 1fr));
  gap: 16px 40px;
  margin: 0;
}
.update-versions dt {
  color: var(--muted);
  font-size: 13px;
}
.update-versions dd {
  overflow-wrap: anywhere;
  font-weight: 600;
  margin: 4px 0 0;
}
</style>
