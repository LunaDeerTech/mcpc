import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent } from "vue";
import { createMemoryHistory, createRouter } from "vue-router";
import LunaListPage from "../src/pages/LunaListPage.vue";
import { listLunas } from "../src/api";

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return { ...actual, listLunas: vi.fn() };
});

const RouterLinkStub = defineComponent({
  inheritAttrs: false,
  props: { to: { type: [String, Object], required: true } },
  template: '<a v-bind="$attrs"><slot /></a>',
});

const AppModalStub = defineComponent({
  props: { open: Boolean },
  template: '<div v-if="open"><slot /><slot name="footer" /></div>',
});

describe("LunaListPage layout", () => {
  beforeEach(() => {
    vi.mocked(listLunas).mockResolvedValue([
      {
        id: "96c883fe-60fb-4fdb-b83a-ee47a2e043c3",
        name: "DeerCloud",
        online: true,
        revoked: false,
        os: "darwin",
        arch: "arm64",
        version: "0.4.4",
        last_seen: "2026-09-15T00:00:00Z",
      },
    ]);
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it("keeps the UUID in its dedicated block-level value element", async () => {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: "/lunas", component: LunaListPage }],
    });
    await router.push("/lunas");
    await router.isReady();
    const wrapper = mount(LunaListPage, {
      global: {
        plugins: [router],
        stubs: {
          AppModal: AppModalStub,
          EnrollmentModal: true,
          RouterLink: RouterLinkStub,
        },
      },
    });
    await flushPromises();

    const value = wrapper.get(".luna-table .luna-id-value");
    expect(value.classes()).toContain("luna-id-value");
    expect(value.element.tagName).toBe("SPAN");
    expect(
      value.element.parentElement?.querySelector(".table-primary")?.textContent,
    ).toBe("DeerCloud");
    wrapper.unmount();
  });
});
