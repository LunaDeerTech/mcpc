<script setup lang="ts">
import {
  ChevronLeft,
  ChevronRight,
  FolderKanban,
  Plus,
  MoreHorizontal,
  Pencil,
  Trash2,
  FolderOpen,
  KeyRound,
} from "lucide-vue-next";
import { computed, ref, watch, onMounted, onBeforeUnmount } from "vue";
import { useRoute, useRouter } from "vue-router";
import {
  APIError,
  listProjects,
  listMounts,
  listLunas,
  addMount,
  updateMount,
  deleteMount,
  renameProject,
  deleteProject,
  getMCPToken,
  issueMCPToken,
  revokeMCPToken,
  browseLuna,
  listTunnels,
  closeTunnel,
  deleteTunnel,
} from "../api";
import type { MCPTokenResult, Mount, DirectoryResult, Tunnel } from "../types";
import { usePageData } from "../composables/pageData";
import {
  initialPermissions,
  hasPermission,
  absolutePath,
  mountAliasFromPath,
  platform,
  lunaStatus,
  dateTime,
} from "../format";
import PageHeader from "../components/PageHeader.vue";
import RefreshButton from "../components/RefreshButton.vue";
import LoadState from "../components/LoadState.vue";
import EmptyState from "../components/EmptyState.vue";
import ValueField from "../components/ValueField.vue";
import InlineCopyValue from "../components/InlineCopyValue.vue";
import StatusBadge from "../components/StatusBadge.vue";
import AppModal from "../components/AppModal.vue";
import AppSelect from "../components/AppSelect.vue";
import NameForm from "../components/NameForm.vue";
import PermissionFields from "../components/PermissionFields.vue";
import PermissionChips from "../components/PermissionChips.vue";
import DirectoryContents from "../components/DirectoryContents.vue";
import { useToast } from "../composables/toast";
const route = useRoute(),
  router = useRouter(),
  { show } = useToast();
const id = computed(() => String(route.params.id));
const { data, loading, error, updated, refresh } = usePageData(async () => {
  const [projects, mounts, lunas, mcpToken] = await Promise.all([
    listProjects(),
    listMounts(id.value),
    listLunas(),
    getMCPToken(id.value),
  ]);
  const project = projects.find((p) => p.id === id.value);
  if (!project) throw new APIError("项目不存在", "NOT_FOUND", 404);
  return { project, mounts, lunas, mcpToken };
}, id);
const tunnelPage = ref(1),
  tunnelKey = computed(() => `${id.value}|${tunnelPage.value}`);
const {
  data: tunnelData,
  loading: tunnelLoading,
  error: tunnelError,
  updated: tunnelUpdated,
  refresh: refreshTunnels,
} = usePageData(() => listTunnels(id.value, tunnelPage.value), tunnelKey);
watch(id, () => {
  if (tunnelPage.value !== 1) tunnelPage.value = 1;
});
async function refreshAll() {
  await Promise.all([refresh(), refreshTunnels()]);
}
const online = computed(
    () => data.value?.lunas.filter((l) => l.online && !l.revoked) || [],
  ),
  options = computed(() =>
    online.value.map((l) => ({
      value: l.id,
      label: `${l.name} · ${platform(l)}`,
    })),
  );
const onlineMount = (m: Mount) =>
  Boolean(
    data.value?.lunas.some((l) => l.id === m.luna_id && l.online && !l.revoked),
  );
const statusMount = (m: Mount) => {
  const l = data.value?.lunas.find((l) => l.id === m.luna_id);
  return l ? lunaStatus(l) : { label: "设备不可用", tone: "neutral" as const };
};
const executeCount = computed(
  () => data.value?.mounts.filter((m) => m.execute).length || 0,
);
const aliasCounts = computed(() => {
  const counts = new Map<string, number>();
  for (const mount of data.value?.mounts || []) {
    counts.set(mount.alias, (counts.get(mount.alias) || 0) + 1);
  }
  return counts;
});
const duplicateAlias = (mount: Mount) =>
  (aliasCounts.value.get(mount.alias) || 0) > 1;
const addOpen = ref(false),
  lunaID = ref(""),
  path = ref(""),
  alias = ref(""),
  description = ref(""),
  aliasTouched = ref(false),
  derivedAlias = ref(""),
  permissions = ref(initialPermissions()),
  pathError = ref(""),
  addError = ref(""),
  saving = ref(false);
const selected = computed(() =>
  online.value.find((l) => l.id === lunaID.value),
);
watch(path, (value) => {
  const next = mountAliasFromPath(value);
  if (
    !aliasTouched.value ||
    !alias.value.trim() ||
    alias.value === derivedAlias.value
  ) {
    alias.value = next;
  }
  derivedAlias.value = next;
});
function openAdd() {
  lunaID.value = online.value[0]?.id || "";
  path.value = "";
  alias.value = "";
  description.value = "";
  aliasTouched.value = false;
  derivedAlias.value = "";
  permissions.value = initialPermissions();
  pathError.value = "";
  addError.value = "";
  addOpen.value = true;
}
async function submitAdd() {
  if (saving.value) return;
  pathError.value = "";
  addError.value = "";
  if (!selected.value) {
    addError.value = "请选择在线 Luna。";
    return;
  }
  if (!absolutePath(path.value, selected.value.os)) {
    pathError.value = "请输入设备上的绝对路径。";
    return;
  }
  if (!hasPermission(permissions.value)) {
    addError.value = "请至少选择一项访问权限。";
    return;
  }
  saving.value = true;
  try {
    await addMount(id.value, {
      luna_id: lunaID.value,
      path: path.value.trim(),
      alias: alias.value.trim() || mountAliasFromPath(path.value),
      description: description.value.trim(),
      ...permissions.value,
    });
    addOpen.value = false;
    show("挂载已添加", "success");
    await refresh();
  } catch (cause) {
    addError.value =
      cause instanceof Error ? cause.message : "添加挂载失败，请重试。";
  } finally {
    saving.value = false;
  }
}
const editMount = ref<Mount | null>(null),
  editAlias = ref(""),
  editDescription = ref(""),
  editPermissions = ref(initialPermissions()),
  editError = ref(""),
  editBusy = ref(false),
  removeOpen = ref(false);
const editChanged = computed(() =>
  Boolean(
    editMount.value &&
    (editAlias.value !== editMount.value.alias ||
      editDescription.value !== editMount.value.description ||
      (
        [
          "read",
          "write",
          "execute",
          "http_fetch",
          "tunnel",
          "computer_use",
        ] as const
      ).some((k) => editPermissions.value[k] !== editMount.value![k])),
  ),
);
function openEdit(m: Mount) {
  editMount.value = m;
  editAlias.value = m.alias;
  editDescription.value = m.description;
  editPermissions.value = {
    read: m.read,
    write: m.write,
    execute: m.execute,
    http_fetch: m.http_fetch,
    tunnel: m.tunnel,
    computer_use: m.computer_use,
  };
  editError.value = "";
  removeOpen.value = false;
}
async function saveEdit() {
  if (!editMount.value || editBusy.value || !editChanged.value) return;
  editBusy.value = true;
  editError.value = "";
  try {
    await updateMount(id.value, editMount.value.id, {
      alias: editAlias.value.trim(),
      description: editDescription.value.trim(),
      ...editPermissions.value,
    });
    editMount.value = null;
    show("挂载信息已保存", "success");
    await refresh();
  } catch (cause) {
    editError.value =
      cause instanceof Error ? cause.message : "保存失败，请重试。";
  } finally {
    editBusy.value = false;
  }
}
async function remove() {
  if (!editMount.value || editBusy.value) return;
  editBusy.value = true;
  editError.value = "";
  try {
    await deleteMount(id.value, editMount.value.id);
    removeOpen.value = false;
    editMount.value = null;
    show("挂载已移除", "success");
    await refresh();
  } catch (cause) {
    editError.value =
      cause instanceof Error ? cause.message : "移除失败，请重试。";
  } finally {
    editBusy.value = false;
  }
}
const renameOpen = ref(false),
  name = ref(""),
  renameError = ref(""),
  deleteOpen = ref(false),
  deleteError = ref(""),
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
    await renameProject(id.value, name.value.trim());
    renameOpen.value = false;
    show("项目名称已更新", "success");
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
    await deleteProject(id.value);
    await router.push("/projects");
  } catch (cause) {
    deleteError.value =
      cause instanceof Error ? cause.message : "删除失败，请重试。";
  } finally {
    saving.value = false;
  }
}
const tokenModalOpen = ref(false),
  tokenRevokeOpen = ref(false),
  tokenResult = ref<MCPTokenResult | null>(null),
  tokenError = ref(""),
  tokenBusy = ref(false),
  connectionMode = ref<"bearer" | "oauth">("bearer"),
  tokenModalTitle = computed(() =>
    tokenResult.value
      ? "Bearer 令牌已生成"
      : data.value?.mcpToken.active
        ? "轮换 Bearer 令牌"
        : "生成 Bearer 令牌",
  );
function toggleConnectionMode() {
  connectionMode.value = connectionMode.value === "bearer" ? "oauth" : "bearer";
}
function openTokenModal() {
  tokenResult.value = null;
  tokenError.value = "";
  tokenModalOpen.value = true;
}
function closeTokenModal() {
  if (tokenBusy.value) return;
  tokenModalOpen.value = false;
  tokenResult.value = null;
  tokenError.value = "";
}
async function createMCPToken() {
  if (tokenBusy.value) return;
  tokenBusy.value = true;
  tokenError.value = "";
  try {
    tokenResult.value = await issueMCPToken(id.value);
    await refresh();
  } catch (cause) {
    tokenError.value =
      cause instanceof Error ? cause.message : "生成令牌失败，请重试。";
  } finally {
    tokenBusy.value = false;
  }
}
function openTokenRevoke() {
  tokenError.value = "";
  tokenRevokeOpen.value = true;
}
function closeTokenRevoke() {
  if (tokenBusy.value) return;
  tokenRevokeOpen.value = false;
  tokenError.value = "";
}
async function revokeProjectMCPToken() {
  if (tokenBusy.value) return;
  tokenBusy.value = true;
  tokenError.value = "";
  try {
    await revokeMCPToken(id.value);
    tokenRevokeOpen.value = false;
    show("Bearer 令牌已撤销", "success");
    await refresh();
  } catch (cause) {
    tokenError.value =
      cause instanceof Error ? cause.message : "撤销令牌失败，请重试。";
  } finally {
    tokenBusy.value = false;
  }
}
const browseMount = ref<Mount | null>(null),
  result = ref<DirectoryResult | null>(null),
  browseError = ref(""),
  browseBusy = ref(false);
let browseVersion = 0;
async function browse(m: Mount) {
  browseMount.value = m;
  result.value = null;
  browseError.value = "";
  browseBusy.value = true;
  const version = ++browseVersion;
  try {
    const value = await browseLuna(m.luna_id, m.path);
    if (version === browseVersion) result.value = value;
  } catch (cause) {
    if (version === browseVersion)
      browseError.value =
        cause instanceof Error ? cause.message : "无法读取目录，请重试。";
  } finally {
    if (version === browseVersion) browseBusy.value = false;
  }
}
function closeBrowse() {
  browseVersion++;
  browseMount.value = null;
  result.value = null;
  browseBusy.value = false;
}
const closingTunnel = ref(""),
  deletingTunnel = ref(""),
  deleteTunnelTarget = ref<Tunnel | null>(null),
  tunnelDeleteError = ref("");
const tunnelActionBusy = computed(() =>
  Boolean(closingTunnel.value || deletingTunnel.value),
);
function tunnelStatus(tunnel: Tunnel) {
  return {
    label:
      tunnel.status === "active"
        ? "可访问"
        : tunnel.status === "offline"
          ? "Luna 离线"
          : tunnel.status === "expired"
            ? "已过期"
            : "已关闭",
    tone:
      tunnel.status === "active"
        ? ("success" as const)
        : tunnel.status === "offline"
          ? ("neutral" as const)
          : ("danger" as const),
  };
}
async function closePublicTunnel(tunnelId: string) {
  if (tunnelActionBusy.value) return;
  closingTunnel.value = tunnelId;
  try {
    await closeTunnel(id.value, tunnelId);
    show("公网隧道已关闭", "success");
    await refreshTunnels();
  } catch (cause) {
    show(cause instanceof Error ? cause.message : "关闭隧道失败", "danger");
  } finally {
    closingTunnel.value = "";
  }
}
function openDeleteTunnel(tunnel: Tunnel) {
  if (tunnelActionBusy.value) return;
  tunnelDeleteError.value = "";
  deleteTunnelTarget.value = tunnel;
}
function closeDeleteTunnel() {
  if (deletingTunnel.value) return;
  deleteTunnelTarget.value = null;
  tunnelDeleteError.value = "";
}
async function destroyTunnel() {
  const target = deleteTunnelTarget.value;
  if (!target || tunnelActionBusy.value) return;
  deletingTunnel.value = target.tunnel_id;
  tunnelDeleteError.value = "";
  try {
    await deleteTunnel(id.value, target.tunnel_id);
    deleteTunnelTarget.value = null;
    show("公网隧道已删除", "success");
    await refreshTunnels();
    if (
      tunnelData.value &&
      tunnelPage.value > 1 &&
      tunnelData.value.items.length === 0
    ) {
      tunnelPage.value = Math.max(
        1,
        Math.ceil(tunnelData.value.total / tunnelData.value.page_size),
      );
    }
  } catch (cause) {
    tunnelDeleteError.value =
      cause instanceof Error ? cause.message : "删除隧道失败，请重试。";
  } finally {
    deletingTunnel.value = "";
  }
}
</script>
<template>
  <div class="page-stack">
    <PageHeader
      :title="data?.project.name || '项目详情'"
      back="/projects"
      back-label="项目"
      ><template #icon
        ><span class="resource-icon purple"
          ><FolderKanban :size="22" /></span></template
      ><template v-if="data" #subtitle><InlineCopyValue :value="id" /></template
      ><RefreshButton :loading="loading || tunnelLoading" @click="refreshAll" />
      <details
        v-if="data"
        ref="menu"
        class="action-menu"
        @keydown.esc.stop="closeMenu"
      >
        <summary class="button secondary" aria-label="更多项目操作">
          <MoreHorizontal :size="18" />更多
        </summary>
        <div class="menu-popover">
          <button
            @click="
              closeMenu();
              name = data.project.name;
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
            <Trash2 :size="16" />删除项目
          </button>
        </div>
      </details></PageHeader
    >
    <LoadState
      :loading="loading"
      :error="error"
      :has-data="Boolean(data)"
      :updated="updated"
      @retry="refreshAll"
    />
    <template v-if="data"
      ><section class="endpoint-panel connection-panel">
        <div class="endpoint-heading connection-panel-heading">
          <div>
            <h2>
              配置客户端连接（{{
                connectionMode === "bearer" ? "Bearer" : "OAuth"
              }}）
            </h2>
            <p>根据客户端支持的认证方式选择连接配置。</p>
          </div>
          <button
            class="button secondary small connection-mode-toggle"
            type="button"
            :aria-pressed="connectionMode === 'oauth'"
            @click="toggleConnectionMode"
          >
            {{
              connectionMode === "bearer"
                ? "使用 OAuth 连接"
                : "使用 Bearer Token 连接"
            }}
          </button>
        </div>
        <div class="connection-mode-body">
          <p class="connection-description">
            {{
              connectionMode === "bearer"
                ? "适用于支持固定 Authorization: Bearer 请求头或 Bearer/API key 字段的 MCP 客户端。"
                : "适用于支持 OAuth 2.1/PKCE 的 MCP 客户端。客户端会通过项目 MCP 地址自动发现授权端点并完成登录授权，无需手动填写令牌。"
            }}
          </p>
          <div class="connection-endpoint">
            <span class="connection-field-label">项目 MCP 地址</span>
            <div class="endpoint-value-row">
              <code>{{ data.project.mcp_url }}</code>
              <InlineCopyValue
                class="endpoint-copy-action"
                :value="data.project.mcp_url"
                copy-label="复制地址"
                copied-label="已复制"
              />
            </div>
          </div>
          <template v-if="connectionMode === 'bearer'">
            <div class="endpoint-actions">
              <button class="button primary" @click="openTokenModal">
                <KeyRound :size="17" />
                {{ data.mcpToken.active ? "轮换令牌" : "生成令牌" }}
              </button>
              <button
                v-if="data.mcpToken.active"
                class="button danger small"
                @click="openTokenRevoke"
              >
                撤销令牌
              </button>
            </div>
            <div v-if="data.mcpToken.active" class="connection-token-meta">
              <StatusBadge label="Bearer token 已启用" tone="success" />
              <small
                v-if="data.mcpToken.created_at"
                class="connection-created-at"
              >
                令牌生成于 {{ dateTime(data.mcpToken.created_at) }}
              </small>
            </div>
            <p v-else class="connection-note">
              尚未生成 Bearer token；点击“生成令牌”后，将在确认窗口中显示一次。
            </p>
          </template>
        </div>
      </section>
      <section class="panel">
        <header class="panel-heading">
          <h2>
            挂载目录 <span class="muted">· {{ data.mounts.length }}</span>
          </h2>
          <button v-if="data.mounts.length" class="button primary" @click="openAdd">
            <Plus :size="17" />添加挂载
          </button>
        </header>
        <div v-if="data.mounts.length" class="table-wrap">
          <table class="data-table responsive-table mounts-table">
            <thead>
              <tr>
                <th>目录与设备</th>
                <th>连接状态</th>
                <th>访问权限</th>
                <th><span class="sr-only">操作</span></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="mount in data.mounts" :key="mount.id">
                <td class="name-cell">
                  <strong class="mount-alias">{{ mount.alias }}</strong>
                  <small
                    v-if="duplicateAlias(mount)"
                    class="mount-duplicate-note"
                    >别名重复，请以设备和路径区分</small
                  >
                  <p v-if="mount.description" class="mount-description">
                    {{ mount.description }}
                  </p>
                  <RouterLink
                    class="text-link"
                    :to="`/lunas/${mount.luna_id}`"
                    >{{ mount.luna_name }}</RouterLink
                  ><small v-if="duplicateAlias(mount)" class="mount-device-id"
                    >设备 ID · <code>{{ mount.luna_id }}</code></small
                  ><InlineCopyValue
                    class="mount-path-value"
                    :value="mount.path"
                    tooltip
                  />
                </td>
                <td class="status-cell">
                  <StatusBadge v-bind="statusMount(mount)" />
                </td>
                <td class="permissions-cell">
                  <PermissionChips :permissions="mount" />
                </td>
                <td class="action-cell">
                  <div class="row-actions">
                    <button
                      class="button secondary small"
                      :disabled="!onlineMount(mount)"
                      :title="
                        !onlineMount(mount)
                          ? '设备未在线，暂时无法查看内容'
                          : undefined
                      "
                      @click="browse(mount)"
                    >
                      <FolderOpen :size="15" />查看内容</button
                    ><button
                      class="button secondary small"
                      @click="openEdit(mount)"
                    >
                      编辑
                    </button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <EmptyState
          v-else
          title="添加第一个目录"
          :description="
            online.length
              ? '为项目连接一个 Luna 上的目录，设置需要开放的权限。'
              : '目前没有在线 Luna，请先连接设备。'
          "
          ><button v-if="online.length" class="button primary" @click="openAdd">
            添加挂载</button
          ><RouterLink v-else class="button primary" to="/lunas"
            >前往 Luna</RouterLink
          ></EmptyState
        >
      </section>
      <section class="panel">
        <header class="panel-heading">
          <h2>
            公网隧道
            <span v-if="tunnelData" class="muted"
              >· {{ tunnelData.total }}</span
            >
          </h2>
        </header>
        <LoadState
          :loading="tunnelLoading"
          :error="tunnelError"
          :has-data="Boolean(tunnelData)"
          :updated="tunnelUpdated"
          @retry="refreshTunnels"
        />
        <template v-if="tunnelData">
          <div v-if="tunnelData.items.length" class="table-wrap">
            <table class="data-table responsive-table tunnels-table">
              <thead>
                <tr>
                  <th>地址</th>
                  <th>状态</th>
                  <th>目标</th>
                  <th>到期时间</th>
                  <th><span class="sr-only">操作</span></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="tunnel in tunnelData.items" :key="tunnel.tunnel_id">
                  <td class="name-cell">
                    <a
                      class="text-link tunnel-address"
                      :href="tunnel.url"
                      target="_blank"
                      rel="noreferrer"
                      >{{ tunnel.url }}</a
                    >
                    <ValueField :value="tunnel.tunnel_id" label="ID" compact />
                  </td>
                  <td class="status-cell">
                    <StatusBadge v-bind="tunnelStatus(tunnel)" />
                  </td>
                  <td class="tunnel-target-cell">
                    <span class="tunnel-field-label">目标进程</span>
                    <code>{{ tunnel.process_id }}</code
                    ><br /><small>127.0.0.1:{{ tunnel.port }}</small>
                  </td>
                  <td class="time-cell">
                    <span class="tunnel-field-label">到期时间</span>
                    <time :datetime="tunnel.expires_at">{{ dateTime(tunnel.expires_at) }}</time>
                  </td>
                  <td class="action-cell">
                    <div class="row-actions">
                      <button
                        v-if="
                          tunnel.status === 'active' ||
                          tunnel.status === 'offline'
                        "
                        class="button danger small"
                        :disabled="tunnelActionBusy"
                        @click="closePublicTunnel(tunnel.tunnel_id)"
                      >
                        {{
                          closingTunnel === tunnel.tunnel_id
                            ? "关闭中…"
                            : "关闭"
                        }}
                      </button>
                      <button
                        v-else
                        class="button danger small"
                        :disabled="tunnelActionBusy"
                        @click="openDeleteTunnel(tunnel)"
                      >
                        删除
                      </button>
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <EmptyState
            v-else
            :title="tunnelData.total ? '当前页没有记录' : '暂无公网隧道'"
            :description="
              tunnelData.total
                ? '请返回上一页查看仍然保留的隧道。'
                : 'MCP 客户端可将运行中的托管进程临时暴露到公网；公开 URL 本身即访问凭证。'
            "
          />
          <div
            v-if="tunnelData.total"
            class="audit-pagination tunnel-pagination"
          >
            <span class="muted"
              >第 {{ tunnelData.page }} 页 · 共 {{ tunnelData.total }} 条</span
            >
            <div class="row-actions">
              <button
                class="button secondary small"
                type="button"
                :disabled="tunnelPage <= 1 || tunnelLoading"
                @click="tunnelPage--"
              >
                <ChevronLeft :size="15" />上一页
              </button>
              <button
                class="button secondary small"
                type="button"
                :disabled="!tunnelData.has_next || tunnelLoading"
                @click="tunnelPage++"
              >
                下一页<ChevronRight :size="15" />
              </button>
            </div>
          </div>
        </template>
      </section>
      <p v-if="executeCount" class="inline-warning">
        有
        {{ executeCount }}
        个挂载允许执行命令。请仅将此项目地址提供给可信客户端。
      </p></template
    >
    <AppModal
      :open="tokenModalOpen"
      :title="tokenModalTitle"
      :busy="tokenBusy"
      @close="closeTokenModal"
      ><div v-if="tokenResult" class="stack">
        <p class="notice">
          请立即复制并保存令牌。出于安全原因，关闭此窗口后不会再次显示明文。
        </p>
        <ValueField :value="tokenResult.token" label="令牌" full />
        <ValueField :value="tokenResult.mcp_url" label="MCP 地址" />
        <p class="token-usage">
          请求头：<code>Authorization: Bearer &lt;token&gt;</code>
        </p>
      </div>
      <div v-else class="stack">
        <p v-if="data?.mcpToken.active" class="inline-warning">
          轮换后，当前令牌会立即失效；已经配置该令牌的客户端需要更新凭证。
        </p>
        <p>
          新生成的令牌包含项目 MCP 的完整
          scope；已有令牌需重新生成才能获得桌面操作
          scope。每个挂载的读写、执行、桌面操作、HTTP 和隧道权限仍会继续生效。
        </p>
        <p class="muted">
          令牌不会自动过期；如有泄露风险，请在这里轮换或撤销。服务端只保存令牌的
          SHA-256 hash。
        </p>
        <p v-if="tokenError" class="form-error" role="alert">
          {{ tokenError }}
        </p>
      </div>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="tokenBusy"
            @click="closeTokenModal"
          >
            {{ tokenResult ? "完成" : "取消" }}
          </button>
          <button
            v-if="!tokenResult"
            class="button primary"
            :disabled="tokenBusy"
            @click="createMCPToken"
          >
            {{
              tokenBusy
                ? "生成中…"
                : data?.mcpToken.active
                  ? "轮换并生成"
                  : "生成令牌"
            }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="tokenRevokeOpen"
      title="撤销 Bearer 令牌"
      :busy="tokenBusy"
      @close="closeTokenRevoke"
      ><p>
        撤销后，使用当前令牌的 MCP
        客户端会立即失去访问权限。之后可以重新生成一个新令牌。
      </p>
      <p v-if="tokenError" class="form-error" role="alert">
        {{ tokenError }}
      </p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="tokenBusy"
            @click="closeTokenRevoke"
          >
            取消
          </button>
          <button
            class="button danger"
            :disabled="tokenBusy"
            @click="revokeProjectMCPToken"
          >
            {{ tokenBusy ? "撤销中…" : "确认撤销" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="addOpen"
      title="添加目录挂载"
      wide
      :busy="saving"
      @close="addOpen = false"
      ><form id="add-mount" class="modal-form" @submit.prevent="submitAdd">
        <AppSelect
          v-model="lunaID"
          label="Luna 设备"
          :options="options"
          placeholder="没有可用的在线 Luna"
          :disabled="saving"
        />
        <p v-if="!online.length" class="notice">
          需要一台在线 Luna 才能验证目录。<RouterLink
            class="text-link"
            to="/lunas"
            >前往设备页</RouterLink
          >
        </p>
        <div class="field">
          <label for="mount-path">绝对路径</label
          ><input
            id="mount-path"
            v-model="path"
            :placeholder="
              selected?.os === 'windows'
                ? 'C:\\Users\\your-name\\Projects'
                : selected?.os === 'linux'
                  ? '/home/user/projects'
                  : '/Users/your-name/Projects'
            "
            :disabled="saving || !online.length"
            :aria-invalid="Boolean(pathError)"
            aria-describedby="mount-path-error"
          />
          <p
            v-if="pathError"
            id="mount-path-error"
            class="form-error"
            role="alert"
          >
            {{ pathError }}
          </p>
        </div>
        <div class="field">
          <label for="mount-alias">显示别名</label
          ><input
            id="mount-alias"
            v-model="alias"
            maxlength="80"
            placeholder="例如：runtime"
            :disabled="saving || !online.length"
            @input="aliasTouched = true"
          /><small>供 AI 和项目成员识别，不是设备上的实际路径。</small>
        </div>
        <div class="field">
          <label for="mount-description">目录功能描述</label
          ><textarea
            id="mount-description"
            v-model="description"
            maxlength="500"
            rows="3"
            placeholder="例如：运行时构建、启动服务和执行测试的目录。"
            :disabled="saving || !online.length"
          ></textarea
          ><small>说明这个目录的用途，帮助 AI 选择正确的挂载。</small>
        </div>
        <PermissionFields
          v-model="permissions"
          :disabled="saving || !online.length"
        />
        <p v-if="!hasPermission(permissions)" class="inline-warning">
          请至少选择一项访问权限。
        </p>
        <p v-if="addError" class="form-error" role="alert">{{ addError }}</p>
      </form>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="saving"
            @click="addOpen = false"
          >
            取消</button
          ><button
            class="button primary"
            type="submit"
            form="add-mount"
            :disabled="
              saving ||
              !online.length ||
              !path.trim() ||
              !hasPermission(permissions)
            "
          >
            {{ saving ? "验证并添加中…" : "验证并添加" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="Boolean(editMount) && !removeOpen"
      title="编辑挂载"
      wide
      :busy="editBusy"
      @close="editMount = null"
      ><div v-if="editMount" class="stack">
        <div class="mount-context">
          <strong>{{ editMount.luna_name }}</strong>
          <div class="mount-context-value">
            <span>路径</span><code>{{ editMount.path }}</code>
          </div>
          <div class="mount-context-value">
            <span>挂载 ID</span><code>{{ editMount.id }}</code>
          </div>
        </div>
        <div class="field">
          <label for="edit-mount-alias">显示别名</label
          ><input
            id="edit-mount-alias"
            v-model="editAlias"
            maxlength="80"
            :disabled="editBusy"
          /><small>供 AI 和项目成员识别，不是设备上的实际路径。</small>
        </div>
        <div class="field">
          <label for="edit-mount-description">目录功能描述</label
          ><textarea
            id="edit-mount-description"
            v-model="editDescription"
            maxlength="500"
            rows="3"
            placeholder="说明这个目录的用途，帮助 AI 选择正确的挂载。"
            :disabled="editBusy"
          ></textarea>
        </div>
        <PermissionFields v-model="editPermissions" :disabled="editBusy" />
        <p v-if="!hasPermission(editPermissions)" class="notice">
          此挂载当前不允许任何操作。
        </p>
        <p v-if="editError" class="form-error" role="alert">{{ editError }}</p>
        <div class="danger-zone">
          <div>
            <strong>移除挂载</strong>
            <p>从项目中移除此关联，不会删除磁盘目录。</p>
          </div>
          <button
            class="button danger small"
            :disabled="editBusy"
            @click="
              editError = '';
              removeOpen = true;
            "
          >
            移除挂载
          </button>
        </div>
      </div>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="editBusy"
            @click="editMount = null"
          >
            取消</button
          ><button
            class="button primary"
            :disabled="editBusy || !editChanged"
            @click="saveEdit"
          >
            {{ editBusy ? "保存中…" : "保存更改" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="removeOpen"
      title="移除挂载"
      :busy="editBusy"
      @close="removeOpen = false"
      ><p>将从当前项目中移除此目录关联，不会删除电脑上的文件。</p>
      <p class="delete-target">{{ editMount?.alias }}</p>
      <RouterLink
        v-if="editMount"
        class="text-link"
        :to="`/lunas/${editMount.luna_id}`"
        >{{ editMount.luna_name }}</RouterLink
      >
      <ValueField v-if="editMount" :value="editMount.path" label="路径" />
      <p v-if="editError" class="form-error" role="alert">{{ editError }}</p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="editBusy"
            @click="removeOpen = false"
          >
            返回编辑</button
          ><button class="button danger" :disabled="editBusy" @click="remove">
            {{ editBusy ? "移除中…" : "确认移除" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="Boolean(browseMount)"
      title="查看挂载目录内容"
      wide
      @close="closeBrowse"
      ><div v-if="browseMount" class="stack">
        <p class="muted">Luna · {{ browseMount.luna_name }}</p>
        <ValueField v-if="!result" :value="browseMount.path" label="路径" />
        <div v-if="browseBusy" class="loading-panel compact" role="status">
          <span class="spinner" />正在读取目录…
        </div>
        <p v-if="browseError" class="form-error" role="alert">
          {{ browseError }}
        </p>
        <DirectoryContents v-if="result" :luna-id="browseMount.luna_id" :result="result" />
      </div>
      <template #footer
        ><div class="modal-actions">
          <button class="button secondary" @click="closeBrowse">关闭</button
          ><button
            class="button primary"
            :disabled="browseBusy || !browseMount || !onlineMount(browseMount)"
            @click="browseMount && browse(browseMount)"
          >
            {{ browseBusy ? "读取中…" : "刷新内容" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="renameOpen"
      title="重命名项目"
      :busy="saving"
      @close="renameOpen = false"
      ><NameForm
        id="rename-project"
        v-model="name"
        label="项目名称"
        :maxlength="100"
        :busy="saving"
        :error="renameError"
        @submit="rename"
        ><small>重命名不会改变项目 MCP 地址。</small></NameForm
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
            form="rename-project"
            :disabled="
              saving || !name.trim() || name.trim() === data?.project.name
            "
          >
            {{ saving ? "保存中…" : "保存名称" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="deleteOpen"
      title="删除项目"
      :busy="saving"
      @close="deleteOpen = false"
      ><p class="delete-target">{{ data?.project.name }}</p>
      <p>
        删除后，项目的 OAuth 和 Bearer token 会立即失效，在线 Luna
        上仍运行的托管进程也会被停止。此操作不可撤销。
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
            {{ saving ? "删除中…" : "删除项目" }}
          </button>
        </div></template
      ></AppModal
    >
    <AppModal
      :open="Boolean(deleteTunnelTarget)"
      title="删除公网隧道"
      :busy="Boolean(deletingTunnel)"
      @close="closeDeleteTunnel"
    >
      <p class="delete-target">{{ deleteTunnelTarget?.url }}</p>
      <p>
        此隧道已经关闭或过期，删除后将永久移除隧道记录和访问凭证，无法恢复。
      </p>
      <ValueField
        v-if="deleteTunnelTarget"
        :value="deleteTunnelTarget.tunnel_id"
        label="隧道 ID"
      />
      <p v-if="tunnelDeleteError" class="form-error" role="alert">
        {{ tunnelDeleteError }}
      </p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="Boolean(deletingTunnel)"
            @click="closeDeleteTunnel"
          >
            取消</button
          ><button
            class="button danger"
            :disabled="Boolean(deletingTunnel)"
            @click="destroyTunnel"
          >
            {{ deletingTunnel ? "删除中…" : "确认删除" }}
          </button>
        </div></template
      ></AppModal
    >
  </div>
</template>

<style scoped>
.tunnel-field-label {
  display: none;
}

@media (max-width: 767px) {
  .mounts-table tr {
    grid-template-columns: auto minmax(0, 1fr);
  }

  .mounts-table .status-cell,
  .mounts-table .permissions-cell {
    align-self: start;
  }

  .tunnels-table tr {
    grid-template-areas: "name name" "target target" "time time" "status action";
  }

  .tunnels-table .status-cell {
    align-self: center;
    justify-self: start;
  }

  .tunnel-field-label {
    display: block;
    color: var(--muted);
    font-size: 12px;
  }
}
</style>
