import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import AuditPage from "../src/pages/AuditPage.vue";
import { listAuditEvents, listProjects } from "../src/api";

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return {
    ...actual,
    listAuditEvents: vi.fn(),
    listProjects: vi.fn(),
  };
});

const emptyPage = {
  items: [],
  total: 0,
  page: 1,
  page_size: 50,
  has_next: false,
};

function mountPage() {
  return mount(AuditPage, {
    global: {
      stubs: {
        AppModal: true,
        RouterLink: true,
      },
    },
  });
}

describe("AuditPage states", () => {
  afterEach(() => {
    vi.clearAllMocks();
  });

  it("renders the empty state when the filtered page has no events", async () => {
    vi.mocked(listProjects).mockResolvedValue([]);
    vi.mocked(listAuditEvents).mockResolvedValue(emptyPage);

    const wrapper = mountPage();
    await flushPromises();

    expect(wrapper.text()).toContain("暂无审计记录");
    expect(wrapper.text()).toContain("MCP 请求进入 Terra 后");
    wrapper.unmount();
  });

  it("keeps the page usable and exposes a retry state when loading fails", async () => {
    vi.mocked(listProjects).mockResolvedValue([]);
    vi.mocked(listAuditEvents).mockRejectedValue(new Error("offline"));

    const wrapper = mountPage();
    await flushPromises();

    expect(wrapper.get('[role="alert"]').text()).toContain("数据加载失败");
    expect(wrapper.get('[role="alert"] button').text()).toContain("重试");
    wrapper.unmount();
  });

  it("requests the next server page and updates pagination state", async () => {
    vi.mocked(listProjects).mockResolvedValue([]);
    vi.mocked(listAuditEvents).mockImplementation(async (filters = {}) => ({
      items: [
        {
          id: `audit-${filters.page || 1}`,
          created_at: "2026-09-10T00:00:00Z",
          project_id: "project-id",
          project_name: "已删除项目",
          method: "tools/call",
          category: "business",
          outcome: "ok",
          duration_ms: 8,
          input_bytes: 12,
          output_bytes: 24,
          audit_queue_delay_ms: 3,
          diagnostic_code: "refresh_replay_grace",
        },
      ],
      total: 2,
      page: filters.page || 1,
      page_size: 1,
      has_next: (filters.page || 1) === 1,
    }));

    const wrapper = mountPage();
    await flushPromises();
    const next = wrapper
      .findAll("button")
      .find((button) => button.text().includes("下一页"));
    expect(next).toBeDefined();

    await next!.trigger("click");
    await flushPromises();

    expect(listAuditEvents).toHaveBeenLastCalledWith({
      projectId: undefined,
      category: undefined,
      page: 2,
    });
    expect(wrapper.text()).toContain("第 2 页 · 共 2 条");
    expect(wrapper.text()).toContain("refresh_replay_grace");
    const nextAfterUpdate = wrapper
      .findAll("button")
      .find((button) => button.text().includes("下一页"));
    expect(nextAfterUpdate?.attributes("disabled")).toBeDefined();
    wrapper.unmount();
  });
});
