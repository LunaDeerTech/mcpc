<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { Settings } from "lucide-vue-next";
import { getOAuthSettings, updateOAuthSettings } from "../api";
import type { OAuthSettings } from "../types";
import { usePageData } from "../composables/pageData";
import PageHeader from "../components/PageHeader.vue";
import LoadState from "../components/LoadState.vue";

const {
  data: settings,
  loading,
  error,
  refresh,
} = usePageData(getOAuthSettings);
const allowedHosts = ref("");
const saving = ref(false);
const saveError = ref("");
const saved = ref(false);

function lines(value: string) {
  return value
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
}
const draft = computed<OAuthSettings>(() => ({
  allowed_hosts: lines(allowedHosts.value),
}));
const changed = computed(
  () =>
    settings.value !== null &&
    JSON.stringify(draft.value.allowed_hosts) !==
      JSON.stringify(settings.value.allowed_hosts),
);

function resetDraft() {
  if (!settings.value) return;
  allowedHosts.value = settings.value.allowed_hosts.join("\n");
  saveError.value = "";
  saved.value = false;
}
watch(settings, resetDraft, { flush: "sync" });

async function save() {
  if (!settings.value || !changed.value || saving.value) return;
  saving.value = true;
  saveError.value = "";
  saved.value = false;
  try {
    settings.value = await updateOAuthSettings(draft.value);
    saved.value = true;
  } catch (cause) {
    saveError.value =
      cause instanceof Error ? cause.message : "保存失败，请重试。";
  } finally {
    saving.value = false;
  }
}
</script>

<template>
  <div class="page-stack">
    <PageHeader title="配置">
      <template #icon><Settings :size="24" /></template>
      <template #subtitle
        >管理 MCP 客户端的 OAuth 回调和浏览器跨域访问。</template
      >
    </PageHeader>
    <LoadState
      :loading="loading"
      :error="error"
      :has-data="settings !== null"
      @retry="refresh()"
    />
    <form
      v-if="settings"
      class="panel oauth-settings"
      :aria-busy="saving"
      @submit.prevent="save"
    >
      <div class="panel-heading">
        <div>
          <h2>OAuth 与 MCP 白名单</h2>
          <p>配置对所有项目生效，保存后立即用于后续连接。</p>
        </div>
      </div>
      <div class="panel-body oauth-settings-body">
        <div class="field">
          <label for="oauth-allowed-hosts">允许的域名或 IP</label>
          <p id="oauth-allowlist-help" class="settings-help">
            同一份白名单用于 OAuth 回调和浏览器跨域访问。每行填写一个域名或
            IP，例如 <code>example.com</code>。使用
            <code>*.example.com</code>
            允许其子域名，不包含根域名。请勿填写协议、端口或路径，最多 100 项。
          </p>
          <textarea
            id="oauth-allowed-hosts"
            v-model="allowedHosts"
            rows="8"
            spellcheck="false"
            autocapitalize="off"
            autocomplete="off"
            :disabled="saving"
            aria-describedby="oauth-allowlist-help oauth-allowlist-policy"
          />
          <p id="oauth-allowlist-policy" class="settings-help">
            连接必须使用 HTTPS；本机地址 <code>localhost</code>、
            <code>127.0.0.1</code> 和 <code>::1</code> 也可使用
            HTTP。允许任意端口，回调仍须与客户端登记的地址一致。清空此列表会阻止新的
            OAuth 注册、授权及浏览器跨域访问，已发放的令牌仍然有效。
          </p>
        </div>
        <p v-if="saveError" class="form-error" role="alert">{{ saveError }}</p>
        <p v-else-if="saved && !changed" class="success-banner" role="status">
          配置已保存并生效。
        </p>
        <div class="settings-actions">
          <span v-if="changed" class="settings-unsaved">有未保存的更改</span>
          <button
            type="button"
            class="button secondary"
            :disabled="saving || !changed"
            @click="resetDraft"
          >
            放弃更改
          </button>
          <button
            type="submit"
            class="button primary"
            :disabled="saving || !changed"
          >
            {{ saving ? "保存中…" : "保存配置" }}
          </button>
        </div>
      </div>
    </form>
  </div>
</template>

<style scoped>
.oauth-settings {
  max-width: 960px;
}
.oauth-settings-body {
  display: flex;
  flex-direction: column;
  gap: 28px;
}
.settings-help {
  color: var(--muted);
  font-size: 13px;
  line-height: 1.7;
  overflow-wrap: anywhere;
}
.oauth-settings textarea {
  min-height: 120px;
  resize: vertical;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 13px;
  line-height: 1.7;
}
.oauth-settings textarea:disabled {
  background: #f2f4f7;
  color: #667085;
}
.settings-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: 12px;
  padding-top: 4px;
}
.settings-unsaved {
  margin-right: auto;
  color: var(--muted);
  font-size: 13px;
}
@media (max-width: 420px) {
  .settings-actions {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 8px;
  }
  .settings-unsaved {
    grid-column: 1 / -1;
  }
  .settings-actions .button {
    min-height: 44px;
  }
}
@media (max-width: 767px) {
  .oauth-settings textarea {
    font-size: 16px;
  }
}
</style>
