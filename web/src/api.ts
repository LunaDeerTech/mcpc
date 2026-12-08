import { ref } from "vue";
export const connection = ref<"online" | "offline" | "checking">("checking");
import type {
  DirectoryResult,
  AuditCategory,
  AuditPage,
  EnrollmentResult,
  KeepAwakeMode,
  KeepAwakeView,
  Luna,
  LunaUpdateView,
  Mount,
  MCPTokenResult,
  MCPTokenStatus,
  Overview,
  OAuthSettings,
  Project,
  SessionResult,
  TunnelPage,
} from "./types";

export class APIError extends Error {
  code: string;
  status: number;

  constructor(message: string, code = "UNKNOWN", status = 0) {
    super(message);
    this.name = "APIError";
    this.code = code;
    this.status = status;
  }
}

let csrfToken = "";

export function setCSRFToken(value: string) {
  csrfToken = value;
}

export function getCSRFToken() {
  return csrfToken;
}

function errorMessage(data: unknown) {
  if (typeof data === "object" && data !== null) {
    const value = data as { error?: unknown; message?: unknown };
    if (typeof value.error === "object" && value.error !== null) {
      const nested = value.error as { message?: unknown; code?: unknown };
      return {
        message:
          typeof nested.message === "string" ? nested.message : "请求失败",
        code: typeof nested.code === "string" ? nested.code : "UNKNOWN",
      };
    }
    if (typeof value.error === "string")
      return { message: value.error, code: value.error };
    if (typeof value.message === "string")
      return { message: value.message, code: "UNKNOWN" };
  }
  return { message: "请求失败", code: "UNKNOWN" };
}

export async function api<T = unknown>(
  path: string,
  options: RequestInit = {},
): Promise<T> {
  const headers = new Headers(options.headers);
  const method = (options.method || "GET").toUpperCase();
  if (
    options.body &&
    !(options.body instanceof FormData) &&
    !headers.has("Content-Type")
  ) {
    headers.set("Content-Type", "application/json");
  }
  if (
    csrfToken &&
    method !== "GET" &&
    method !== "HEAD" &&
    method !== "OPTIONS"
  ) {
    headers.set("X-CSRF-Token", csrfToken);
  }
  let response: Response;
  try {
    response = await fetch(path, {
      ...options,
      method,
      headers,
      credentials: "same-origin",
    });
  } catch (cause) {
    if (options.signal?.aborted) throw cause;
    connection.value = "offline";
    throw new APIError("无法连接 Terra，请检查网络后重试。");
  }
  connection.value = response.status >= 500 ? "offline" : "online";
  if (response.status === 401 && path !== "/api/v1/session")
    window.dispatchEvent(new Event("mcpc-session-expired"));
  if (response.status === 204) return undefined as T;
  const data = await response.json().catch(() => undefined);
  if (!response.ok) {
    const parsed = errorMessage(data);
    throw new APIError(parsed.message, parsed.code, response.status);
  }
  return data as T;
}

export async function restoreSession() {
  const result = await api<SessionResult>("/api/v1/session");
  setCSRFToken(result.csrf_token);
  return result;
}

export async function login(password: string) {
  const result = await api<SessionResult>("/api/v1/session", {
    method: "POST",
    body: JSON.stringify({ password }),
  });
  setCSRFToken(result.csrf_token);
  return result;
}

export async function logout() {
  await api<void>("/api/v1/session", { method: "DELETE" });
  setCSRFToken("");
}

export const getOAuthSettings = () =>
  api<OAuthSettings>("/api/v1/settings/oauth");
export const updateOAuthSettings = (settings: OAuthSettings) =>
  api<OAuthSettings>("/api/v1/settings/oauth", {
    method: "PUT",
    body: JSON.stringify(settings),
  });

export const listLunas = () => api<Luna[]>("/api/v1/lunas");
export const getLunaUpdate = (id: string, signal?: AbortSignal) =>
  api<LunaUpdateView>(`/api/v1/lunas/${id}/update`, { signal });
export const startLunaUpdate = (id: string) =>
  api<LunaUpdateView>(`/api/v1/lunas/${id}/update`, { method: "POST" });
export const createLuna = (name: string) =>
  api<EnrollmentResult>("/api/v1/lunas", {
    method: "POST",
    body: JSON.stringify({ name }),
  });
export const renameLuna = (id: string, name: string) =>
  api<{ updated: boolean }>(`/api/v1/lunas/${id}`, {
    method: "PATCH",
    body: JSON.stringify({ name }),
  });
export const deleteLuna = (id: string) =>
  api<{ deleted: boolean }>(`/api/v1/lunas/${id}`, { method: "DELETE" });
export const rotateLunaToken = (id: string) =>
  api<{
    token: string;
    install_command: string;
    windows_install_command?: string;
  }>(`/api/v1/lunas/${id}/rotate-token`, { method: "POST" });
export const revokeLuna = (id: string) =>
  api<{ revoked: boolean }>(`/api/v1/lunas/${id}/revoke`, { method: "POST" });
export const updateLunaKeepAwake = (id: string, mode: KeepAwakeMode) =>
  api<KeepAwakeView>(`/api/v1/lunas/${id}/keep-awake`, {
    method: "PATCH",
    body: JSON.stringify({ mode }),
  });
export const browseLuna = (id: string, absolutePath: string, cursor?: string) =>
  api<DirectoryResult>(
    `/api/v1/lunas/${id}/browse?path=${encodeURIComponent(absolutePath)}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`,
  );

export const listProjects = () =>
  api<import("./types").ProjectSummary[]>("/api/v1/projects");
export const createProject = (name: string) =>
  api<Project>("/api/v1/projects", {
    method: "POST",
    body: JSON.stringify({ name }),
  });
export const renameProject = (id: string, name: string) =>
  api<{ updated: boolean }>(`/api/v1/projects/${id}`, {
    method: "PATCH",
    body: JSON.stringify({ name }),
  });
export const deleteProject = (id: string) =>
  api<{ deleted: boolean }>(`/api/v1/projects/${id}`, { method: "DELETE" });
export const getMCPToken = (id: string) =>
  api<MCPTokenStatus>(`/api/v1/projects/${id}/mcp-token`);
export const issueMCPToken = (id: string) =>
  api<MCPTokenResult>(`/api/v1/projects/${id}/mcp-token`, { method: "POST" });
export const revokeMCPToken = (id: string) =>
  api<{ revoked: boolean }>(`/api/v1/projects/${id}/mcp-token`, {
    method: "DELETE",
  });
export const listMounts = (id: string) =>
  api<Mount[]>(`/api/v1/projects/${id}/mounts`);
export const addMount = (projectId: string, payload: Record<string, unknown>) =>
  api<Mount>(`/api/v1/projects/${projectId}/mounts`, {
    method: "POST",
    body: JSON.stringify(payload),
  });
export const updateMount = (
  projectId: string,
  mountId: string,
  payload: Record<string, unknown>,
) =>
  api<{ updated: boolean }>(`/api/v1/projects/${projectId}/mounts/${mountId}`, {
    method: "PATCH",
    body: JSON.stringify(payload),
  });
export const deleteMount = (projectId: string, mountId: string) =>
  api<{ deleted: boolean }>(`/api/v1/projects/${projectId}/mounts/${mountId}`, {
    method: "DELETE",
  });
export const listTunnels = (projectId: string, page = 1) =>
  api<TunnelPage>(
    `/api/v1/projects/${projectId}/tunnels?page=${encodeURIComponent(page)}`,
  );
export const closeTunnel = (projectId: string, tunnelId: string) =>
  api<{ closed: boolean }>(
    `/api/v1/projects/${projectId}/tunnels/${tunnelId}`,
    {
      method: "DELETE",
    },
  );
export const deleteTunnel = (projectId: string, tunnelId: string) =>
  api<{ deleted: boolean }>(
    `/api/v1/projects/${projectId}/tunnels/${tunnelId}/delete`,
    { method: "DELETE" },
  );

export function listAuditEvents(
  filters: {
    projectId?: string;
    category?: AuditCategory;
    page?: number;
    pageSize?: number;
  } = {},
) {
  const params = new URLSearchParams();
  if (filters.projectId) params.set("project_id", filters.projectId);
  if (filters.category) params.set("category", filters.category);
  if (filters.page && filters.page > 1)
    params.set("page", String(filters.page));
  if (filters.pageSize && filters.pageSize !== 50)
    params.set("page_size", String(filters.pageSize));
  const query = params.toString();
  return api<AuditPage>(`/api/v1/audit${query ? `?${query}` : ""}`);
}

export const loadOverview = () => api<Overview>("/api/v1/overview");
