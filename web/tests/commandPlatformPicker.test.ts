import { afterEach, describe, expect, it } from "vitest";
import { enableAutoUnmount, mount } from "@vue/test-utils";
import { defineComponent, ref } from "vue";
import CommandPlatformPicker from "../src/components/CommandPlatformPicker.vue";

const Host = defineComponent({
  components: { CommandPlatformPicker },
  setup() {
    const target = ref<"unix" | "windows">("unix");
    return { target };
  },
  template: `<CommandPlatformPicker v-model="target" name="test-platform">
    <code>{{ target === 'windows' ? 'PowerShell install' : 'curl install' }}</code>
  </CommandPlatformPicker>`,
});

enableAutoUnmount(afterEach);

describe("command platform tabs", () => {
  it("connects tabs to panels and renders only the selected command", async () => {
    const wrapper = mount(Host);
    expect(wrapper.get('[role="tablist"]').attributes("aria-label")).toBe(
      "目标系统",
    );
    const tabs = wrapper.findAll('[role="tab"]');
    expect(tabs.map((tab) => tab.text())).toEqual([
      "macOS / Linux",
      "Windows（PowerShell）",
    ]);
    for (const tab of tabs) {
      expect(tab.element.tagName).toBe("BUTTON");
      const panel = wrapper.get(`#${tab.attributes("aria-controls")}`);
      expect(panel.attributes("role")).toBe("tabpanel");
      expect(panel.attributes("aria-labelledby")).toBe(tab.attributes("id"));
    }
    expect(tabs[0].attributes("aria-selected")).toBe("true");
    expect(tabs[0].attributes("tabindex")).toBe("0");
    expect(tabs[1].attributes("tabindex")).toBe("-1");
    expect(wrapper.get('[role="tabpanel"]:not([hidden]) code').text()).toBe(
      "curl install",
    );
    expect(wrapper.get('[role="tabpanel"][hidden]').text()).toBe("");

    await tabs[1].trigger("click");
    expect(tabs[1].attributes("aria-selected")).toBe("true");
    expect(tabs[1].attributes("tabindex")).toBe("0");
    expect(tabs[0].attributes("tabindex")).toBe("-1");
    expect(wrapper.findAll("code")).toHaveLength(1);
    expect(wrapper.get('[role="tabpanel"]:not([hidden]) code').text()).toBe(
      "PowerShell install",
    );
    expect(wrapper.get('[role="tabpanel"][hidden]').text()).toBe("");
  });

  it("moves focus and selects tabs with arrows, Home and End", async () => {
    const wrapper = mount(Host, { attachTo: document.body });
    const tabs = wrapper.findAll<HTMLButtonElement>('[role="tab"]');
    tabs[0].element.focus();
    for (const [from, key, to] of [
      [0, "ArrowRight", 1],
      [1, "ArrowRight", 0],
      [0, "ArrowLeft", 1],
      [1, "Home", 0],
      [0, "End", 1],
      [1, "ArrowLeft", 0],
    ] as const) {
      await tabs[from].trigger("keydown", { key });
      expect(document.activeElement).toBe(tabs[to].element);
      expect(tabs[to].attributes("aria-selected")).toBe("true");
      expect(tabs[to].attributes("tabindex")).toBe("0");
      expect(tabs[1 - to].attributes("tabindex")).toBe("-1");
    }
    await tabs[0].trigger("keydown", { key: "Tab" });
    expect(tabs[0].attributes("aria-selected")).toBe("true");
  });
});
