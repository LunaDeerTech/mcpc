import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { enableAutoUnmount, flushPromises, mount } from "@vue/test-utils";
import { defineComponent } from "vue";
import { createMemoryHistory, createRouter } from "vue-router";
import LunaDetailPage from "../src/pages/LunaDetailPage.vue";
import {
  browseLuna,
  listLunas,
  getLunaUpdate,
  startLunaUpdate,
  rotateLunaToken,
  updateLunaKeepAwake,
} from "../src/api";
import LunaKeepAwakeSettings from "../src/components/LunaKeepAwakeSettings.vue";
import type { Luna, LunaUpdateView } from "../src/types";

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return {
    ...actual,
    browseLuna: vi.fn(),
    listLunas: vi.fn(),
    getLunaUpdate: vi.fn(),
    startLunaUpdate: vi.fn(),
    rotateLunaToken: vi.fn(),
    updateLunaKeepAwake: vi.fn(),
  };
});

const AppModalStub = defineComponent({
  props: { open: Boolean },
  template: '<div v-if="open"><slot /><slot name="footer" /></div>',
});

const lunaID = "96c883fe-60fb-4fdb-b83a-ee47a2e043c3";
const ready: LunaUpdateView = {
  state: "ready",
  can_update: true,
  current_version: "0.5.0",
  target_version: "0.6.0",
};
const updating: LunaUpdateView = {
  ...ready,
  state: "updating",
  can_update: false,
};
const succeeded: LunaUpdateView = {
  ...updating,
  state: "succeeded",
  current_version: "0.6.0",
};
const unixUpdate = "curl -fsSL https://terra.example/install.sh | sh";
const windowsUpdate =
  "& ([scriptblock]::Create((irm 'https://terra.example/install.ps1')))";

async function mountPage(overrides: Partial<Luna> = {}) {
  vi.mocked(listLunas).mockResolvedValue([
    {
      id: lunaID,
      name: "Workstation",
      online: true,
      revoked: false,
      os: "windows",
      arch: "amd64",
      version: "0.5.0",
      ...overrides,
    },
  ]);
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: "/lunas/:id", component: LunaDetailPage }],
  });
  await router.push(`/lunas/${lunaID}`);
  await router.isReady();
  const wrapper = mount(LunaDetailPage, {
    global: {
      plugins: [router],
      stubs: { AppModal: AppModalStub, RouterLink: true },
    },
  });
  await flushPromises();
  return wrapper;
}

enableAutoUnmount(afterEach);

describe("LunaDetailPage platform commands", () => {
  const writeText = vi.fn();

  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(getLunaUpdate).mockResolvedValue({
      ...ready,
      state: "unavailable",
      can_update: false,
    });
    writeText.mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText },
    });
  });

  it("saves keep-awake settings from the detail page and refreshes the actual device result", async () => {
    const wrapper = await mountPage({
      keep_awake: {
        mode: "display",
        revision: 1,
        capable: true,
        status: { mode: "display", revision: 1, active: true, supported: true },
      },
    });
    const desired = { mode: "system" as const, revision: 2, capable: true };
    const applied = {
      ...desired,
      status: {
        mode: "system" as const,
        revision: 2,
        active: true,
        supported: true,
      },
    };
    vi.mocked(updateLunaKeepAwake).mockResolvedValue(desired);
    vi.mocked(listLunas).mockResolvedValue([
      {
        ...wrapper.getComponent(LunaKeepAwakeSettings).props("luna"),
        keep_awake: applied,
      },
    ]);
    const settings = wrapper.get(".keep-awake-settings");
    await settings.get('input[value="system"]').setValue();
    await settings.get("form").trigger("submit");
    await flushPromises();
    expect(updateLunaKeepAwake).toHaveBeenCalledWith(lunaID, "system");
    expect(settings.get(".keep-awake-desired").text()).toContain(
      "仅保持系统唤醒",
    );
    expect(settings.get(".keep-awake-status").text()).toContain("已生效");
    expect(
      settings.get('button[type="submit"]').attributes("disabled"),
    ).toBeDefined();
  });

  it.each([
    ["windows", "C:\\Users\\your-name\\Projects"],
    ["linux", "/home/user/projects"],
    ["darwin", "/Users/your-name/Projects"],
  ])(
    "can browse the suggested absolute path for %s",
    async (os, expectedPath) => {
      vi.mocked(browseLuna).mockResolvedValue({
        path: expectedPath,
        entries: [],
      });
      const wrapper = await mountPage({ os });
      const input = wrapper.get("#browse-path");
      expect(input.attributes("placeholder")).toBe(expectedPath);
      await input.setValue(input.attributes("placeholder"));
      await wrapper.get(".browse-form").trigger("submit");
      await flushPromises();
      expect(browseLuna).toHaveBeenCalledWith(lunaID, expectedPath);
      expect(wrapper.find("#browse-error").exists()).toBe(false);
      expect(wrapper.get(".directory-result").text()).toContain("此目录为空");
    },
  );

  it("loads the next directory page without losing previous entries", async () => {
    const browse = vi.mocked(browseLuna);
    browse.mockResolvedValueOnce({
      path: ".", canonical_mount_path: "/srv/data",
      entries: [{ name: "alpha", directory: true }], next_cursor: "first-page",
    }).mockResolvedValueOnce({
      path: ".", canonical_mount_path: "/srv/data",
      entries: [{ name: "bravo", directory: true }],
    });
    const wrapper = await mountPage({ os: "linux" });
    await wrapper.get("#browse-path").setValue("/srv/data");
    await wrapper.get(".browse-form").trigger("submit");
    await flushPromises();
    const result = wrapper.get(".directory-result");
    await result.findAll("button").find((b) => b.text() === "加载更多")!.trigger("click");
    await flushPromises();
    expect(browse).toHaveBeenCalledWith(lunaID, "/srv/data", "first-page");
    expect(result.findAll(".file-name").map((el) => el.text())).toEqual(["alpha", "bravo"]);
    expect(result.text()).not.toContain("加载更多");
  });

  it("starts one update, waits for the device to report the target version, and stops polling", async () => {
    vi.useFakeTimers();
    try {
      vi.mocked(getLunaUpdate)
        .mockResolvedValueOnce(ready)
        .mockResolvedValue(succeeded);
      let accepted!: (view: LunaUpdateView) => void;
      vi.mocked(startLunaUpdate).mockReturnValue(
        new Promise((resolve) => {
          accepted = resolve;
        }),
      );
      const wrapper = await mountPage();
      await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");
      await flushPromises();
      const start = wrapper
        .findAll("button")
        .find((el) => el.text() === "远程更新")!;
      await start.trigger("click");
      await start.trigger("click");
      expect(start.attributes("disabled")).toBeDefined();
      expect(startLunaUpdate).toHaveBeenCalledTimes(1);
      expect(startLunaUpdate).toHaveBeenCalledWith(lunaID);
      accepted(updating);
      await flushPromises();
      expect(wrapper.text()).toContain("等待 Luna");
      expect(wrapper.get(".version-value").text()).toContain("0.5.0");
      await vi.advanceTimersByTimeAsync(2000);
      await flushPromises();
      expect(wrapper.text()).toContain("更新成功");
      expect(wrapper.get(".version-value").text()).toContain("0.6.0");
      await vi.advanceTimersByTimeAsync(5000);
      expect(getLunaUpdate).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it.each([true, false])(
    "only offers manual retry when an unconfirmed update remains eligible: %s",
    async (canUpdate) => {
      vi.mocked(getLunaUpdate).mockResolvedValue({
        ...ready,
        state: "unconfirmed",
        can_update: canUpdate,
        message: "等待设备重新连接。",
      });
      const wrapper = await mountPage();
      await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");
      await flushPromises();
      expect(wrapper.text()).toContain("更新结果待确认");
      expect(wrapper.text()).toContain("等待设备重新连接");
      expect(wrapper.text().includes("由 Luna 托管的进程")).toBe(canUpdate);
      const retry = wrapper
        .findAll("button")
        .find((button) => button.text() === "重试更新");
      expect(Boolean(retry)).toBe(canUpdate);
      const refresh = wrapper.get('.notice[role="status"] button');
      await refresh.trigger("click");
      await flushPromises();
      expect(getLunaUpdate).toHaveBeenCalledTimes(2);
      expect(startLunaUpdate).not.toHaveBeenCalled();
    },
  );

  it("recovers from a lost POST acknowledgement by reading status without resending", async () => {
    vi.mocked(getLunaUpdate)
      .mockResolvedValueOnce(ready)
      .mockResolvedValue(updating);
    vi.mocked(startLunaUpdate).mockRejectedValue(new Error("连接中断"));
    const wrapper = await mountPage();
    await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");
    await flushPromises();
    await wrapper
      .findAll("button")
      .find((button) => button.text() === "远程更新")!
      .trigger("click");
    await flushPromises();
    const alert = wrapper.get('.error-banner[role="alert"]');
    expect(alert.text()).toContain("连接中断");
    expect(
      wrapper.findAll("button").some((button) => button.text() === "远程更新"),
    ).toBe(false);
    await alert.get("button").trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("等待 Luna");
    expect(startLunaUpdate).toHaveBeenCalledTimes(1);
  });

  it("reloads in-progress status on reopening and discards an older in-flight read", async () => {
    let delayed!: (view: LunaUpdateView) => void;
    vi.mocked(getLunaUpdate)
      .mockReturnValueOnce(
        new Promise((resolve) => {
          delayed = resolve;
        }),
      )
      .mockResolvedValueOnce(updating);
    const wrapper = await mountPage();
    const open = wrapper.get('[aria-label="更新 Luna 客户端"]');
    await open.trigger("click");
    const firstSignal = vi.mocked(getLunaUpdate).mock.calls[0][1];
    await wrapper
      .findAll("button")
      .find((button) => button.text() === "关闭")!
      .trigger("click");
    expect(firstSignal?.aborted).toBe(true);
    await open.trigger("click");
    await flushPromises();
    delayed(succeeded);
    await flushPromises();
    expect(wrapper.text()).toContain("等待 Luna");
    expect(wrapper.text()).not.toContain("更新成功");
    expect(wrapper.get(".version-value").text()).toContain("0.5.0");
  });

  it("defaults a Windows device to PowerShell and copies the selected platform command", async () => {
    const wrapper = await mountPage({
      update_command: "legacy update command",
      unix_update_command: unixUpdate,
      windows_update_command: windowsUpdate,
    });
    await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");

    expect(
      wrapper.get('[role="tab"][value="windows"]').attributes("aria-selected"),
    ).toBe("true");
    expect(wrapper.get(".command-block code").text()).toBe(windowsUpdate);
    expect(wrapper.text()).toContain("PowerShell");
    await wrapper
      .get('.command-block [aria-label="复制命令"]')
      .trigger("click");
    expect(writeText).toHaveBeenLastCalledWith(windowsUpdate);

    await wrapper.get('[role="tab"][value="unix"]').trigger("click");
    expect(wrapper.get(".command-block code").text()).toBe(unixUpdate);
    await wrapper
      .get('.command-block [aria-label="复制命令"]')
      .trigger("click");
    expect(writeText).toHaveBeenLastCalledWith(unixUpdate);
  });

  it("lets a device that has not reported its OS select the server-provided Windows command", async () => {
    const wrapper = await mountPage({
      os: undefined,
      unix_update_command: unixUpdate,
      windows_update_command: windowsUpdate,
    });
    await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");

    expect(wrapper.get(".command-block code").text()).toBe(unixUpdate);
    await wrapper.get('[role="tab"][value="windows"]').trigger("click");
    expect(wrapper.get(".command-block code").text()).toBe(windowsUpdate);
    await wrapper
      .get('.command-block [aria-label="复制命令"]')
      .trigger("click");
    expect(writeText).toHaveBeenCalledWith(windowsUpdate);
  });

  it.each(["linux", "darwin", undefined])(
    "keeps a legacy Unix update command usable for OS %s without offering it for Windows",
    async (os) => {
      const wrapper = await mountPage({ os, update_command: unixUpdate });
      await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");

      expect(wrapper.get(".command-block code").text()).toBe(unixUpdate);
      await wrapper.get('[role="tab"][value="windows"]').trigger("click");
      expect(wrapper.find(".command-block").exists()).toBe(false);
      expect(wrapper.find('[aria-label="复制命令"]').exists()).toBe(false);
      expect(wrapper.get('[role="alert"]').text()).toContain("Terra");
    },
  );

  it("uses a legacy Windows command only for the Windows device platform", async () => {
    const wrapper = await mountPage({ update_command: windowsUpdate });
    await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");

    expect(wrapper.get(".command-block code").text()).toBe(windowsUpdate);
    await wrapper
      .get('.command-block [aria-label="复制命令"]')
      .trigger("click");
    expect(writeText).toHaveBeenCalledWith(windowsUpdate);
    await wrapper.get('[role="tab"][value="unix"]').trigger("click");
    expect(wrapper.find(".command-block").exists()).toBe(false);
    expect(wrapper.find('[aria-label="复制命令"]').exists()).toBe(false);
    expect(wrapper.get('[role="alert"]').text()).toContain("Terra");
  });

  it("does not expose a legacy curl command as a Windows update", async () => {
    const wrapper = await mountPage({ update_command: unixUpdate });
    await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");
    expect(wrapper.find(".command-block").exists()).toBe(false);
    expect(wrapper.find('[aria-label="复制命令"]').exists()).toBe(false);
    expect(wrapper.get('[role="alert"]').text()).toContain("Terra");
    expect(writeText).not.toHaveBeenCalled();
  });

  it("shows an actionable error when no command is available instead of deriving a URL from the browser", async () => {
    const wrapper = await mountPage({ os: "linux" });
    await wrapper.get('[aria-label="更新 Luna 客户端"]').trigger("click");

    expect(wrapper.find(".command-block").exists()).toBe(false);
    expect(wrapper.find('[aria-label="复制命令"]').exists()).toBe(false);
    expect(wrapper.get('[role="alert"]').text()).toMatch(/刷新|升级/);
    expect(wrapper.get('[role="alert"]').text()).toContain("Terra");
    await wrapper.get('[role="tab"][value="windows"]').trigger("click");
    expect(wrapper.find(".command-block").exists()).toBe(false);
    expect(wrapper.find('[aria-label="复制命令"]').exists()).toBe(false);
    expect(writeText).not.toHaveBeenCalled();
  });

  it("opens rotated Windows credentials with the PowerShell installation command selected", async () => {
    const unixInstall = `${unixUpdate} -s -- --token rotated-token`;
    const windowsInstall = `${windowsUpdate} -Token 'rotated-token'`;
    vi.mocked(rotateLunaToken).mockResolvedValue({
      token: "rotated-token",
      install_command: unixInstall,
      windows_install_command: windowsInstall,
    });
    const wrapper = await mountPage();

    await wrapper
      .findAll("button")
      .find((button) => button.text() === "轮换设备凭据")!
      .trigger("click");
    await wrapper
      .findAll("button")
      .find((button) => button.text() === "确认轮换")!
      .trigger("click");
    await flushPromises();

    expect(rotateLunaToken).toHaveBeenCalledTimes(1);
    expect(rotateLunaToken).toHaveBeenCalledWith(lunaID);
    expect(
      wrapper.get('[role="tab"][value="windows"]').attributes("aria-selected"),
    ).toBe("true");
    expect(wrapper.get(".command-block code").text()).toBe(windowsInstall);
    expect(wrapper.get(".install-steps").text()).toContain("PowerShell");
    await wrapper
      .get('.command-block [aria-label="复制命令"]')
      .trigger("click");
    expect(writeText).toHaveBeenCalledWith(windowsInstall);
    await wrapper.get('[role="tab"][value="unix"]').trigger("click");
    expect(wrapper.get(".command-block code").text()).toBe(unixInstall);
  });
});
