import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import SettingsPage from "../src/pages/SettingsPage.vue";
import { getOAuthSettings, updateOAuthSettings } from "../src/api";
import type { OAuthSettings } from "../src/types";

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return {
    ...actual,
    getOAuthSettings: vi.fn(),
    updateOAuthSettings: vi.fn(),
  };
});

const persisted = (): OAuthSettings => ({
  allowed_hosts: ["localhost", "client.example.com", "*.client.example.com"],
});
const wrappers: VueWrapper[] = [];

function renderPage() {
  const wrapper = mount(SettingsPage, {
    global: { stubs: { RouterLink: true } },
  });
  wrappers.push(wrapper);
  return wrapper;
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function field(wrapper: VueWrapper) {
  return wrapper.get<HTMLTextAreaElement>("#oauth-allowed-hosts");
}

describe("OAuth settings", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(getOAuthSettings).mockResolvedValue(persisted());
  });

  afterEach(() => {
    wrappers.splice(0).forEach((wrapper) => wrapper.unmount());
  });

  it("loads the stored shared allowlist without substituting hardcoded defaults", async () => {
    const pending = deferred<OAuthSettings>();
    vi.mocked(getOAuthSettings).mockReturnValue(pending.promise);
    const wrapper = renderPage();
    await flushPromises();
    expect(wrapper.find("form").exists()).toBe(false);
    expect(wrapper.get('[role="status"]').attributes("aria-label")).toBe(
      "正在加载",
    );

    pending.resolve(persisted());
    await flushPromises();
    expect(getOAuthSettings).toHaveBeenCalledOnce();
    expect(wrapper.findAll("textarea")).toHaveLength(1);
    expect(field(wrapper).element.value).toBe(
      "localhost\nclient.example.com\n*.client.example.com",
    );
    expect(
      wrapper.get('button[type="submit"]').attributes("disabled"),
    ).toBeDefined();
    expect(wrapper.text()).toContain(
      "同一份白名单用于 OAuth 回调和浏览器跨域访问",
    );
  });

  it("submits one shared list and displays the normalized saved values", async () => {
    vi.mocked(updateOAuthSettings).mockResolvedValue({
      allowed_hosts: ["example.com", "*.example.com"],
    });
    const wrapper = renderPage();
    await flushPromises();
    await field(wrapper).setValue("  EXAMPLE.COM \n\n *.example.com  \n");
    await wrapper.get("form").trigger("submit");
    await flushPromises();

    expect(updateOAuthSettings).toHaveBeenCalledWith({
      allowed_hosts: ["EXAMPLE.COM", "*.example.com"],
    });
    expect(field(wrapper).element.value).toBe("example.com\n*.example.com");
    expect(wrapper.get('[role="status"]').text()).toBe("配置已保存并生效。");
    expect(
      wrapper.get('button[type="submit"]').attributes("disabled"),
    ).toBeDefined();
  });

  it("keeps edits after a rejected save and lets the user retry", async () => {
    vi.mocked(updateOAuthSettings).mockRejectedValueOnce(
      new Error("白名单域名格式无效"),
    );
    const wrapper = renderPage();
    await flushPromises();
    await field(wrapper).setValue("https://example.com/callback");
    await wrapper.get("form").trigger("submit");
    await flushPromises();

    expect(wrapper.get('[role="alert"]').text()).toBe("白名单域名格式无效");
    expect(field(wrapper).element.value).toBe("https://example.com/callback");
    expect(
      wrapper.get('button[type="submit"]').attributes("disabled"),
    ).toBeUndefined();

    vi.mocked(updateOAuthSettings).mockResolvedValue({
      allowed_hosts: ["example.com"],
    });
    await field(wrapper).setValue("example.com");
    await wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(wrapper.find('[role="alert"]').exists()).toBe(false);
    expect(wrapper.get('[role="status"]').text()).toBe("配置已保存并生效。");
  });

  it("saves and reloads an empty allowlist without restoring defaults", async () => {
    vi.mocked(updateOAuthSettings).mockResolvedValue({ allowed_hosts: [] });
    const wrapper = renderPage();
    await flushPromises();
    await field(wrapper).setValue(" \n\n ");
    await wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(updateOAuthSettings).toHaveBeenCalledWith({ allowed_hosts: [] });
    expect(field(wrapper).element.value).toBe("");
    expect(wrapper.text()).toContain("已发放的令牌仍然有效");

    vi.mocked(getOAuthSettings).mockResolvedValue({ allowed_hosts: [] });
    const reloaded = renderPage();
    await flushPromises();
    expect(field(reloaded).element.value).toBe("");
    expect(
      reloaded.get('button[type="submit"]').attributes("disabled"),
    ).toBeDefined();
  });

  it("discards only unsaved edits and prevents duplicate saves while busy", async () => {
    const pending = deferred<OAuthSettings>();
    vi.mocked(updateOAuthSettings).mockReturnValue(pending.promise);
    const wrapper = renderPage();
    await flushPromises();
    await field(wrapper).setValue("example.com");
    await wrapper.get('button[type="button"]').trigger("click");
    expect(field(wrapper).element.value).toBe(
      persisted().allowed_hosts.join("\n"),
    );
    expect(updateOAuthSettings).not.toHaveBeenCalled();

    await field(wrapper).setValue("example.com");
    await wrapper.get("form").trigger("submit");
    expect(field(wrapper).attributes("disabled")).toBeDefined();
    expect(
      wrapper.get('button[type="button"]').attributes("disabled"),
    ).toBeDefined();
    expect(wrapper.get('button[type="submit"]').text()).toBe("保存中…");
    await wrapper.get("form").trigger("submit");
    expect(updateOAuthSettings).toHaveBeenCalledOnce();

    pending.resolve({ allowed_hosts: ["example.com"] });
    await flushPromises();
    expect(field(wrapper).attributes("disabled")).toBeUndefined();
    expect(wrapper.get('[role="status"]').text()).toBe("配置已保存并生效。");
  });

  it("allows retry after the initial configuration fails to load", async () => {
    vi.mocked(getOAuthSettings).mockRejectedValueOnce(new Error("offline"));
    const wrapper = renderPage();
    await flushPromises();
    expect(wrapper.find("form").exists()).toBe(false);
    expect(wrapper.get('[role="alert"]').text()).toContain("数据加载失败");
    await wrapper.get("button").trigger("click");
    await flushPromises();
    expect(getOAuthSettings).toHaveBeenCalledTimes(2);
    expect(wrapper.find('[role="alert"]').exists()).toBe(false);
    expect(field(wrapper).element.value).toBe(
      persisted().allowed_hosts.join("\n"),
    );
  });
});
