import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent } from "vue";
import { createMemoryHistory, createRouter } from "vue-router";
import ProjectDetailPage from "../src/pages/ProjectDetailPage.vue";
import type {
  Luna,
  Mount,
  ProjectSummary,
  Tunnel,
  TunnelPage,
} from "../src/types";
import {
  addMount,
  closeTunnel,
  deleteTunnel,
  getMCPToken,
  listLunas,
  listMounts,
  listProjects,
  listTunnels,
  updateMount,
} from "../src/api";

const apiMocks = vi.hoisted(() => ({
  addMount: vi.fn(),
  closeTunnel: vi.fn(),
  deleteTunnel: vi.fn(),
  getMCPToken: vi.fn(),
  listLunas: vi.fn(),
  listMounts: vi.fn(),
  listProjects: vi.fn(),
  listTunnels: vi.fn(),
  updateMount: vi.fn(),
}));

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return { ...actual, ...apiMocks };
});

const PROJECT_ID = "project-id";

const project: ProjectSummary = {
  id: PROJECT_ID,
  name: "Tunnel project",
  created_at: "2026-09-15T00:00:00Z",
  mount_count: 0,
  mcp_url: "http://localhost/mcp/project-id",
};

const luna: Luna = {
  id: "luna-id",
  name: "Test Luna",
  online: true,
  revoked: false,
  os: "linux",
  arch: "amd64",
};

const emptyMounts: Mount[] = [];

function tunnel(id: string, status: Tunnel["status"]): Tunnel {
  return {
    tunnel_id: id,
    url: `https://public.example/${id}`,
    project_id: PROJECT_ID,
    mount_id: "mount-id",
    luna_id: luna.id,
    process_id: `process-${id}`,
    port: 3000,
    created_at: "2026-09-15T00:00:00Z",
    expires_at: "2026-09-16T00:00:00Z",
    request_count: 0,
    status,
  };
}

function page(items: Tunnel[], pageNumber: number, total: number): TunnelPage {
  return {
    items,
    page: pageNumber,
    page_size: 5,
    total,
    has_next: pageNumber * 5 < total,
  };
}

const RouterLinkStub = defineComponent({
  inheritAttrs: false,
  props: { to: { type: [String, Object], required: true } },
  template: '<a v-bind="$attrs"><slot /></a>',
});

const AppModalStub = defineComponent({
  props: {
    open: Boolean,
    title: { type: String, default: "" },
    busy: Boolean,
  },
  template: `<div v-if="open" class="modal-stub">
    <h2>{{ title }}</h2>
    <div class="modal-stub-content"><slot /></div>
    <div class="modal-stub-footer"><slot name="footer" /></div>
  </div>`,
});

async function mountPage() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: "/projects/:id", component: ProjectDetailPage }],
  });
  await router.push(`/projects/${PROJECT_ID}`);
  await router.isReady();
  const wrapper = mount(ProjectDetailPage, {
    global: {
      plugins: [router],
      stubs: {
        AppModal: AppModalStub,
        RouterLink: RouterLinkStub,
      },
    },
  });
  await flushPromises();
  return { router, wrapper };
}

describe("ProjectDetailPage tunnels", () => {
  beforeEach(() => {
    vi.mocked(listProjects).mockResolvedValue([project]);
    vi.mocked(listMounts).mockResolvedValue(emptyMounts);
    vi.mocked(listLunas).mockResolvedValue([luna]);
    vi.mocked(getMCPToken).mockResolvedValue({ active: false });
    vi.mocked(closeTunnel).mockResolvedValue({ closed: true });
    vi.mocked(deleteTunnel).mockResolvedValue({ deleted: true });
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it("offers a valid absolute path for the selected platform and accepts the Windows example", async () => {
    const windowsLuna: Luna = {
      ...luna,
      id: "windows-luna",
      name: "Windows PC",
      os: "windows",
    };
    const macLuna: Luna = { ...luna, id: "mac-luna", os: "darwin" };
    const windowsPath = "C:\\Users\\your-name\\Projects";
    vi.mocked(listLunas).mockResolvedValue([luna, macLuna, windowsLuna]);
    vi.mocked(listTunnels).mockResolvedValue(page([], 1, 0));
    vi.mocked(addMount).mockResolvedValue({
      id: "windows-mount",
      project_id: PROJECT_ID,
      luna_id: windowsLuna.id,
      luna_name: windowsLuna.name,
      alias: "Projects",
      description: "",
      path: windowsPath,
      read: true,
      write: false,
      execute: false,
      http_fetch: false,
      tunnel: false,
      computer_use: false,
    });
    const { wrapper } = await mountPage();
    await wrapper
      .findAll("button")
      .find((button) => button.text() === "添加挂载")!
      .trigger("click");

    const form = wrapper.get("#add-mount");
    const input = form.get("#mount-path");
    expect(input.attributes("placeholder")).toBe("/home/user/projects");
    await form.get("select").setValue(macLuna.id);
    expect(input.attributes("placeholder")).toBe("/Users/your-name/Projects");
    await form.get("select").setValue(windowsLuna.id);
    expect(input.attributes("placeholder")).toBe(windowsPath);
    await input.setValue(input.attributes("placeholder"));
    await form.trigger("submit");
    await flushPromises();

    expect(addMount).toHaveBeenCalledTimes(1);
    expect(addMount).toHaveBeenCalledWith(
      PROJECT_ID,
      expect.objectContaining({
        luna_id: windowsLuna.id,
        path: windowsPath,
        alias: "Projects",
      }),
    );
    expect(wrapper.find("#add-mount").exists()).toBe(false);
    wrapper.unmount();
  });

  it("saves and revokes desktop permission independently of directory permissions", async () => {
    const desktopMount: Mount = {
      id: "mount-id",
      project_id: PROJECT_ID,
      luna_id: luna.id,
      luna_name: luna.name,
      alias: "Desktop",
      description: "",
      path: "/desktop",
      read: false,
      write: false,
      execute: false,
      http_fetch: false,
      tunnel: false,
      computer_use: false,
    };
    vi.mocked(listMounts).mockImplementation(async () => [{ ...desktopMount }]);
    vi.mocked(listTunnels).mockResolvedValue(page([], 1, 0));
    vi.mocked(updateMount).mockImplementation(
      async (_projectID, _mountID, payload) => {
        desktopMount.computer_use = Boolean(payload.computer_use);
        return { updated: true };
      },
    );
    const { wrapper } = await mountPage();
    const edit = async () => {
      const button = wrapper
        .findAll(".mounts-table button")
        .find((node) => node.text().includes("编辑"));
      expect(button).toBeDefined();
      await button!.trigger("click");
    };
    await edit();
    let modal = wrapper.get(".modal-stub");
    const save = () =>
      wrapper.get(".modal-stub .modal-stub-footer .button.primary");
    expect(save().attributes("disabled")).toBeDefined();
    expect(modal.text()).toContain("不受挂载目录限制");
    await modal.get('[role="switch"][aria-label="桌面操作"]').trigger("click");
    expect(modal.text()).toContain("系统截图和输入权限");
    expect(modal.text()).not.toContain("此挂载当前不允许任何操作");
    expect(save().attributes("disabled")).toBeUndefined();
    await save().trigger("click");
    await flushPromises();
    expect(updateMount).toHaveBeenLastCalledWith(
      PROJECT_ID,
      desktopMount.id,
      expect.objectContaining({
        computer_use: true,
        read: false,
        execute: false,
      }),
    );
    expect(wrapper.get(".mounts-table .permission-chips").text()).toBe(
      "桌面操作",
    );

    await edit();
    modal = wrapper.get(".modal-stub");
    expect(
      modal
        .get('[role="switch"][aria-label="桌面操作"]')
        .attributes("aria-checked"),
    ).toBe("true");
    await modal.get('[role="switch"][aria-label="桌面操作"]').trigger("click");
    await save().trigger("click");
    await flushPromises();
    expect(updateMount).toHaveBeenLastCalledWith(
      PROJECT_ID,
      desktopMount.id,
      expect.objectContaining({ computer_use: false }),
    );
    expect(wrapper.get(".mounts-table .permission-chips").text()).toBe(
      "无权限",
    );
    wrapper.unmount();
  });

  it("switches between Bearer and OAuth connection instructions", async () => {
    vi.mocked(listTunnels).mockResolvedValue(page([], 1, 0));

    const { wrapper } = await mountPage();
    const panel = () => wrapper.get(".connection-panel");
    const modeBody = () => panel().get(".connection-mode-body");

    expect(panel().get("h2").text()).toBe("配置客户端连接（Bearer）");
    expect(modeBody().find(".connection-method-heading").exists()).toBe(false);
    expect(modeBody().text()).not.toContain("当前连接方式");
    expect(panel().get(".connection-mode-toggle").text()).toContain(
      "使用 OAuth 连接",
    );
    expect(modeBody().text()).toContain("生成令牌");
    expect(modeBody().text()).toContain("复制地址");

    await panel().get(".connection-mode-toggle").trigger("click");
    expect(panel().get("h2").text()).toBe("配置客户端连接（OAuth）");
    expect(modeBody().text()).toContain("OAuth 2.1/PKCE");
    expect(panel().get(".connection-mode-toggle").text()).toContain(
      "使用 Bearer Token 连接",
    );
    expect(modeBody().find(".endpoint-actions").exists()).toBe(false);

    await panel().get(".connection-mode-toggle").trigger("click");
    expect(panel().get("h2").text()).toBe("配置客户端连接（Bearer）");
    expect(modeBody().text()).toContain("生成令牌");
    wrapper.unmount();
  });

  it("shows active Bearer token controls and creation time", async () => {
    vi.mocked(getMCPToken).mockResolvedValue({
      active: true,
      created_at: "2026-09-15T01:20:00Z",
    });
    vi.mocked(listTunnels).mockResolvedValue(page([], 1, 0));

    const { wrapper } = await mountPage();
    const panel = wrapper.get(".connection-panel");

    expect(panel.text()).toContain("轮换令牌");
    expect(panel.text()).toContain("撤销令牌");
    expect(panel.text()).toContain("令牌生成于");
    expect(panel.text()).toContain("Bearer token 已启用");
    expect(panel.text()).not.toContain("当前连接方式");
    wrapper.unmount();
  });

  it("renders five tunnels and switches server pages", async () => {
    vi.mocked(listTunnels).mockImplementation(async (_id, pageNumber = 1) =>
      page(
        pageNumber === 1
          ? [
              tunnel("tunnel-6", "active"),
              tunnel("tunnel-5", "offline"),
              tunnel("tunnel-4", "closed"),
              tunnel("tunnel-3", "expired"),
              tunnel("tunnel-2", "active"),
            ]
          : [tunnel("tunnel-1", "closed")],
        pageNumber,
        6,
      ),
    );

    const { wrapper } = await mountPage();
    expect(listTunnels).toHaveBeenLastCalledWith(PROJECT_ID, 1);
    expect(wrapper.findAll(".tunnels-table tbody tr")).toHaveLength(5);
    expect(wrapper.text()).toContain("第 1 页 · 共 6 条");
    expect(
      wrapper
        .findAll(".tunnels-table .action-cell button")
        .map((button) => button.text()),
    ).toEqual(["关闭", "关闭", "删除", "删除", "关闭"]);

    const next = wrapper
      .findAll(".tunnel-pagination button")
      .find((button) => button.text().includes("下一页"));
    expect(next).toBeDefined();
    await next!.trigger("click");
    await flushPromises();

    expect(listTunnels).toHaveBeenLastCalledWith(PROJECT_ID, 2);
    expect(wrapper.findAll(".tunnels-table tbody tr")).toHaveLength(1);
    expect(wrapper.text()).toContain("第 2 页 · 共 6 条");
    wrapper.unmount();
  });

  it("closes active tunnels and confirms deletion for inactive tunnels", async () => {
    vi.mocked(listTunnels).mockResolvedValue(
      page(
        [tunnel("active-tunnel", "active"), tunnel("closed-tunnel", "closed")],
        1,
        2,
      ),
    );
    const { wrapper } = await mountPage();

    const activeRow = wrapper
      .findAll(".tunnels-table tbody tr")
      .find((row) => row.text().includes("active-tunnel"));
    await activeRow!.get(".action-cell button").trigger("click");
    await flushPromises();
    expect(closeTunnel).toHaveBeenCalledWith(PROJECT_ID, "active-tunnel");

    const closedRow = wrapper
      .findAll(".tunnels-table tbody tr")
      .find((row) => row.text().includes("closed-tunnel"));
    await closedRow!.get(".action-cell button").trigger("click");
    expect(wrapper.find(".modal-stub").text()).toContain("删除公网隧道");
    expect(wrapper.find(".modal-stub").text()).toContain("无法恢复");

    await wrapper.find(".modal-stub .button.danger").trigger("click");
    await flushPromises();
    expect(deleteTunnel).toHaveBeenCalledWith(PROJECT_ID, "closed-tunnel");
    wrapper.unmount();
  });

  it("returns to the previous page after deleting its last tunnel", async () => {
    let deleted = false;
    vi.mocked(listTunnels).mockImplementation(async (_id, pageNumber = 1) => {
      if (pageNumber === 2)
        return deleted
          ? page([], 2, 5)
          : page([tunnel("last-tunnel", "expired")], 2, 6);
      return page(
        [
          tunnel("tunnel-5", "active"),
          tunnel("tunnel-4", "active"),
          tunnel("tunnel-3", "active"),
          tunnel("tunnel-2", "active"),
          tunnel("tunnel-1", "active"),
        ],
        1,
        deleted ? 5 : 6,
      );
    });
    vi.mocked(deleteTunnel).mockImplementation(async () => {
      deleted = true;
      return { deleted: true };
    });

    const { wrapper } = await mountPage();
    const next = wrapper
      .findAll(".tunnel-pagination button")
      .find((button) => button.text().includes("下一页"));
    await next!.trigger("click");
    await flushPromises();

    await wrapper
      .find(".tunnels-table tbody tr .action-cell button")
      .trigger("click");
    await wrapper.find(".modal-stub .button.danger").trigger("click");
    await flushPromises();

    expect(deleteTunnel).toHaveBeenCalledWith(PROJECT_ID, "last-tunnel");
    expect(listTunnels).toHaveBeenLastCalledWith(PROJECT_ID, 1);
    expect(wrapper.text()).toContain("第 1 页 · 共 5 条");
    wrapper.unmount();
  });
});
