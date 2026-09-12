import { mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import InlineCopyValue from "../src/components/InlineCopyValue.vue";

describe("InlineCopyValue", () => {
  const writeText = vi.fn();

  beforeEach(() => {
    writeText.mockReset();
    writeText.mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText },
    });
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("copies the complete raw value without any expand interaction", async () => {
    const value = "12345678-1234-1234-1234-123456789abc";
    const wrapper = mount(InlineCopyValue, { props: { value } });

    expect(wrapper.find("details").exists()).toBe(false);
    expect(wrapper.text()).not.toContain("展开");

    await wrapper.get("button").trigger("click");

    expect(writeText).toHaveBeenCalledTimes(1);
    expect(writeText).toHaveBeenCalledWith(value);
    expect(wrapper.get("button").text()).toBe("已复制");
  });

  it("can expose the full value as a native hover tooltip", () => {
    const value = "/a/very/long/path/to/a/project/directory";
    const wrapper = mount(InlineCopyValue, {
      props: { value, tooltip: true },
    });

    expect(wrapper.get("code").attributes("title")).toBe(value);
  });
});
