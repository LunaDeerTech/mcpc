<script setup lang="ts">
import { Plus, FolderKanban, Search, ChevronRight } from "lucide-vue-next";
import { computed, ref } from "vue";
import { useRouter } from "vue-router";
import { APIError, listProjects, createProject } from "../api";
import { usePageData } from "../composables/pageData";
import { dateOnly } from "../format";
import PageHeader from "../components/PageHeader.vue";
import RefreshButton from "../components/RefreshButton.vue";
import LoadState from "../components/LoadState.vue";
import EmptyState from "../components/EmptyState.vue";
import InlineCopyValue from "../components/InlineCopyValue.vue";
import AppModal from "../components/AppModal.vue";
import NameForm from "../components/NameForm.vue";
const {
  data: projects,
  loading,
  error,
  updated,
  refresh,
} = usePageData(listProjects);
const search = ref(""),
  name = ref(""),
  open = ref(false),
  saving = ref(false),
  formError = ref("");
const router = useRouter();
const filtered = computed(() =>
  (projects.value || []).filter((p) =>
    `${p.name} ${p.id}`
      .toLowerCase()
      .includes(search.value.trim().toLowerCase()),
  ),
);
function openCreate() {
  name.value = "";
  formError.value = "";
  open.value = true;
}
async function submit() {
  if (saving.value || !name.value.trim()) return;
  saving.value = true;
  formError.value = "";
  try {
    const project = await createProject(name.value.trim());
    open.value = false;
    await router.push(`/projects/${project.id}`);
  } catch (cause) {
    formError.value =
      cause instanceof APIError && cause.status === 409
        ? "此项目名称已被使用。"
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
    <PageHeader title="项目" :count="projects?.length"
      ><RefreshButton :loading="loading" @click="refresh()" /><button
        class="button primary"
        @click="openCreate"
      >
        <Plus :size="18" />创建项目
      </button></PageHeader
    ><LoadState
      :loading="loading"
      :error="error"
      :has-data="projects !== null"
      :updated="updated"
      @retry="refresh()"
    />
    <section v-if="projects" class="panel">
      <div v-if="projects.length" class="list-toolbar project-toolbar">
        <label class="search-field"
          ><Search :size="17" /><span class="sr-only">搜索项目名称或 ID</span
          ><input v-model="search" placeholder="搜索项目名称或 ID" /></label
        ><span class="result-count">{{ filtered.length }} 个项目</span>
      </div>
      <div v-if="filtered.length" class="table-wrap">
        <table class="data-table responsive-table projects-table">
          <thead>
            <tr>
              <th>项目</th>
              <th>挂载目录</th>
              <th>创建时间</th>
              <th><span class="sr-only">操作</span></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="project in filtered" :key="project.id">
              <td class="name-cell">
                <div class="resource-identity">
                  <span class="resource-icon purple"
                    ><FolderKanban :size="18"
                  /></span>
                  <div class="resource-main">
                    <RouterLink
                      class="table-primary"
                      :to="`/projects/${project.id}`"
                      >{{ project.name }}</RouterLink
                    ><span class="project-id-actions"
                      ><InlineCopyValue :value="project.id" full />
                      <InlineCopyValue
                        class="project-mcp-copy"
                        :value="project.mcp_url"
                        copy-label="复制 MCP 地址"
                        copied-label="已复制 MCP 地址"
                    /></span>
                  </div>
                </div>
              </td>
              <td class="count-cell">
                <span class="count-chip">{{
                  project.mount_count
                    ? `${project.mount_count} 个目录`
                    : "待添加挂载"
                }}</span>
              </td>
              <td class="time-cell">
                <span class="project-date-label">创建于 </span
                ><time :datetime="project.created_at">{{
                  dateOnly(project.created_at)
                }}</time>
              </td>
              <td class="action-cell">
                <RouterLink
                  class="text-link row-link"
                  :aria-label="`查看项目 ${project.name} 的详情`"
                  :to="`/projects/${project.id}`"
                  >详情<ChevronRight :size="15"
                /></RouterLink>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <EmptyState
        v-else-if="projects.length"
        title="没有匹配的项目"
        description="尝试其他名称或 ID。"
        ><button class="button secondary" @click="search = ''">
          清除搜索
        </button></EmptyState
      ><EmptyState
        v-else
        title="创建项目工作区"
        description="添加来自 Luna 的目录挂载，获得项目专属 MCP 地址。"
        ><button class="button primary" @click="openCreate">
          创建项目
        </button></EmptyState
      >
    </section>
    <AppModal :open="open" title="创建项目" :busy="saving" @close="open = false"
      ><NameForm
        id="create-project"
        v-model="name"
        label="项目名称"
        :maxlength="100"
        placeholder="例如：MCPC 开发环境"
        :busy="saving"
        :error="formError"
        @submit="submit"
        ><small>项目 ID 和 MCP 地址创建后保持不变。</small></NameForm
      ><template #footer
        ><div class="modal-actions">
          <button
            class="button secondary"
            :disabled="saving"
            @click="open = false"
          >
            取消</button
          ><button
            class="button primary"
            type="submit"
            form="create-project"
            :disabled="saving || !name.trim()"
          >
            {{ saving ? "创建中…" : "创建项目" }}
          </button>
        </div></template
      ></AppModal
    >
  </div>
</template>

<style scoped>
.project-date-label {
  display: none;
}
@media (max-width: 767px) {
  .project-toolbar {
    flex-wrap: nowrap;
  }
  .project-toolbar .search-field {
    flex-basis: auto;
  }
  .projects-table tr {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas: "name name" "count action" "time action";
    row-gap: 4px;
  }
  .projects-table .name-cell {
    padding-bottom: 8px;
  }
  .projects-table .resource-icon {
    display: none;
  }
  .project-date-label {
    display: inline;
  }
}
</style>
