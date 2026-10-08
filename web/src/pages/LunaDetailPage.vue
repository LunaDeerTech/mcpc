<script setup lang="ts">
import {
  Monitor,
  MoreHorizontal,
  Pencil,
  RotateCcw,
  ShieldOff,
  Trash2,
} from "lucide-vue-next";
import { ref, computed, watch, onMounted, onBeforeUnmount } from "vue";
import { useRoute, useRouter } from "vue-router";
import {
  APIError,
  listLunas,
  browseLuna,
  renameLuna,
  deleteLuna,
  rotateLunaToken,
  revokeLuna,
} from "../api";
import type { DirectoryResult, KeepAwakeView } from "../types";
import { usePageData } from "../composables/pageData";
import { lunaStatus, platform, dateTime, absolutePath } from "../format";
import PageHeader from "../components/PageHeader.vue";
import RefreshButton from "../components/RefreshButton.vue";
import LoadState from "../components/LoadState.vue";
import StatusBadge from "../components/StatusBadge.vue";
import InlineCopyValue from "../components/InlineCopyValue.vue";
import DirectoryContents from "../components/DirectoryContents.vue";
import AppModal from "../components/AppModal.vue";
import NameForm from "../components/NameForm.vue";
import EnrollmentModal from "../components/EnrollmentModal.vue";
import CopyButton from "../components/CopyButton.vue";
import CommandPlatformPicker from "../components/CommandPlatformPicker.vue";
import LunaKeepAwakeSettings from "../components/LunaKeepAwakeSettings.vue";
import { useToast } from "../composables/toast";
const route = useRoute(),
  router = useRouter(),
  { show } = useToast();
const id = computed(() => String(route.params.id));
const {
  data: luna,
  loading,
  error,
  updated,
  refresh,
} = usePageData(async () => {
  const item = (await listLunas()).find((l) => l.id === id.value);
  if (!item) throw new APIError("设备不存在", "NOT_FOUND", 404);
  return item;
}, id);
function keepAwakeUpdated(view: KeepAwakeView) {
  if (luna.value) luna.value = { ...luna.value, keep_awake: view };
}
const renameOpen = ref(false),
  name = ref(""),
  renameError = ref(""),
  deleteOpen = ref(false),
  deleteError = ref(""),
  saving = ref(false),
  menu = ref<HTMLDetailsElement>();
function closeMenu() {
  if (menu.value) menu.value.open = false;
}
function outside(e: MouseEvent) {
  if (menu.value && !menu.value.contains(e.target as Node)) closeMenu();
}
onMounted(() => document.addEventListener("click", outside));
onBeforeUnmount(() => document.removeEventListener("click", outside));
async function rename() {
  if (saving.value || !name.value.trim()) return;
  saving.value = true;
  renameError.value = "";
  try {
    await renameLuna(id.value, name.value.trim());
    renameOpen.value = false;
    show("Luna 名称已更新", "success");
    await refresh();
  } catch (cause) {
    renameError.value =
      cause instanceof Error ? cause.message : "重命名失败，请重试。";
  } finally {
    saving.value = false;
  }
}
async function destroy() {
  if (saving.value) return;
  saving.value = true;
  deleteError.value = "";
  try {
    await deleteLuna(id.value);
    await router.push("/lunas");
  } catch (cause) {
    deleteError.value =
      cause instanceof Error ? cause.message : "删除失败，请重试。";
  } finally {
    saving.value = false;
  }
}
const path = ref(""),
  directory = ref<DirectoryResult | null>(null),
  browseLoading = ref(false),
  browseError = ref(""),
  updateOpen = ref(false),
  rotateOpen = ref(false),
  revokeOpen = ref(false),
  actionLoading = ref(false),
  actionError = ref(""),
  token = ref<{
    token: string;
    install_command: string;
    windows_install_command?: string;
  } | null>(null);
const updateTarget = ref<"unix" | "windows">("unix");
watch(updateOpen, (open) => {
  if (open)
    updateTarget.value = luna.value?.os === "windows" ? "windows" : "unix";
});
const updateCommand = computed(() => {
  const device = luna.value;
  if (!device) return "";
  const command =
    updateTarget.value === "windows"
      ? device.windows_update_command
      : device.unix_update_command;
  if (command) return command;
  const legacy = device.update_command || "";
  if (updateTarget.value === "windows") {
    return device.os === "windows" && !/^\s*curl\b/i.test(legacy) ? legacy : "";
  }
  return !device.os || device.os === "darwin" || device.os === "linux"
    ? legacy
    : "";
});
let request = 0;
async function browse() {
  if (!luna.value || browseLoading.value) return;
  if (!absolutePath(path.value, luna.value.os)) {
    browseError.value = "请输入设备上的绝对路径。";
    return;
  }
  const current = ++request;
  browseLoading.value = true;
  browseError.value = "";
  directory.value = null;
  try {
    const result = await browseLuna(id.value, path.value.trim());
    if (current === request) directory.value = result;
  } catch (cause) {
    browseError.value =
      cause instanceof Error ? cause.message : "无法读取目录，请重试。";
  } finally {
    browseLoading.value = false;
  }
}
async function action(kind: "rotate" | "revoke") {
  if (actionLoading.value) return;
  actionLoading.value = true;
  actionError.value = "";
  try {
    if (kind === "rotate") {
      token.value = await rotateLunaToken(id.value);
      rotateOpen.value = false;
      await refresh();
    } else {
      await revokeLuna(id.value);
      await router.push("/lunas");
    }
  } catch (cause) {
    actionError.value =
      cause instanceof Error ? cause.message : "操作失败，请重试。";
  } finally {
    actionLoading.value = false;
  }
}
</script>
<template>
  <div class="page-stack">
    <PageHeader
      :title="luna?.name || 'Luna 详情'"
      back="/lunas"
      back-label="Luna"
      ><template #icon
        ><span class="resource-icon"><Monitor :size="22" /></span></template
      ><template v-if="luna" #status
        ><StatusBadge v-bind="lunaStatus(luna)" /></template
      ><template v-if="luna" #subtitle
        ><InlineCopyValue :value="luna.id" /></template
      ><RefreshButton :loading="loading" @click="refresh()" />
      <details
        v-if="luna"
        ref="menu"
        class="action-menu"
        @keydown.esc.stop="closeMenu"
      >
        <summary class="button secondary" aria-label="更多 Luna 操作">
          <MoreHorizontal :size="18" />更多
        </summary>
        <div class="menu-popover">
          <button
            @click="
              closeMenu();
              name = luna.name;
              renameError = '';
              renameOpen = true;
            "
          >
            <Pencil :size="16" />重命名</button
          ><button
            class="danger-text"
            @click="
              closeMenu();
              deleteError = '';
              deleteOpen = true;
            "
          >
            <Trash2 :size="16" />删除 Luna
          </button>
        </div>
      </details></PageHeader
    ><LoadState
      :loading="loading"
      :error="error"
      :has-data="Boolean(luna)"
      :updated="updated"
      @retry="refresh()"
    />
    <template v-if="luna"
      ><section class="panel device-info">
        <dl>
          <div>
            <dt>平台</dt>
            <dd>
              {{ platform(luna)
              }}<small>{{
                [luna.os, luna.arch].filter(Boolean).join(" / ") || "尚未上报"
              }}</small>
            </dd>
          </div>
          <div>
            <dt>客户端版本</dt>
            <dd class="version-value">
              <span>{{ luna.version || "未上报" }}</span>
              <button
                class="text-button"
                type="button"
                aria-haspopup="dialog"
                aria-label="更新 Luna 客户端"
                @click="updateOpen = true"
              >
                更新
              </button>
            </dd>
          </div>
          <div>
            <dt>最近心跳</dt>
            <dd>{{ dateTime(luna.last_seen) }}</dd>
          </div>
        </dl>
      </section>
      <section class="panel">
        <header class="panel-heading">
          <div>
            <h2>查看目录内容</h2>
            <p>输入此设备上的绝对路径，查看目录中的文件和文件夹。</p>
          </div>
        </header>
        <div class="panel-body stack">
          <div v-if="!luna.online || luna.revoked" class="notice">
            <span>{{
              luna.revoked
                ? "此设备已注销，无法继续访问。"
                : "设备尚未在线，请先启动 Luna 客户端。"
            }}</span
            ><button
              v-if="!luna.revoked"
              class="button secondary small"
              :disabled="loading"
              @click="refresh()"
            >
              刷新状态
            </button>
          </div>
          <form class="browse-form" @submit.prevent="browse">
            <div class="field">
              <label for="browse-path">绝对路径</label
              ><input
                id="browse-path"
                v-model="path"
                :placeholder="
                  luna.os === 'windows'
                    ? 'C:\\Users\\your-name\\Projects'
                    : luna.os === 'linux'
                      ? '/home/user/projects'
                      : '/Users/your-name/Projects'
                "
                :disabled="browseLoading || !luna.online || luna.revoked"
                :aria-invalid="Boolean(browseError)"
                aria-describedby="browse-error"
              />
            </div>
            <button
              class="button primary"
              :disabled="
                browseLoading || !luna.online || luna.revoked || !path.trim()
              "
            >
              {{ browseLoading ? "读取中…" : "查看内容" }}
            </button>
          </form>
          <p
            v-if="browseError"
            id="browse-error"
            class="form-error"
            role="alert"
          >
            {{ browseError }}
          </p>
          <div v-if="browseLoading" class="loading-panel compact" role="status">
            <span class="spinner" />正在读取目录…
          </div>
          <DirectoryContents v-if="directory" :result="directory" />
        </div>
      </section>
      <section class="panel settings-panel">
        <LunaKeepAwakeSettings
          :key="luna.id"
          :luna="luna"
          :refresh="refresh"
          :refreshing="loading"
          @updated="keepAwakeUpdated"
        />
        <div class="setting-row">
          <div>
            <h2>设备凭据</h2>
            <p>轮换后当前设备会立即断开，需要重新运行安装命令完成注册。</p>
          </div>
          <button
            class="button secondary"
            :disabled="luna.revoked"
            @click="
              actionError = '';
              rotateOpen = true;
            "
          >
            <RotateCcw :size="16" />轮换设备凭据
          </button>
        </div>
        <div class="setting-row">
          <div>
            <h2>注销设备</h2>
            <p>断开 Luna 连接，关联挂载将无法访问。</p>
          </div>
          <button
            class="button danger"
            :disabled="luna.revoked"
            @click="
              actionError = '';
              revokeOpen = true;
            "
          >
            <ShieldOff :size="16" />注销 Luna
          </button>
        </div>
      </section></template
    >
    <AppModal
      :open="updateOpen"
      :title="`更新 Luna 客户端 · ${luna?.name || ''}`"
      wide
      @close="updateOpen = false"
      ><div class="stack">
        <CommandPlatformPicker v-model="updateTarget" name="update-platform">
          <p>
            在目标设备的{{
              updateTarget === "windows" ? " PowerShell " : "终端"
            }}运行以下命令。更新会保留现有 Luna 身份，不需要重新注册。
          </p>
          <p v-if="!updateCommand" class="error-banner" role="alert">
            Terra 未提供此系统的更新命令。请升级 Terra 并刷新页面后重试。
          </p>
          <div v-else class="command-block">
            <div class="command-heading">
              <strong>更新命令</strong
              ><CopyButton
                :key="updateCommand"
                :value="updateCommand"
                label="复制命令"
                @copied="show('更新命令已复制', 'success')"
              />
            </div>
            <code tabindex="0">{{ updateCommand }}</code>
          </div>
          <p v-if="updateCommand" class="muted">
            {{
              updateTarget === "windows"
                ? "请使用安装 Luna 时的 Windows 用户运行。命令会下载最新客户端并重新启动后台进程；重新登录后需手动启动。"
                : "命令会下载当前平台的最新 Luna 客户端并重启对应的用户级服务。"
            }}
          </p>
        </CommandPlatformPicker>
      </div>
      <template #footer
        ><div class="modal-actions">
          <button class="button primary" @click="updateOpen = false">
            完成
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="rotateOpen"
      :title="`轮换设备凭据 · ${luna?.name || ''}`"
      :busy="actionLoading"
      @close="rotateOpen = false"
      ><p>
        当前 Luna 会立即断开，现有设备凭据永久失效。确认后请在 15
        分钟内于目标设备运行新的安装命令重新注册；Luna ID 和项目挂载不会改变。
      </p>
      <p v-if="actionError" class="form-error" role="alert">
        {{ actionError }}
      </p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="actionLoading"
            @click="rotateOpen = false"
          >
            取消</button
          ><button
            class="button primary"
            :disabled="actionLoading"
            @click="action('rotate')"
          >
            {{ actionLoading ? "轮换中…" : "确认轮换" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="revokeOpen"
      :title="`注销 Luna · ${luna?.name || ''}`"
      :busy="actionLoading"
      @close="revokeOpen = false"
      ><p>注销后设备会立即断开，关联挂载将无法访问。此操作不可撤销。</p>
      <p v-if="actionError" class="form-error" role="alert">
        {{ actionError }}
      </p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="actionLoading"
            @click="revokeOpen = false"
          >
            取消</button
          ><button
            class="button danger"
            :disabled="actionLoading"
            @click="action('revoke')"
          >
            {{ actionLoading ? "注销中…" : "确认注销" }}
          </button>
        </div></template
      ></AppModal
    ><AppModal
      :open="renameOpen"
      title="重命名 Luna"
      :busy="saving"
      @close="renameOpen = false"
      ><NameForm
        id="rename-luna"
        v-model="name"
        label="Luna 名称"
        :maxlength="100"
        :busy="saving"
        :error="renameError"
        @submit="rename"
        ><small>重命名不会改变 Luna ID。</small></NameForm
      ><template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="saving"
            @click="renameOpen = false"
          >
            取消</button
          ><button
            class="button primary"
            type="submit"
            form="rename-luna"
            :disabled="saving || !name.trim() || name.trim() === luna?.name"
          >
            {{ saving ? "保存中…" : "保存名称" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="deleteOpen"
      title="删除 Luna"
      :busy="saving"
      @close="deleteOpen = false"
      ><p class="delete-target">{{ luna?.name }}</p>
      <p>
        删除后，Luna
        的设备记录和注册令牌会永久移除，在线连接也会被断开；如仍有关联项目挂载，需要先移除挂载。此操作不可撤销。
      </p>
      <p v-if="deleteError" class="form-error" role="alert">
        {{ deleteError }}
      </p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="saving"
            @click="deleteOpen = false"
          >
            取消</button
          ><button class="button danger" :disabled="saving" @click="destroy">
            {{ saving ? "删除中…" : "删除 Luna" }}
          </button>
        </div></template
      ></AppModal
    ><EnrollmentModal
      :result="token"
      :name="luna?.name || ''"
      :luna-id="id"
      :target-os="luna?.os"
      @close="token = null"
    />
  </div>
</template>
