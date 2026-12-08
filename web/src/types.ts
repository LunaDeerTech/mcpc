export interface OAuthSettings {
  allowed_hosts: string[];
}

export interface Luna {
  id: string;
  name: string;
  version?: string;
  os?: string;
  arch?: string;
  revoked: boolean;
  online: boolean;
  last_seen?: string;
  update_command?: string;
  unix_update_command?: string;
  windows_update_command?: string;
  keep_awake?: KeepAwakeView;
}

export interface LunaUpdateView {
  state:
    | "unavailable"
    | "ready"
    | "current"
    | "updating"
    | "succeeded"
    | "failed"
    | "unconfirmed";
  current_version: string;
  target_version: string;
  can_update: boolean;
  message?: string;
}

export type KeepAwakeMode = "off" | "system" | "display";

export interface KeepAwakeStatus {
  mode: KeepAwakeMode;
  revision: number;
  active: boolean;
  supported: boolean;
  reason?: string;
}

export interface KeepAwakeView {
  mode: KeepAwakeMode;
  revision: number;
  capable: boolean;
  status?: KeepAwakeStatus;
}

export interface Project {
  id: string;
  name: string;
  created_at: string;
}

export interface ProjectSummary extends Project {
  mount_count: number;
  mcp_url: string;
}

export interface MCPTokenStatus {
  active: boolean;
  created_at?: string;
}

export interface MCPTokenResult {
  token: string;
  mcp_url: string;
  scope: string;
  created_at: string;
}

export interface Mount {
  id: string;
  project_id: string;
  luna_id: string;
  luna_name: string;
  alias: string;
  description: string;
  path: string;
  read: boolean;
  write: boolean;
  execute: boolean;
  http_fetch: boolean;
  tunnel: boolean;
  computer_use: boolean;
}

export interface Tunnel {
  tunnel_id: string;
  url: string;
  project_id: string;
  mount_id: string;
  luna_id: string;
  process_id: string;
  port: number;
  created_at: string;
  expires_at: string;
  closed_at?: string;
  last_accessed_at?: string;
  request_count: number;
  status: "active" | "offline" | "expired" | "closed";
}

export interface TunnelPage {
  items: Tunnel[];
  page: number;
  page_size: number;
  total: number;
  has_next: boolean;
}

export type AuditCategory =
  | "business"
  | "handshake"
  | "discovery"
  | "notification"
  | "protocol"
  | "oauth";

export interface AuditEvent {
  id: string;
  created_at: string;
  project_id: string;
  project_name: string;
  mount_id?: string;
  tool?: string;
  method: string;
  category: AuditCategory;
  outcome: "ok" | "error";
  code?: string;
  duration_ms: number;
  input_bytes: number;
  output_bytes: number;
  input_sha256?: string;
  output_sha256?: string;
  request_id?: string;
  endpoint?: string;
  grant_type?: string;
  client_id_hash?: string;
  http_status?: number;
  diagnostic_code?: string;
  audit_queue_delay_ms: number;
}

export interface AuditPage {
  items: AuditEvent[];
  page: number;
  page_size: number;
  total: number;
  has_next: boolean;
}

export interface DirectoryEntry {
  name: string;
  directory: boolean;
  size?: number;
}

export interface DirectoryResult {
  next_cursor?: string;
  path: string;
  canonical_mount_path?: string;
  entries: DirectoryEntry[];
}

export interface Overview {
  metrics: {
    luna_count: number;
    online_luna_count: number;
    project_count: number;
    mount_count: number;
  };
  recent_lunas: Luna[];
  recent_projects: ProjectSummary[];
}

export interface EnrollmentResult {
  luna: Luna;
  token: string;
  install_command: string;
  windows_install_command?: string;
}

export interface SessionResult {
  csrf_token: string;
}
