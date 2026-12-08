<script setup lang="ts">
import { Monitor, Plus, ChevronRight, Search } from "lucide-vue-next";
import { computed, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { APIError, listLunas, createLuna } from "../api";
import type { EnrollmentResult } from "../types";
import { usePageData } from "../composables/pageData";
import { lunaStatus, platform, dateTime } from "../format";
import PageHeader from "../components/PageHeader.vue";
import RefreshButton from "../components/RefreshButton.vue";
import LoadState from "../components/LoadState.vue";
import EmptyState from "../components/EmptyState.vue";
import StatusBadge from "../components/StatusBadge.vue";
import AppSelect from "../components/AppSelect.vue";
import AppModal from "../components/AppModal.vue";
import NameForm from "../components/NameForm.vue";
import EnrollmentModal from "../components/EnrollmentModal.vue";
import InlineCopyValue from "../components/InlineCopyValue.vue";
const {
  data: lunas,
  loading,
  error,
  updated,
  refresh,
} = usePageData(listLunas);
const route = useRoute(),
  router = useRouter();
const search = ref(""),
  status = ref("all"),
  createOpen = ref(false),
  name = ref(""),
  saving = ref(false),
  createError = ref(""),
  enrollment = ref<EnrollmentResult | null>(null);
const options = [
  { value: "all", label: "全部状态" },
  { value: "online", label: "在线" },
  { value: "offline", label: "未在线" },
  { value: "revoked", label: "已注销" },
];
watch(
  () => route.query.status,
  (value) =>
    (status.value = options.some((o) => o.value === value)
      ? String(value)
      : "all"),
  { immediate: true },
);
watch(status, (value) =>
  router.replace({
    query: { ...route.query, status: value === "all" ? undefined : value },
  }),
);
const filtered = computed(() =>
  (lunas.value || [])
    .filter(
      (l) =>
        status.value === "all" ||
        (status.value === "online"
          ? l.online && !l.revoked
          : status.value === "offline"
            ? !l.online && !l.revoked
            : l.revoked),
    )
    .filter((l) =>
      `${l.name} ${l.id}`
        .toLowerCase()
        .includes(search.value.trim().toLowerCase()),
    ),
);
function openCreate() {
  name.value = "";
  createError.value = "";
  createOpen.value = true;
}
async function submit() {
  if (saving.value || !name.value.trim()) return;
  saving.value = true;
  createError.value = "";
  try {
    enrollment.value = await createLuna(name.value.trim());
    createOpen.value = false;
    await refresh();
  } catch (cause) {
    createError.value =
      cause instanceof APIError && cause.status === 409
        ? "此设备名称已被使用，请换一个名称。"
        : cause instanceof Error
          ? cause.message
          : "创建失败，请重试。";
  } finally {
    saving.value = false;
  }
}
</script>
<template>
  <div class="page-stack">
    <PageHeader title="Luna" :count="lunas?.length"
      ><RefreshButton :loading="loading" @click="refresh()" /><button
        class="button primary"
        @click="openCreate"
      >
        <Plus :size="18" />创建 Luna
      </button></PageHeader
    ><LoadState
      :loading="loading"
      :error="error"
      :has-data="lunas !== null"
      :updated="updated"
      @retry="refresh()"
    />
    <section v-if="lunas" class="panel">
      <div v-if="lunas.length" class="list-toolbar">
        <label class="search-field"
          ><Search :size="17" /><span class="sr-only">搜索设备名称或 ID</span
          ><input v-model="search" placeholder="搜索设备名称或 ID" /></label
        ><AppSelect
          v-model="status"
          label="状态"
          :options="options"
          inline
        /><span class="result-count">{{ filtered.length }} 台设备</span>
      </div>
      <div v-if="filtered.length" class="table-wrap">
        <table class="data-table responsive-table luna-table">
          <thead>
            <tr>
              <th>设备</th>
              <th>平台</th>
              <th>状态</th>
              <th>最近连接</th>
              <th><span class="sr-only">操作</span></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="luna in filtered" :key="luna.id">
              <td class="name-cell">
                <div class="resource-identity">
                  <span class="resource-icon"><Monitor :size="18" /></span>
                  <div class="resource-main">
                    <RouterLink
                      class="table-primary"
                      :to="`/lunas/${luna.id}`"
                      >{{ luna.name }}</RouterLink
                    ><InlineCopyValue class="luna-id-value" :value="luna.id" />
                  </div>
                </div>
              </td>
              <td class="platform-cell">
                <span>{{ platform(luna) }}</span
                ><small class="table-secondary">{{
                  luna.version || "版本未上报"
                }}</small>
              </td>
              <td class="status-cell">
                <StatusBadge v-bind="lunaStatus(luna)" />
              </td>
              <td class="time-cell">
                <span v-if="luna.last_seen" class="luna-date-label"
                  >最近连接 </span
                ><time :datetime="luna.last_seen">{{
                  dateTime(luna.last_seen)
                }}</time>
              </td>
              <td class="action-cell">
                <RouterLink
                  class="text-link row-link"
                  :aria-label="`查看 Luna ${luna.name} 的详情`"
                  :to="`/lunas/${luna.id}`"
                  >详情<ChevronRight :size="15"
                /></RouterLink>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <EmptyState
        v-else-if="lunas.length"
        title="没有匹配的设备"
        description="尝试调整搜索内容或切换状态。"
        ><button
          class="button secondary"
          @click="
            search = '';
            status = 'all';
          "
        >
          清除筛选
        </button></EmptyState
      ><EmptyState
        v-else
        title="连接你的第一台电脑"
        description="创建 Luna 后，在个人电脑上运行一次性安装命令，即可连接到 Terra。"
        ><button class="button primary" @click="openCreate">
          创建 Luna
        </button></EmptyState
      >
    </section>
    <AppModal
      :open="createOpen"
      title="创建 Luna"
      :busy="saving"
      @close="createOpen = false"
      ><NameForm
        id="create-luna"
        v-model="name"
        label="设备名称"
        placeholder="例如：我的 MacBook"
        :maxlength="80"
        :busy="saving"
        :error="createError"
        @submit="submit"
        ><small>名称仅用于识别设备，大小写不敏感。</small></NameForm
      >
      <p class="modal-note">创建后生成一次性安装命令，有效期 15 分钟。</p>
      <template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="saving"
            @click="createOpen = false"
          >
            取消</button
          ><button
            form="create-luna"
            type="submit"
            class="button primary"
            :disabled="saving || !name.trim()"
          >
            {{ saving ? "创建中…" : "创建并生成安装命令" }}
          </button>
        </div></template
      ></AppModal
    >
    <EnrollmentModal
      :result="enrollment"
      :name="enrollment?.luna.name || ''"
      :luna-id="enrollment?.luna.id || ''"
      @close="enrollment = null"
    />
  </div>
</template>

<style scoped>
.luna-date-label {
  display: none;
}
@media (max-width: 767px) {
  .luna-date-label {
    display: inline;
  }
}
</style>
