<script setup lang="ts">
import {
  ShieldCheck,
  FileText,
  FilePenLine,
  Terminal,
  Globe,
  Network,
  Monitor,
  AlertTriangle,
} from "lucide-vue-next";
import { ref, onMounted, computed, nextTick } from "vue";
import { useRoute } from "vue-router";
import { APIError, restoreSession, getCSRFToken } from "../api";
import BrandMark from "../components/BrandMark.vue";
import ValueField from "../components/ValueField.vue";
type Display = {
  client_name: string;
  project_name: string;
  project_id: string;
  resource: string;
  scopes: string[];
};
const route = useRoute();
const context = ref<Display | null>(null),
  checking = ref(true),
  needsPassword = ref(true),
  password = ref(""),
  error = ref(""),
  submitting = ref(false),
  decision = ref("allow"),
  form = ref<HTMLFormElement>();
try {
  const node = document.getElementById("mcpc-oauth-context");
  if (node) {
    const parsed = JSON.parse(node.textContent || "");
    if (
      typeof parsed.client_name === "string" &&
      typeof parsed.project_name === "string" &&
      Array.isArray(parsed.scopes)
    )
      context.value = parsed;
  }
} catch {
  context.value = null;
}
const fields = [
  "response_type",
  "client_id",
  "redirect_uri",
  "resource",
  "scope",
  "code_challenge",
  "code_challenge_method",
  "state",
];
const params = computed(() =>
  fields.flatMap((key) =>
    typeof route.query[key] === "string"
      ? [{ key, value: String(route.query[key]) }]
      : [],
  ),
);
const oauthError = computed(
  () =>
    (
      ({
        invalid_password: "密码不正确，请重试。",
        csrf_failed: "会话已更新，请重新确认授权。",
        server_error: "暂时无法完成授权，请稍后重试。",
        rate_limited: "请求过于频繁，请稍后重试。",
      }) as Record<string, string>
    )[String(route.query.error)] || "",
);
const labels: Record<
  string,
  { label: string; description: string; icon: unknown }
> = {
  "files.read": {
    label: "读取文件",
    description: "浏览、搜索和读取项目文件",
    icon: FileText,
  },
  "files.write": {
    label: "写入文件",
    description: "创建、修改和移动项目文件",
    icon: FilePenLine,
  },
  "commands.execute": {
    label: "执行命令",
    description: "以 Luna 所在系统用户的完整权限运行命令",
    icon: Terminal,
  },
  "computer.use": {
    label: "桌面操作",
    description:
      "截图并操作 Luna 当前用户的鼠标和键盘，权限覆盖整个桌面，不受挂载目录限制；需设备已登录桌面并授予系统权限",
    icon: Monitor,
  },
  "http.fetch": {
    label: "本地服务访问",
    description: "访问 Luna 托管进程提供的本地 HTTP 服务",
    icon: Globe,
  },
  "tunnels.manage": {
    label: "管理公开隧道",
    description: "为托管进程创建或关闭临时公网链接，持有链接的人可以访问该服务",
    icon: Network,
  },
};
async function check() {
  checking.value = true;
  error.value = "";
  try {
    await restoreSession();
    needsPassword.value = false;
  } catch (cause) {
    if (cause instanceof APIError && cause.status === 401)
      needsPassword.value = true;
    else error.value = "无法确认 Terra 会话，请检查连接后重试。";
  } finally {
    checking.value = false;
  }
}
async function submit(event: Event) {
  event.preventDefault();
  if (submitting.value || checking.value || error.value || !context.value)
    return;
  decision.value =
    (event as SubmitEvent).submitter?.getAttribute("value") === "deny"
      ? "deny"
      : "allow";
  submitting.value = true;
  await nextTick();
  form.value?.submit();
}
onMounted(check);
</script>
<template>
  <main class="public-page">
    <div class="public-brand"><BrandMark /></div>
    <section class="access-panel consent-panel">
      <div class="access-icon"><ShieldCheck :size="23" /></div>
      <template v-if="context"
        ><h1>允许「{{ context.client_name }}」访问项目？</h1>
        <div class="consent-resource">
          <span class="field-label">项目</span
          ><strong>{{ context.project_name }}</strong
          ><ValueField :value="context.resource" label="地址" />
          <details class="advanced-details">
            <summary>项目 ID</summary>
            <code class="full-value">{{ context.project_id }}</code>
          </details>
        </div>
        <section class="scope-list">
          <h2>申请的权限</h2>
          <div
            v-for="scope in context.scopes"
            :key="scope"
            class="scope-row"
            :class="{
              risky: scope === 'commands.execute' || scope === 'computer.use',
            }"
          >
            <component :is="labels[scope]?.icon || AlertTriangle" :size="20" />
            <div>
              <strong>{{ labels[scope]?.label || scope }}</strong>
              <p v-if="labels[scope]">{{ labels[scope].description }}</p>
            </div>
          </div>
        </section>
        <div v-if="checking" class="loading-panel compact" role="status">
          <span class="spinner" />正在检查登录状态…
        </div>
        <div v-else-if="error" class="error-banner" role="alert">
          <p>{{ error }}</p>
          <button class="button secondary" @click="check">重试</button>
        </div>
        <form
          v-else
          ref="form"
          class="access-form"
          method="post"
          action="/oauth/authorize"
          @submit="submit"
        >
          <input
            v-for="item in params"
            :key="item.key"
            type="hidden"
            :name="item.key"
            :value="item.value"
          /><input type="hidden" name="decision" :value="decision" /><input
            v-if="!needsPassword"
            type="hidden"
            name="csrf_token"
            :value="getCSRFToken()"
          />
          <div v-if="needsPassword" class="field">
            <label for="oauth-password">管理员密码</label
            ><input
              id="oauth-password"
              v-model="password"
              name="password"
              type="password"
              autocomplete="current-password"
              :readonly="submitting"
              placeholder="输入 Terra 管理员密码"
              required
            />
          </div>
          <p v-if="oauthError" class="form-error" role="alert">
            {{ oauthError }}
          </p>
          <div class="consent-actions">
            <button
              class="button secondary"
              type="submit"
              value="deny"
              formnovalidate
              :disabled="submitting"
            >
              取消授权</button
            ><button
              class="button primary"
              type="submit"
              value="allow"
              :disabled="submitting || (needsPassword && !password)"
            >
              {{
                submitting
                  ? "正在处理…"
                  : needsPassword
                    ? "验证并授权"
                    : "允许访问"
              }}
            </button>
          </div>
        </form>
        <p class="login-footnote">
          授权仅绑定到当前项目的 MCP 地址。
        </p></template
      ><template v-else
        ><h1>无法确认授权请求</h1>
        <p class="modal-note">请返回发起连接的应用，重新打开授权页面。</p>
        <RouterLink class="button secondary" to="/"
          >返回 Terra</RouterLink
        ></template
      >
    </section>
  </main>
</template>

<style scoped>
.scope-row > div {
  min-width: 0;
  overflow-wrap: anywhere;
}
.consent-panel > .modal-note {
  margin-block: 12px 20px;
}
@media (max-width: 767px) {
  #oauth-password {
    font-size: 16px;
  }
}
</style>
