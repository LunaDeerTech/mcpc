<script setup lang="ts">
import { ChevronLeft, ChevronRight } from "lucide-vue-next";
import { computed, ref } from "vue";
import { listAuditEvents, listProjects } from "../api";
import type { AuditCategory, AuditEvent } from "../types";
import { usePageData } from "../composables/pageData";
import {
  auditCategory,
  auditOutcome,
  dateTime,
  duration,
  fileSize,
} from "../format";
import PageHeader from "../components/PageHeader.vue";
import RefreshButton from "../components/RefreshButton.vue";
import LoadState from "../components/LoadState.vue";
import EmptyState from "../components/EmptyState.vue";
import StatusBadge from "../components/StatusBadge.vue";
import AppModal from "../components/AppModal.vue";
import AppSelect from "../components/AppSelect.vue";
import ValueField from "../components/ValueField.vue";

const categoryOptions = [
  { value: "", label: "全部分类" },
  { value: "business", label: "业务调用" },
  { value: "handshake", label: "握手" },
  { value: "discovery", label: "能力发现" },
  { value: "notification", label: "通知" },
  { value: "protocol", label: "其他协议" },
  { value: "oauth", label: "OAuth" },
];

const {
  data: projects,
  loading: projectsLoading,
  refresh: refreshProjects,
} = usePageData(listProjects);
const projectId = ref("");
const category = ref<AuditCategory | "">("");
const page = ref(1);
const selected = ref<AuditEvent | null>(null);
const auditKey = computed(
  () => `${projectId.value}|${category.value}|${page.value}`,
);
const {
  data: audit,
  loading,
  error,
  updated,
  refresh: refreshAudit,
} = usePageData(
  () =>
    listAuditEvents({
      projectId: projectId.value || undefined,
      category: category.value || undefined,
      page: page.value,
    }),
  auditKey,
);

const projectOptions = computed(() => [
  { value: "", label: "全部项目" },
  ...(projects.value || []).map((project) => ({
    value: project.id,
    label: project.name,
  })),
]);
const busy = computed(() => loading.value || projectsLoading.value);

function changeProject(value: string) {
  projectId.value = value;
  page.value = 1;
}

function changeCategory(value: string) {
  category.value = value as AuditCategory | "";
  page.value = 1;
}

function clearFilters() {
  projectId.value = "";
  category.value = "";
  page.value = 1;
}

async function refreshAll() {
  await Promise.all([refreshProjects(), refreshAudit()]);
}

function openDetails(event: AuditEvent) {
  selected.value = event;
}

function projectLabel(event: AuditEvent) {
  return event.project_name || (event.project_id ? "已删除项目" : "—");
}
</script>

<template>
  <div class="page-stack">
    <PageHeader title="审计" :count="audit?.total">
      <RefreshButton :loading="busy" @click="refreshAll" />
    </PageHeader>
    <LoadState
      :loading="loading"
      :error="error"
      :has-data="audit !== null"
      :updated="updated"
      @retry="refreshAll"
    />

    <section v-if="audit" class="panel">
      <div class="list-toolbar audit-toolbar">
        <AppSelect
          :model-value="projectId"
          label="项目"
          :options="projectOptions"
          :disabled="projectsLoading"
          inline
          @update:model-value="changeProject"
        />
        <AppSelect
          :model-value="category"
          label="分类"
          :options="categoryOptions"
          inline
          @update:model-value="changeCategory"
        />
        <span class="result-count">{{ audit.total }} 条记录</span>
      </div>

      <div v-if="audit.items.length" class="table-wrap audit-results">
        <table class="data-table responsive-table audit-table">
          <thead>
            <tr>
              <th>时间</th>
              <th>项目</th>
              <th>调用</th>
              <th class="audit-category-column">分类</th>
              <th>结果</th>
              <th>耗时</th>
              <th>输入 / 输出</th>
              <th><span class="sr-only">操作</span></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="event in audit.items" :key="event.id">
              <td class="time-cell audit-time-cell">
                <time :datetime="event.created_at">{{
                  dateTime(event.created_at)
                }}</time>
              </td>
              <td class="name-cell audit-project-cell">
                <strong class="table-primary" :title="projectLabel(event)">{{
                  projectLabel(event)
                }}</strong>
                <ValueField
                  v-if="event.project_id"
                  :value="event.project_id"
                  label="项目 ID"
                  compact
                />
              </td>
              <td class="audit-call-cell">
                <strong class="table-primary">{{
                  event.endpoint || event.method
                }}</strong>
                <small
                  v-if="event.grant_type || event.tool"
                  class="table-secondary"
                  >{{ event.grant_type || event.tool }}</small
                >
                <span class="count-chip audit-inline-category">{{
                  auditCategory(event.category)
                }}</span>
              </td>
              <td class="audit-category-cell">
                <span class="count-chip">{{
                  auditCategory(event.category)
                }}</span>
              </td>
              <td class="status-cell audit-outcome-cell">
                <StatusBadge v-bind="auditOutcome(event.outcome)" />
                <small v-if="event.code" class="table-secondary">{{
                  event.code
                }}</small>
                <small v-if="event.diagnostic_code" class="table-secondary">{{
                  event.diagnostic_code
                }}</small>
              </td>
              <td class="time-cell audit-duration-cell">
                {{ duration(event.duration_ms) }}
              </td>
              <td class="audit-io-cell">
                <strong class="audit-bytes">
                  <span>{{ fileSize(event.input_bytes) }}</span> /
                  <span>{{ fileSize(event.output_bytes) }}</span>
                </strong>
                <small class="table-secondary audit-io-label"
                  >输入 / 输出</small
                >
              </td>
              <td class="action-cell audit-action-cell">
                <button
                  class="text-button row-link"
                  type="button"
                  @click="openDetails(event)"
                >
                  详情<ChevronRight :size="15" />
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <EmptyState
        v-else
        :title="audit.total ? '当前页没有记录' : '暂无审计记录'"
        :description="
          audit.total
            ? '尝试翻回上一页或调整筛选条件。'
            : 'MCP 请求进入 Terra 后，调用摘要会显示在这里。'
        "
      >
        <button
          v-if="projectId || category"
          class="button secondary"
          type="button"
          @click="clearFilters"
        >
          清除筛选
        </button>
      </EmptyState>

      <div v-if="audit.total" class="audit-pagination">
        <span class="muted"
          >第 {{ audit.page }} 页 · 共 {{ audit.total }} 条</span
        >
        <div class="row-actions">
          <button
            class="button secondary small"
            type="button"
            :disabled="page <= 1 || loading"
            @click="page--"
          >
            <ChevronLeft :size="15" />上一页
          </button>
          <button
            class="button secondary small"
            type="button"
            :disabled="!audit.has_next || loading"
            @click="page++"
          >
            下一页<ChevronRight :size="15" />
          </button>
        </div>
      </div>
    </section>

    <AppModal
      :open="Boolean(selected)"
      title="审计详情"
      wide
      @close="selected = null"
    >
      <template v-if="selected">
        <div class="audit-detail">
          <dl class="audit-detail-grid">
            <div>
              <dt>调用时间</dt>
              <dd>{{ dateTime(selected.created_at) }}</dd>
            </div>
            <div>
              <dt>项目</dt>
              <dd>{{ projectLabel(selected) }}</dd>
            </div>
            <div>
              <dt>{{ selected.endpoint ? "OAuth 端点" : "MCP 方法" }}</dt>
              <dd>
                <code>{{ selected.endpoint || selected.method }}</code>
              </dd>
            </div>
            <div v-if="selected.http_status">
              <dt>HTTP 状态</dt>
              <dd>{{ selected.http_status }}</dd>
            </div>
            <div v-if="selected.grant_type">
              <dt>Grant type</dt>
              <dd>
                <code>{{ selected.grant_type }}</code>
              </dd>
            </div>
            <div v-if="selected.request_id">
              <dt>请求 ID</dt>
              <dd>
                <code>{{ selected.request_id }}</code>
              </dd>
            </div>
            <div v-if="selected.client_id_hash">
              <dt>客户端摘要</dt>
              <dd>
                <code>{{ selected.client_id_hash }}</code>
              </dd>
            </div>
            <div>
              <dt>工具 / 资源</dt>
              <dd>{{ selected.tool || "—" }}</dd>
            </div>
            <div>
              <dt>分类</dt>
              <dd>{{ auditCategory(selected.category) }}</dd>
            </div>
            <div>
              <dt>结果</dt>
              <dd>
                <StatusBadge v-bind="auditOutcome(selected.outcome)" />
                <span v-if="selected.code" class="audit-code">{{
                  selected.code
                }}</span>
              </dd>
            </div>
            <div>
              <dt>处理耗时</dt>
              <dd>{{ duration(selected.duration_ms) }}</dd>
            </div>
            <div v-if="selected.audit_queue_delay_ms !== undefined">
              <dt>审计排队</dt>
              <dd>{{ duration(selected.audit_queue_delay_ms) }}</dd>
            </div>
            <div v-if="selected.diagnostic_code">
              <dt>诊断码</dt>
              <dd>
                <code>{{ selected.diagnostic_code }}</code>
              </dd>
            </div>
            <div>
              <dt>挂载 ID</dt>
              <dd>{{ selected.mount_id || "—" }}</dd>
            </div>
          </dl>

          <section class="audit-detail-section">
            <h3>输入摘要</h3>
            <div class="audit-payload-summary">
              <div>
                <span>大小</span
                ><strong>{{ fileSize(selected.input_bytes) }}</strong>
              </div>
              <ValueField
                v-if="selected.input_sha256"
                :value="selected.input_sha256"
                label="输入摘要哈希"
                compact
              />
              <span v-else class="muted">无输入参数</span>
            </div>
          </section>
          <section class="audit-detail-section">
            <h3>输出摘要</h3>
            <div class="audit-payload-summary">
              <div>
                <span>大小</span
                ><strong>{{ fileSize(selected.output_bytes) }}</strong>
              </div>
              <ValueField
                v-if="selected.output_sha256"
                :value="selected.output_sha256"
                label="输出摘要哈希"
                compact
              />
              <span v-else class="muted">无输出内容</span>
            </div>
          </section>
          <p v-if="selected.endpoint" class="modal-note">
            OAuth 仅保存请求大小和哈希摘要；不会保存令牌、授权码、密码、PKCE
            verifier 或原始内容。
          </p>
          <p v-else class="modal-note">
            审计仅保存输入输出的大小和哈希摘要，不保存原始内容。
          </p>
        </div>
      </template>
      <template #footer>
        <div class="modal-actions">
          <button
            class="button secondary"
            type="button"
            @click="selected = null"
          >
            关闭
          </button>
        </div>
      </template>
    </AppModal>
  </div>
</template>

<style scoped>
.audit-results {
  container-type: inline-size;
}
.audit-project-cell > .table-primary {
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.audit-table .audit-bytes {
  white-space: normal;
}
.audit-bytes span,
.audit-action-cell .row-link {
  white-space: nowrap;
}
.audit-table th:last-child {
  width: 5.5rem;
}
.audit-inline-category,
.audit-io-cell .audit-io-label {
  display: none;
}

/* On tablet and compact desktop panels, group the category with the method. */
@media (min-width: 768px) {
  @container (max-width: 60rem) {
    .audit-category-column,
    .audit-category-cell {
      display: none;
    }
    .audit-inline-category {
      display: inline-flex;
      margin-top: 4px;
    }
    .audit-table th:nth-child(2) {
      width: 25%;
    }
  }
}

@media (max-width: 767px) {
  .audit-toolbar {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
  .audit-toolbar .inline-field {
    width: 100%;
    min-width: 0;
  }
  .audit-toolbar .result-count {
    grid-column: 1 / -1;
  }
  .audit-table tr {
    grid-template-columns: minmax(0, 1.2fr) minmax(0, 1fr);
    grid-template-areas:
      "time status"
      "project project"
      "call call"
      "category duration"
      "io action";
  }
  .audit-io-cell .audit-io-label {
    display: block;
  }
}
</style>
