import { afterEach, describe, expect, it, vi } from "vitest";
import { listAuditEvents } from "../src/api";

describe("audit API query construction", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("sends project, category and server pagination filters", async () => {
    const fetchMock = vi.fn().mockResolvedValue({
      status: 200,
      ok: true,
      json: async () => ({
        items: [],
        total: 0,
        page: 2,
        page_size: 25,
        has_next: false,
      }),
    });
    vi.stubGlobal("fetch", fetchMock);

    await listAuditEvents({
      projectId: "project one",
      category: "business",
      page: 2,
      pageSize: 25,
    });

    expect(fetchMock).toHaveBeenCalledOnce();
    expect(fetchMock.mock.calls[0][0]).toBe(
      "/api/v1/audit?project_id=project+one&category=business&page=2&page_size=25",
    );
  });

  it("keeps the default request compact", async () => {
    const fetchMock = vi.fn().mockResolvedValue({
      status: 200,
      ok: true,
      json: async () => ({
        items: [],
        total: 0,
        page: 1,
        page_size: 50,
        has_next: false,
      }),
    });
    vi.stubGlobal("fetch", fetchMock);

    await listAuditEvents();

    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/audit");
  });
});
