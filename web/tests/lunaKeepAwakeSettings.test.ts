import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import LunaKeepAwakeSettings from "../src/components/LunaKeepAwakeSettings.vue";
import { updateLunaKeepAwake } from "../src/api";
import type { KeepAwakeMode, KeepAwakeView, Luna } from "../src/types";

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return { ...actual, updateLunaKeepAwake: vi.fn() };
});

function applied(mode: KeepAwakeMode = "off", revision = 3): KeepAwakeView {
  return {
    mode,
    revision,
    capable: true,
    status: { mode, revision, active: mode !== "off", supported: true },
  };
}

function pending(mode: KeepAwakeMode = "system", revision = 4): KeepAwakeView {
  return { mode, revision, capable: true };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (cause: Error) => void;
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise;
    reject = rejectPromise;
  });
  return { promise, resolve, reject };
}

function device(keepAwake = applied(), overrides: Partial<Luna> = {}): Luna {
  return {
    id: "desktop-luna",
    name: "Workstation",
    os: "windows",
    online: true,
    revoked: false,
    keep_awake: keepAwake,
    ...overrides,
  };
}

const wrappers: VueWrapper[] = [];

function mountSettings(luna = device()) {
  const refresh = vi.fn<() => Promise<void>>().mockResolvedValue(undefined);
  const wrapper = mount(LunaKeepAwakeSettings, {
    attachTo: document.body,
    props: { luna, refresh },
  });
  wrappers.push(wrapper);
  return { wrapper, refresh, luna };
}

async function save(wrapper: VueWrapper, label = "保存设置") {
  const button = wrapper
    .findAll("button")
    .find((element) => element.text() === label);
  expect(button).toBeDefined();
  await button!.trigger("click");
  await flushPromises();
}

describe("LunaKeepAwakeSettings", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.useFakeTimers();
  });

  afterEach(() => {
    wrappers.splice(0).forEach((wrapper) => wrapper.unmount());
    document.body.replaceChildren();
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it("saves the selected mode and emits the server view for the host to apply", async () => {
    const view = pending("display");
    vi.mocked(updateLunaKeepAwake).mockResolvedValue(view);
    const { wrapper, luna } = mountSettings();
    const savedLabel = wrapper.get(".keep-awake-desired").text();

    await wrapper.get('input[type="radio"][value="display"]').setValue();
    expect(wrapper.get(".keep-awake-desired").text()).toBe(savedLabel);
    await save(wrapper);

    expect(updateLunaKeepAwake).toHaveBeenCalledTimes(1);
    expect(updateLunaKeepAwake).toHaveBeenCalledWith(luna.id, "display");
    expect(wrapper.emitted("updated")).toEqual([[view]]);
    expect(luna.keep_awake).toEqual(applied());
    await wrapper.setProps({ luna: { ...luna, keep_awake: view } });
    expect(wrapper.get(".keep-awake-desired").text()).not.toBe(savedLabel);
    expect(wrapper.get(".keep-awake-status").text()).toMatch(/等待|同步/);
  });

  it("saves an offline device setting for its next connection without polling", async () => {
    const view = pending();
    vi.mocked(updateLunaKeepAwake).mockResolvedValue(view);
    const { wrapper, refresh, luna } = mountSettings(
      device(applied(), { online: false }),
    );
    expect(wrapper.get(".keep-awake-status").text()).toContain("离线");
    await wrapper.get('input[type="radio"][value="system"]').setValue();
    await save(wrapper);
    expect(updateLunaKeepAwake).toHaveBeenCalledWith(luna.id, "system");
    await wrapper.setProps({ luna: { ...luna, keep_awake: view } });
    expect(wrapper.get(".keep-awake-status").text()).toContain("下一次连接");
    expect(refresh).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(12000);
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  it("explains that an older Luna needs updating and does not poll it", async () => {
    const { wrapper, refresh } = mountSettings(
      device({ ...pending(), capable: false }),
    );
    expect(wrapper.get(".keep-awake-status").text()).toContain("更新 Luna");
    await vi.advanceTimersByTimeAsync(12000);
    expect(refresh).not.toHaveBeenCalled();
  });

  it("explains missing Terra support and disables setting changes when the view is absent", async () => {
    const { wrapper, refresh } = mountSettings(
      device(applied(), { keep_awake: undefined }),
    );
    expect(wrapper.get(".keep-awake-status").text()).toContain("升级 Terra");
    expect(wrapper.get("fieldset").attributes("disabled")).toBeDefined();
    expect(
      wrapper.get('button[type="submit"]').attributes("disabled"),
    ).toBeDefined();
    await vi.advanceTimersByTimeAsync(12000);
    expect(refresh).not.toHaveBeenCalled();
  });

  it("shows the device's unsupported reason instead of claiming a saved setting is active", () => {
    const view = applied("display");
    view.status = {
      ...view.status!,
      active: false,
      supported: false,
      reason: "Display power control is unavailable in this session",
    };
    const { wrapper } = mountSettings(device(view));
    expect(wrapper.get(".keep-awake-reason").text()).toContain(
      "Display power control is unavailable in this session",
    );
    expect(wrapper.get(".keep-awake-status").text()).not.toContain("已生效");
  });

  it.each(["off", "system"] as const)(
    "treats a matching %s status with an error as failed and lets the user retry the same mode",
    async (mode) => {
      const view = applied(mode);
      view.status!.reason = "Unable to apply power settings";
      const updated = pending(mode, view.revision + 1);
      vi.mocked(updateLunaKeepAwake).mockResolvedValue(updated);
      const { wrapper, luna } = mountSettings(device(view));

      const status = wrapper.get(".keep-awake-status").text();
      expect(status).not.toContain("已关闭");
      expect(status).not.toContain("已生效");
      expect(status).toContain("未能应用");
      expect(wrapper.get(".keep-awake-reason").text()).toContain(
        "Unable to apply power settings",
      );
      expect(
        wrapper.get('button[type="submit"]').attributes("disabled"),
      ).toBeUndefined();
      await save(wrapper, "重试应用");

      expect(updateLunaKeepAwake).toHaveBeenCalledWith(luna.id, mode);
      expect(wrapper.emitted("updated")).toEqual([[updated]]);
      await wrapper.setProps({ luna: { ...luna, keep_awake: updated } });
      expect(wrapper.get(".keep-awake-status").text()).toContain("等待");
      expect(wrapper.find(".keep-awake-reason").exists()).toBe(false);
    },
  );

  it("lets the user retry the desired mode after an unsupported response", async () => {
    const view = applied("display");
    view.status = { ...view.status!, active: false, supported: false };
    const updated = applied("display", view.revision + 1);
    vi.mocked(updateLunaKeepAwake).mockResolvedValue(updated);
    const { wrapper, luna } = mountSettings(device(view));

    expect(wrapper.get(".keep-awake-status").text()).toContain("不支持");
    expect(
      wrapper.get('button[type="submit"]').attributes("disabled"),
    ).toBeUndefined();
    await save(wrapper, "重试应用");

    expect(updateLunaKeepAwake).toHaveBeenCalledWith(luna.id, "display");
    expect(wrapper.emitted("updated")).toEqual([[updated]]);
    await wrapper.setProps({ luna: { ...luna, keep_awake: updated } });
    expect(wrapper.get(".keep-awake-status").text()).toContain("已生效");
  });

  it.each([
    { label: "a previous revision", status: applied("system", 3).status },
    { label: "a different mode", status: applied("display", 4).status },
    { label: "no device acknowledgement", status: undefined },
  ])("keeps $label pending", async ({ status }) => {
    const { wrapper, refresh } = mountSettings(
      device({ ...pending("system", 4), status }),
    );
    expect(wrapper.get(".keep-awake-status").text()).toMatch(/等待|同步/);
    expect(wrapper.get(".keep-awake-status").text()).not.toContain("已生效");
    await vi.advanceTimersByTimeAsync(2000);
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  it.each(["system", "display"] as const)(
    "shows matching active %s acknowledgements as applied without polling",
    async (mode) => {
      const { wrapper, refresh } = mountSettings(device(applied(mode)));
      expect(wrapper.get(".keep-awake-status").text()).toContain("已生效");
      await vi.advanceTimersByTimeAsync(12000);
      expect(refresh).not.toHaveBeenCalled();
    },
  );

  it.each([true, false])(
    "confirms off without polling when device support is %s",
    async (supported) => {
      const view = applied();
      view.status!.supported = supported;
      const { wrapper, refresh } = mountSettings(device(view, { os: "linux" }));
      expect(wrapper.get(".keep-awake-status").text()).toContain("关闭");
      await vi.advanceTimersByTimeAsync(12000);
      expect(refresh).not.toHaveBeenCalled();
    },
  );

  it("polls pending settings every two seconds and stops when the device confirms", async () => {
    const { wrapper, refresh, luna } = mountSettings(device(pending()));
    await vi.advanceTimersByTimeAsync(1999);
    expect(refresh).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(refresh).toHaveBeenCalledTimes(1);
    await wrapper.setProps({
      luna: { ...luna, keep_awake: applied("system", 4) },
    });
    expect(wrapper.get(".keep-awake-status").text()).toContain("已生效");
    await vi.advanceTimersByTimeAsync(12000);
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  it("stops pending polling when the device goes offline", async () => {
    const { wrapper, refresh, luna } = mountSettings(device(pending()));
    await vi.advanceTimersByTimeAsync(2000);
    expect(refresh).toHaveBeenCalledTimes(1);
    await wrapper.setProps({ luna: { ...luna, online: false } });
    expect(wrapper.get(".keep-awake-status").text()).toContain("离线");
    await vi.advanceTimersByTimeAsync(12000);
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  it("limits automatic polling to five attempts and leaves a manual refresh available", async () => {
    const { wrapper, refresh, luna } = mountSettings(device(pending()));
    refresh.mockImplementation(async () => {
      await wrapper.setProps({
        luna: { ...luna, keep_awake: { ...luna.keep_awake! } },
      });
    });
    await vi.advanceTimersByTimeAsync(20000);
    expect(refresh).toHaveBeenCalledTimes(5);
    const button = wrapper
      .findAll("button")
      .find((element) => element.text() === "刷新状态");
    expect(button).toBeDefined();
    await button!.trigger("click");
    await flushPromises();
    expect(refresh).toHaveBeenCalledTimes(6);
  });

  it("preserves an unsaved selection while refreshed status arrives", async () => {
    const { wrapper, luna } = mountSettings(device(pending()));
    await wrapper.get('input[type="radio"][value="display"]').setValue();
    await wrapper.setProps({ refreshing: true });
    await wrapper.setProps({
      luna: { ...luna, keep_awake: applied("system", 4) },
      refreshing: false,
    });
    expect(
      wrapper.get<HTMLInputElement>('input[type="radio"][value="display"]')
        .element.checked,
    ).toBe(true);
    expect(wrapper.get(".keep-awake-status").text()).toContain("已生效");
    expect(updateLunaKeepAwake).not.toHaveBeenCalled();
  });

  it("discards the previous device's draft when the Luna ID changes", async () => {
    const { wrapper } = mountSettings();
    await wrapper.get('input[type="radio"][value="display"]').setValue();
    await wrapper.setProps({ luna: device(applied(), { id: "another-luna" }) });

    expect(
      wrapper.get<HTMLInputElement>('input[type="radio"][value="off"]').element
        .checked,
    ).toBe(true);
    expect(
      wrapper.get<HTMLInputElement>('input[type="radio"][value="display"]')
        .element.checked,
    ).toBe(false);
    expect(
      wrapper.get('button[type="submit"]').attributes("disabled"),
    ).toBeDefined();
    expect(updateLunaKeepAwake).not.toHaveBeenCalled();
  });

  it.each([
    { settlement: "resolve", returnToOriginal: false },
    { settlement: "reject", returnToOriginal: false },
    { settlement: "resolve", returnToOriginal: true },
    { settlement: "reject", returnToOriginal: true },
  ] as const)(
    "ignores an older save that will $settlement after device navigation (round trip: $returnToOriginal)",
    async ({ settlement, returnToOriginal }) => {
      const oldSave = deferred<KeepAwakeView>();
      const newSave = deferred<KeepAwakeView>();
      vi.mocked(updateLunaKeepAwake)
        .mockReturnValueOnce(oldSave.promise)
        .mockReturnValueOnce(newSave.promise);
      const { wrapper, refresh, luna } = mountSettings();
      await wrapper.get('input[type="radio"][value="system"]').setValue();
      await save(wrapper);
      await wrapper.setProps({
        luna: device(applied(), { id: "another-luna" }),
      });
      if (returnToOriginal) await wrapper.setProps({ luna });
      await wrapper.get('input[type="radio"][value="display"]').setValue();
      await save(wrapper);

      expect(updateLunaKeepAwake).toHaveBeenNthCalledWith(1, luna.id, "system");
      expect(updateLunaKeepAwake).toHaveBeenNthCalledWith(
        2,
        returnToOriginal ? luna.id : "another-luna",
        "display",
      );
      if (settlement === "resolve") oldSave.resolve(pending("system", 4));
      else oldSave.reject(new Error("Previous device save failed"));
      await flushPromises();

      expect(wrapper.get('button[type="submit"]').text()).toBe("保存中…");
      expect(wrapper.get("fieldset").attributes("disabled")).toBeDefined();
      expect(wrapper.find('[role="alert"]').exists()).toBe(false);
      expect(wrapper.emitted("updated")).toBeUndefined();
      expect(refresh).not.toHaveBeenCalled();

      const view = pending("display", 5);
      newSave.resolve(view);
      await flushPromises();
      expect(wrapper.emitted("updated")).toEqual([[view]]);
      expect(refresh).toHaveBeenCalledTimes(1);
      expect(wrapper.get('button[type="submit"]').text()).toBe("保存设置");
      expect(wrapper.find('[role="alert"]').exists()).toBe(false);
    },
  );

  it("keeps the draft and saved state when saving fails", async () => {
    vi.mocked(updateLunaKeepAwake).mockRejectedValue(
      new Error("无法保存设置，请重试。"),
    );
    const { wrapper } = mountSettings();
    const savedLabel = wrapper.get(".keep-awake-desired").text();
    await wrapper.get('input[type="radio"][value="system"]').setValue();
    await save(wrapper);

    expect(wrapper.get('[role="alert"]').text()).toContain("无法保存设置");
    expect(wrapper.get(".keep-awake-desired").text()).toBe(savedLabel);
    expect(
      wrapper.get<HTMLInputElement>('input[type="radio"][value="system"]')
        .element.checked,
    ).toBe(true);
    expect(wrapper.emitted("updated")).toBeUndefined();
  });

  it("disables editing and saving for a revoked device", async () => {
    const { wrapper, refresh } = mountSettings(
      device(pending(), { revoked: true }),
    );
    for (const radio of wrapper.findAll<HTMLInputElement>(
      'input[type="radio"]',
    )) {
      expect(radio.element.disabled || radio.element.matches(":disabled")).toBe(
        true,
      );
    }
    const button = wrapper
      .findAll<HTMLButtonElement>("button")
      .find((element) => element.text() === "保存设置");
    expect(button).toBeDefined();
    expect(button!.element.disabled).toBe(true);
    await button!.trigger("click");
    await vi.advanceTimersByTimeAsync(12000);
    expect(updateLunaKeepAwake).not.toHaveBeenCalled();
    expect(refresh).not.toHaveBeenCalled();
  });
});
