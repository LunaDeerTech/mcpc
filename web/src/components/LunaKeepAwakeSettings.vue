<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { updateLunaKeepAwake } from "../api";
import type { KeepAwakeMode, KeepAwakeView, Luna } from "../types";

const props = defineProps<{
  luna: Luna;
  refresh: () => Promise<void>;
  refreshing?: boolean;
}>();
const emit = defineEmits<{ updated: [view: KeepAwakeView] }>();
const options: { value: KeepAwakeMode; label: string }[] = [
  { value: "display", label: "保持系统和屏幕唤醒" },
  { value: "system", label: "仅保持系统唤醒" },
  { value: "off", label: "关闭" },
];
const view = computed(() => props.luna.keep_awake);
const desiredMode = computed(() => view.value?.mode || "display");
const draft = ref<KeepAwakeMode>(desiredMode.value);
const saving = ref(false);
const saveError = ref("");
const refreshError = ref("");
const polling = ref(false);
const attempts = ref(0);
let mounted = true;
let saveRequest = 0;
let timer: ReturnType<typeof setTimeout> | undefined;
watch(desiredMode, (mode, previous) => {
  if (draft.value === previous) draft.value = mode;
});
watch(
  () => props.luna.id,
  () => {
    saveRequest++;
    saving.value = false;
    draft.value = desiredMode.value;
    saveError.value = "";
    refreshError.value = "";
  },
);
const changed = computed(() => draft.value !== desiredMode.value);
const current = computed(() => {
  const status = view.value?.status;
  return status &&
    status.mode === view.value?.mode &&
    status.revision === view.value?.revision
    ? status
    : undefined;
});
const confirmed = computed(() =>
  Boolean(
    current.value &&
    !current.value.reason &&
    (desiredMode.value === "off"
      ? !current.value.active
      : current.value.supported && current.value.active),
  ),
);
const unsupported = computed(() =>
  Boolean(
    current.value && desiredMode.value !== "off" && !current.value.supported,
  ),
);
const failed = computed(() => Boolean(current.value?.reason));
const canSave = computed(
  () => changed.value || failed.value || unsupported.value,
);
const pending = computed(() =>
  Boolean(
    view.value &&
    props.luna.online &&
    !props.luna.revoked &&
    !saving.value &&
    view.value.capable &&
    !confirmed.value &&
    !unsupported.value &&
    !failed.value,
  ),
);
const statusText = computed(() => {
  if (props.luna.revoked) return "设备已注销，无法应用或修改设置。";
  if (!view.value) return "Terra 未提供保持唤醒设置，请升级 Terra 后刷新。";
  if (!props.luna.online) return "设备离线，已保存的设置将在下一次连接时同步。";
  if (!view.value.capable)
    return "此设备尚不支持远程保持唤醒设置，请更新 Luna 客户端。";
  if (confirmed.value)
    return desiredMode.value === "off"
      ? "已关闭保持唤醒。"
      : "已生效：设备正在保持唤醒。";
  if (unsupported.value) return "此设备的系统不支持所选保持唤醒模式。";
  if (failed.value) return "设备未能应用此设置。";
  return attempts.value >= 5 && !polling.value
    ? "尚未收到设备确认，请稍后刷新状态。"
    : "等待设备应用已保存的设置…";
});
const reason = computed(
  () => props.luna.online && view.value?.capable && current.value?.reason,
);
const desiredLabel = computed(
  () => options.find((option) => option.value === desiredMode.value)?.label,
);

function clearPoll() {
  clearTimeout(timer);
  timer = undefined;
}
function schedulePoll() {
  clearPoll();
  if (!mounted || !pending.value || polling.value || attempts.value >= 5)
    return;
  timer = setTimeout(() => void poll(), 2000);
}
async function poll() {
  if (!mounted || !pending.value || polling.value) return;
  attempts.value++;
  polling.value = true;
  try {
    await refreshDevice();
  } finally {
    polling.value = false;
    schedulePoll();
  }
}
watch(
  () =>
    `${props.luna.id}:${view.value?.revision}:${view.value?.mode}:${props.luna.online}:${view.value?.capable}`,
  () => {
    attempts.value = 0;
    schedulePoll();
  },
  { immediate: true },
);
watch(pending, schedulePoll);
async function refreshDevice() {
  const lunaId = props.luna.id;
  const request = saveRequest;
  refreshError.value = "";
  try {
    await props.refresh();
  } catch (cause) {
    if (mounted && props.luna.id === lunaId && request === saveRequest)
      refreshError.value =
        cause instanceof Error ? cause.message : "无法刷新设备状态，请重试。";
  }
}
async function refreshStatus() {
  if (polling.value || props.refreshing) return;
  clearPoll();
  attempts.value = 0;
  polling.value = true;
  try {
    await refreshDevice();
  } finally {
    polling.value = false;
    schedulePoll();
  }
}
async function save() {
  if (!view.value || !canSave.value || saving.value || props.luna.revoked)
    return;
  const lunaId = props.luna.id;
  const request = ++saveRequest;
  const isCurrent = () =>
    mounted && request === saveRequest && props.luna.id === lunaId;
  saving.value = true;
  saveError.value = "";
  try {
    const updated = await updateLunaKeepAwake(lunaId, draft.value);
    if (!isCurrent()) return;
    emit("updated", updated);
    // Start a fresh read after saving so an older in-flight poll cannot replace
    // the acknowledged settings with a stale response in the parent page.
    await refreshDevice();
    await nextTick();
  } catch (cause) {
    if (isCurrent())
      saveError.value =
        cause instanceof Error ? cause.message : "保存失败，请重试。";
  } finally {
    if (isCurrent()) saving.value = false;
  }
}
onBeforeUnmount(() => {
  mounted = false;
  clearPoll();
});
</script>

<template>
  <div class="setting-row keep-awake-settings">
    <h2>保持唤醒</h2>
    <p>在线设备保存后立即应用，离线设备下次连接时同步。</p>
    <form class="keep-awake-form" @submit.prevent="save">
      <fieldset :disabled="saving || luna.revoked || !view">
        <legend class="sr-only">保持唤醒模式</legend>
        <label v-for="option in options" :key="option.value">
          <input
            v-model="draft"
            type="radio"
            :name="`keep-awake-${luna.id}`"
            :value="option.value"
          />
          {{ option.label }}
        </label>
      </fieldset>
      <p v-if="view" class="keep-awake-desired">已保存：{{ desiredLabel }}</p>
      <p class="keep-awake-status" role="status">{{ statusText }}</p>
      <p v-if="reason" class="keep-awake-reason">{{ reason }}</p>
      <p v-if="saveError" class="form-error" role="alert">{{ saveError }}</p>
      <p v-if="refreshError" class="form-error" role="alert">
        {{ refreshError }}
      </p>
      <div class="keep-awake-actions">
        <button
          class="button secondary"
          type="submit"
          :disabled="saving || luna.revoked || !view || !canSave"
        >
          {{
            saving
              ? "保存中…"
              : !changed && (failed || unsupported)
                ? "重试应用"
                : "保存设置"
          }}
        </button>
        <button
          class="text-button"
          type="button"
          :disabled="polling || refreshing"
          @click="refreshStatus"
        >
          {{ polling || refreshing ? "刷新中…" : "刷新状态" }}
        </button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.keep-awake-settings {
  display: block;
}
.keep-awake-form {
  margin-top: 16px;
}
fieldset {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 24px;
  margin: 0 0 16px;
  border: 0;
  padding: 0;
}
label {
  display: flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
}
input {
  width: 16px;
  height: 16px;
  margin: 0;
  padding: 0;
  accent-color: var(--primary);
}
fieldset:disabled label {
  cursor: not-allowed;
  color: var(--muted);
}
.keep-awake-reason {
  overflow-wrap: anywhere;
}
.keep-awake-actions {
  display: flex;
  align-items: center;
  gap: 16px;
  margin-top: 16px;
}
.keep-awake-settings .form-error {
  color: var(--danger);
}
</style>
