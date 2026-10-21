import { createRouter, createWebHistory } from "vue-router";
import TerraShell from "./components/TerraShell.vue";
import DashboardPage from "./pages/DashboardPage.vue";
import LoginPage from "./pages/LoginPage.vue";
import LunaDetailPage from "./pages/LunaDetailPage.vue";
import LunaListPage from "./pages/LunaListPage.vue";
import OAuthConsentPage from "./pages/OAuthConsentPage.vue";
import AuditPage from "./pages/AuditPage.vue";
import ProjectDetailPage from "./pages/ProjectDetailPage.vue";
import ProjectListPage from "./pages/ProjectListPage.vue";
import SettingsPage from "./pages/SettingsPage.vue";

const router = createRouter({
  history: createWebHistory(),
  scrollBehavior(_to, _from, saved) {
    return saved || { top: 0 };
  },
  routes: [
    { path: "/login", component: LoginPage, meta: { title: "登录" } },
    {
      path: "/oauth/authorize",
      component: OAuthConsentPage,
      meta: { title: "授权" },
    },
    {
      path: "/",
      component: TerraShell,
      children: [
        { path: "", component: DashboardPage, meta: { title: "概览" } },
        { path: "lunas", component: LunaListPage, meta: { title: "Luna" } },
        {
          path: "lunas/:id",
          component: LunaDetailPage,
          meta: { title: "Luna 详情" },
        },
        {
          path: "projects",
          component: ProjectListPage,
          meta: { title: "项目" },
        },
        {
          path: "projects/:id",
          component: ProjectDetailPage,
          meta: { title: "项目详情" },
        },
        { path: "audit", component: AuditPage, meta: { title: "审计" } },
        { path: "settings", component: SettingsPage, meta: { title: "配置" } },
        {
          path: ":pathMatch(.*)*",
          component: () => import("./pages/NotFoundPage.vue"),
          meta: { title: "页面不存在" },
        },
      ],
    },
  ],
});
router.afterEach((to) => {
  document.title = `${to.meta.title || "Terra"} · MCPC`;
});
window.addEventListener("mcpc-session-expired", () => {
  if (router.currentRoute.value.path !== "/login")
    void router.replace({
      path: "/login",
      query: { next: router.currentRoute.value.fullPath },
    });
});
export default router;
