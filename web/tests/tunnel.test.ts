import { afterEach, describe, expect, it, vi } from "vitest";
import { deleteTunnel, listTunnels } from "../src/api";

describe("tunnel API", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("requests a server-side tunnel page", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          items: [],
          page: 2,
          page_size: 5,
          total: 6,
          has_next: false,
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    vi.stubGlobal("fetch", fetchMock);

    await listTunnels("project-id", 2);

    expect(fetchMock).toHaveBeenCalledWith(
      "/api/v1/projects/project-id/tunnels?page=2",
      expect.objectContaining({ method: "GET" }),
    );
  });

  it("uses the explicit delete endpoint", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(JSON.stringify({ deleted: true }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    await deleteTunnel("project-id", "tunnel-id");

    expect(fetchMock).toHaveBeenCalledWith(
      "/api/v1/projects/project-id/tunnels/tunnel-id/delete",
      expect.objectContaining({ method: "DELETE" }),
    );
  });
});
