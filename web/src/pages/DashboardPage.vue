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
        <RouterLink class="stat-card" to="/lunas"
          ><Monitor :size="20" />
          <div>
            <span>Luna 总数</span
            ><strong>{{ overview.metrics.luna_count }}</strong
            ><small>{{ overview.metrics.online_luna_count }} 台在线</small>
          </div></RouterLink
        >
        <RouterLink class="stat-card" to="/lunas?status=online"
          ><Wifi :size="20" />
          <div>
            <span>在线 Luna</span
            ><strong>{{ overview.metrics.online_luna_count }}</strong
            ><small
              >{{
                overview.recent_lunas.filter((l) => !l.online && !l.revoked)
                  .length
              }}
              台未在线</small
            >
          </div></RouterLink
        >
        <RouterLink class="stat-card" to="/projects"
          ><FolderKanban :size="20" />
          <div>
            <span>项目</span
            ><strong>{{ overview.metrics.project_count }}</strong
            ><small>独立 MCP 端点</small>
          </div></RouterLink
        >
        <article class="stat-card">
          <Network :size="20" />
          <div>
            <span>挂载目录</span
            ><strong>{{ overview.metrics.mount_count }}</strong
            ><small>已关联的目录</small>
          </div>
        </article>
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
                <strong>{{ luna.name }}</strong
                ><small>{{ platform(luna) }}</small>
              </div>
              <div class="overview-status">
                <StatusBadge v-bind="lunaStatus(luna)" /><small>{{
                  dateTime(luna.last_seen)
                }}</small>
              </div></RouterLink
            >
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
                <strong>{{ project.name }}</strong
                ><small>{{
                  project.mount_count
                    ? `${project.mount_count} 个挂载目录`
                    : "待添加挂载"
                }}</small>
              </div>
              <ChevronRight :size="16" class="muted"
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
