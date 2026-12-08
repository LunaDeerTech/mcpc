import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { enableAutoUnmount, flushPromises, mount } from "@vue/test-utils";
import { defineComponent } from "vue";
import EnrollmentModal from "../src/components/EnrollmentModal.vue";

const AppModalStub = defineComponent({
  props: { open: Boolean },
  template: '<div v-if="open"><slot /><slot name="footer" /></div>',
});
const unixCommand = "curl installer | sh";
const windowsCommand = "PowerShell installer -Token 'one-time-token'";

function mountModal(targetOs?: string, windowsInstallCommand = windowsCommand) {
  return mount(EnrollmentModal, {
    props: {
      result: {
        token: "one-time-token",
        install_command: unixCommand,
        windows_install_command: windowsInstallCommand,
      },
      name: "My PC",
      lunaId: "luna-id",
      targetOs,
    },
    global: {
      stubs: {
        AppModal: AppModalStub,
        RouterLink: true,
        ValueField: true,
      },
    },
  });
}

enableAutoUnmount(afterEach);
afterEach(() => vi.restoreAllMocks());

describe("enrollment platform selection", () => {
  const writeText = vi.fn();

  beforeEach(() => {
    vi.spyOn(navigator, "platform", "get").mockReturnValue("Linux x86_64");
    writeText.mockReset().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText },
    });
  });

  it("exposes both platforms for a new device and copies the selected PowerShell command", async () => {
    const wrapper = mountModal();
    expect(wrapper.get('[role="tablist"]').text()).toContain("macOS / Linux");
    expect(wrapper.get('[role="tablist"]').text()).toContain(
      "Windows（PowerShell）",
    );
    expect(wrapper.get(".command-block code").text()).toBe(unixCommand);
    await wrapper.get('[role="tab"][value="windows"]').trigger("click");
    expect(wrapper.get(".command-block code").text()).toBe(windowsCommand);
    await wrapper.get('[aria-label="复制命令"]').trigger("click");
    expect(writeText).toHaveBeenCalledWith(windowsCommand);
    expect(wrapper.get(".install-steps").text()).toContain("PowerShell");
    expect(wrapper.get(".install-steps").text()).toContain("此账户登录时自动启动");
  });

  it("starts with PowerShell for a known Windows device", () => {
    const wrapper = mountModal("windows");
    expect(
      wrapper.get('[role="tab"][value="windows"]').attributes("aria-selected"),
    ).toBe("true");
    expect(wrapper.get(".command-block code").text()).toBe(windowsCommand);
  });

  it.each([
    ["Win32", "windows", windowsCommand],
    ["MacIntel", "unix", unixCommand],
    ["Linux x86_64", "unix", unixCommand],
  ])(
    "selects the browser platform %s for a new Luna",
    (platform, target, command) => {
      vi.spyOn(navigator, "platform", "get").mockReturnValue(platform);
      const wrapper = mountModal();
      expect(
        wrapper
          .get(`[role="tab"][value="${target}"]`)
          .attributes("aria-selected"),
      ).toBe("true");
      expect(wrapper.get(".command-block code").text()).toBe(command);
    },
  );

  it.each(["linux", "darwin"])(
    "uses the known device OS %s even from a Windows browser",
    (targetOs) => {
      vi.spyOn(navigator, "platform", "get").mockReturnValue("Win32");
      const wrapper = mountModal(targetOs);
      expect(
        wrapper.get('[role="tab"][value="unix"]').attributes("aria-selected"),
      ).toBe("true");
      expect(wrapper.get(".command-block code").text()).toBe(unixCommand);
    },
  );

  it("keeps a manual choice until another enrollment is opened", async () => {
    vi.spyOn(navigator, "platform", "get").mockReturnValue("Win32");
    const wrapper = mountModal();
    await wrapper.get('[role="tab"][value="unix"]').trigger("click");
    await wrapper.setProps({ name: "Renamed PC" });
    expect(wrapper.get(".command-block code").text()).toBe(unixCommand);
    await wrapper.get('[aria-label="复制命令"]').trigger("click");
    expect(writeText).toHaveBeenCalledWith(unixCommand);
    await wrapper.setProps({ result: null });
    await wrapper.setProps({
      result: {
        token: "next-token",
        install_command: "next Unix command",
        windows_install_command: "next Windows command",
      },
    });
    expect(
      wrapper.get('[role="tab"][value="windows"]').attributes("aria-selected"),
    ).toBe("true");
    expect(wrapper.get(".command-block code").text()).toBe(
      "next Windows command",
    );
  });

  it("clears the copied indicator and close confirmation state when the platform changes", async () => {
    const wrapper = mountModal();
    await wrapper.get('[aria-label="复制命令"]').trigger("click");
    await flushPromises();
    expect(wrapper.get('[aria-label="复制命令"]').text()).toBe("已复制");
    await wrapper.get('[role="tab"][value="windows"]').trigger("click");
    expect(wrapper.get('[aria-label="复制命令"]').text()).toBe("复制命令");
    await wrapper.get(".modal-actions .button.primary").trigger("click");
    expect(wrapper.emitted("close")).toBeUndefined();
    expect(wrapper.get('[role="alert"]').text()).toContain("尚未复制安装命令");
    await wrapper.get('[aria-label="复制命令"]').trigger("click");
    expect(writeText).toHaveBeenLastCalledWith(windowsCommand);
    await wrapper.get(".modal-actions .button.primary").trigger("click");
    expect(wrapper.emitted("close")).toHaveLength(1);
  });

  it("keeps Windows selectable and shows a diagnostic if Terra omitted its command", async () => {
    const wrapper = mountModal(undefined, "");
    await wrapper.setProps({
      result: { token: "one-time-token", install_command: unixCommand },
    });
    await wrapper.get('[role="tab"][value="windows"]').trigger("click");
    expect(wrapper.find(".command-block").exists()).toBe(false);
    expect(wrapper.find('[aria-label="复制命令"]').exists()).toBe(false);
    expect(wrapper.get('[role="alert"]').text()).toContain("升级 Terra");
    expect(wrapper.get('[role="alert"]').text()).toContain("刷新页面");
    expect(writeText).not.toHaveBeenCalled();
    await wrapper.get('[role="tab"][value="unix"]').trigger("click");
    expect(wrapper.get(".command-block code").text()).toBe(unixCommand);
  });
});
