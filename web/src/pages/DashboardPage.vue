<script setup lang="ts">
import {
  Monitor,
  Wifi,
  FolderKanban,
  Network,
  ChevronRight,
} from "lucide-vue-next";
import { computed } from "vue";
import { loadOverview } from "../api";
import { usePageData } from "../composables/pageData";
import { lunaStatus, dateTime, platform, timestamp } from "../format";
import MetricCard from "../components/MetricCard.vue";
import PageHeader from "../components/PageHeader.vue";
import RefreshButton from "../components/RefreshButton.vue";
import LoadState from "../components/LoadState.vue";
import EmptyState from "../components/EmptyState.vue";
import StatusBadge from "../components/StatusBadge.vue";
const {
  data: overview,
  loading,
  error,
  updated,
  refresh,
} = usePageData(loadOverview);
const recent = computed(() =>
  [...(overview.value?.recent_lunas || [])]
    .sort((a, b) => timestamp(b.last_seen) - timestamp(a.last_seen))
    .slice(0, 6),
);
</script>
<template>
  <div class="page-stack">
    <PageHeader title="概览"
      ><RefreshButton :loading="loading" @click="refresh()" /></PageHeader
    ><LoadState
      :loading="loading"
      :error="error"
      :has-data="Boolean(overview)"
      :updated="updated"
      @retry="refresh()"
    />
    <template v-if="overview"
      ><section class="stats-grid">
        <MetricCard label="Luna 总数" :value="overview.metrics.luna_count" :icon="Monitor" to="/lunas" />
        <MetricCard label="在线 Luna" :value="overview.metrics.online_luna_count" :icon="Wifi" tone="online" to="/lunas?status=online" />
        <MetricCard label="项目" :value="overview.metrics.project_count" :icon="FolderKanban" tone="project" to="/projects" />
        <MetricCard label="挂载目录" :value="overview.metrics.mount_count" :icon="Network" tone="neutral" />
      </section>
      <div class="dashboard-grid">
        <section class="panel">
          <header class="panel-heading">
            <h2>最近连接的 Luna</h2>
            <RouterLink class="text-link" to="/lunas">查看全部</RouterLink>
          </header>
          <div v-if="recent.length" class="overview-list">
            <RouterLink
              v-for="luna in recent"
              :key="luna.id"
              class="overview-row"
              :to="`/lunas/${luna.id}`"
              ><span class="resource-icon"><Monitor :size="18" /></span>
              <div class="resource-main">
                <strong :title="luna.name">{{ luna.name }}</strong>
                <small class="device-meta">
                  <span>{{ platform(luna) }}</span>
                  <time :datetime="luna.last_seen">{{
                    dateTime(luna.last_seen)
                  }}</time>
                </small>
              </div>
              <StatusBadge v-bind="lunaStatus(luna)"
            /></RouterLink>
          </div>
          <EmptyState
            v-else
            title="先连接你的电脑"
            description="创建 Luna，在电脑上运行安装命令后即可添加项目目录。"
            ><RouterLink class="button primary" to="/lunas"
              >创建 Luna</RouterLink
            ></EmptyState
          >
        </section>
        <section class="panel">
          <header class="panel-heading">
            <h2>项目工作区</h2>
            <RouterLink class="text-link" to="/projects">管理项目</RouterLink>
          </header>
          <div v-if="overview.recent_projects.length" class="overview-list">
            <RouterLink
              v-for="project in overview.recent_projects"
              :key="project.id"
              class="overview-row"
              :to="`/projects/${project.id}`"
              ><span class="resource-icon purple"
                ><FolderKanban :size="18"
              /></span>
              <div class="resource-main">
                <strong :title="project.name">{{ project.name }}</strong
                ><small>{{
                  project.mount_count
                    ? `${project.mount_count} 个挂载目录`
                    : "待添加挂载"
                }}</small>
              </div>
              <ChevronRight :size="16" class="muted" aria-hidden="true"
            /></RouterLink>
          </div>
          <EmptyState
            v-else
            title="创建项目工作区"
            :description="
              overview.metrics.luna_count
                ? '将 Luna 上的目录添加到项目，获得独立 MCP 地址。'
                : '连接 Luna 后，创建项目来组织需要共享的目录。'
            "
            ><RouterLink class="button secondary" to="/projects"
              >创建项目</RouterLink
            ></EmptyState
          >
        </section>
      </div></template
    >
  </div>
</template>

<style scoped>
.resource-main .device-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 2px 12px;
  overflow-wrap: anywhere;
}
</style>
