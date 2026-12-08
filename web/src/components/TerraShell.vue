<script setup lang="ts">
import {
  ClipboardList,
  LayoutDashboard,
  LogOut,
  Menu,
  Monitor,
  Network,
  X,
  RefreshCw,
  Settings,
} from "lucide-vue-next";
import { nextTick, onMounted, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { APIError, connection, restoreSession, logout } from "../api";
import BrandMark from "./BrandMark.vue";
const ready = ref(false),
  failure = ref(""),
  failureAction = ref<"restore" | "logout">("restore"),
  busy = ref(false),
  navOpen = ref(false),
  drawer = ref<HTMLDialogElement>(),
  failureBanner = ref<HTMLElement>();
const route = useRoute(),
  router = useRouter();
const items = [
  { to: "/", label: "概览", icon: LayoutDashboard },
  { to: "/lunas", label: "Luna", icon: Monitor },
  { to: "/projects", label: "项目", icon: Network },
  { to: "/audit", label: "审计", icon: ClipboardList },
  { to: "/settings", label: "配置", icon: Settings },
];
const active = (to: string) =>
  to === "/" ? route.path === "/" : route.path.startsWith(to);
async function restore() {
  failureAction.value = "restore";
  busy.value = true;
  failure.value = "";
  connection.value = "checking";
  try {
    await restoreSession();
    ready.value = true;
  } catch (cause) {
    if (cause instanceof APIError && cause.status === 401)
      await router.replace({ path: "/login", query: { next: route.fullPath } });
    else await showFailure("无法连接 Terra，请检查连接后重试。");
  } finally {
    busy.value = false;
  }
}
async function signOut() {
  failureAction.value = "logout";
  busy.value = true;
  failure.value = "";
  try {
    await logout();
    await router.replace("/login");
  } catch {
    await showFailure("退出失败，请重试。");
  } finally {
    busy.value = false;
  }
}
async function showFailure(message: string) {
  if (drawer.value?.open) closeNav();
  failure.value = message;
  await nextTick();
  failureBanner.value?.focus();
}
function openNav() {
  drawer.value?.showModal();
  navOpen.value = true;
}
function closeNav() {
  drawer.value?.close();
  navOpen.value = false;
}
function resized() {
  if (window.innerWidth >= 1024 && drawer.value?.open) closeNav();
}
watch(() => route.path, () => {
  if (drawer.value?.open) closeNav();
});
function trap(e: KeyboardEvent) {
  if (e.key !== "Tab" || !drawer.value) return;
  const nodes = Array.from(
    drawer.value.querySelectorAll<HTMLElement>("a,button:not([disabled])"),
  );
  const first = nodes[0],
    last = nodes[nodes.length - 1];
  if (e.shiftKey && document.activeElement === first) {
    e.preventDefault();
    last.focus();
  } else if (!e.shiftKey && document.activeElement === last) {
    e.preventDefault();
    first.focus();
  }
}
onMounted(() => {
  void restore();
  window.addEventListener("resize", resized);
});
onBeforeUnmount(() => {
  window.removeEventListener("resize", resized);
  drawer.value?.close();
});
</script>
<template>
  <div class="terra-layout">
    <header class="mobile-topbar">
      <button
        class="icon-button"
        aria-label="打开导航"
        aria-controls="mobile-navigation"
        :aria-expanded="navOpen"
        @click="openNav"
      >
        <Menu :size="20" /></button
      ><BrandMark />
    </header>
    <aside class="terra-sidebar">
      <RouterLink class="sidebar-brand" to="/"><BrandMark /></RouterLink>
      <nav aria-label="主导航">
        <RouterLink
          v-for="item in items"
          :key="item.to"
          :to="item.to"
          :class="{ active: active(item.to) }"
          :aria-current="active(item.to) ? 'page' : undefined"
          ><component :is="item.icon" :size="18" />{{ item.label }}</RouterLink
        >
      </nav>
      <div class="sidebar-bottom">
        <div class="connection-note">
          <span class="connection-dot" :class="connection" />{{
            connection === "online"
              ? "连接正常"
              : connection === "checking"
                ? "正在重连"
                : "连接异常"
          }}<button
            v-if="connection === 'offline'"
            class="icon-button"
            aria-label="重试连接"
            @click="restore"
          >
            <RefreshCw :size="16" />
          </button>
        </div>
        <button class="sidebar-logout" :disabled="busy" @click="signOut">
          <LogOut :size="17" />退出登录
        </button>
      </div>
    </aside>
    <dialog
      ref="drawer"
      id="mobile-navigation"
      class="nav-drawer"
      aria-label="主导航"
      @keydown="trap"
      @cancel.prevent="closeNav"
      @click="
        (e) => {
          if (
            e.target === drawer &&
            e.clientX > drawer!.getBoundingClientRect().right
          )
            closeNav();
        }
      "
    >
      <div class="drawer-header">
        <BrandMark /><button
          class="icon-button"
          aria-label="关闭导航"
          @click="closeNav"
        >
          <X :size="20" />
        </button>
      </div>
      <nav aria-label="移动主导航">
        <RouterLink
          v-for="item in items"
          :key="item.to"
          :to="item.to"
          :class="{ active: active(item.to) }"
          :aria-current="active(item.to) ? 'page' : undefined"
          @click="closeNav"
          ><component :is="item.icon" :size="18" />{{ item.label }}</RouterLink
        >
      </nav>
      <div class="sidebar-bottom">
        <span class="connection-note">{{
          connection === "online"
            ? "连接正常"
            : connection === "checking"
              ? "正在重连"
              : "连接异常"
        }}</span
        ><button
          v-if="connection === 'offline'"
          class="button secondary"
          @click="restore"
        >
          重试连接</button
        ><button class="sidebar-logout" :disabled="busy" @click="signOut">
          <LogOut :size="17" />退出登录
        </button>
      </div>
    </dialog>
    <main class="terra-main">
      <div class="main-content">
        <div
          v-if="failure"
          ref="failureBanner"
          class="error-banner"
          role="alert"
          tabindex="-1"
        >
          <span>{{ failure }}</span
          ><button
            class="button secondary"
            :disabled="busy"
            @click="failureAction === 'logout' ? signOut() : restore()"
          >
            重试
          </button>
        </div>
        <RouterView v-if="ready" :key="route.path" />
        <div v-else-if="!failure" class="loading-panel" role="status">
          <span class="spinner" />正在连接 Terra…
        </div>
      </div>
    </main>
  </div>
</template>
