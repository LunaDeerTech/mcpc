import type { Luna } from "./types";
export function timestamp(value?: string): number {
  if (!value || value.startsWith("0001-")) return 0;
  const n = Date.parse(value);
  return Number.isFinite(n) ? n : 0;
}
export function dateTime(value?: string): string {
  return timestamp(value)
    ? new Intl.DateTimeFormat("zh-CN", {
        dateStyle: "medium",
        timeStyle: "short",
      }).format(new Date(value!))
    : "尚未连接";
}
export function dateOnly(value?: string): string {
  return timestamp(value)
    ? new Intl.DateTimeFormat("zh-CN", { dateStyle: "medium" }).format(
        new Date(value!),
      )
    : "—";
}
export function platform(luna: Pick<Luna, "os" | "arch">): string {
  const os =
    (
      { darwin: "macOS", linux: "Linux", windows: "Windows" } as Record<
        string,
        string
      >
    )[luna.os || ""] ||
    luna.os ||
    "平台未上报";
  const arch =
    luna.arch === "arm64" && luna.os === "darwin"
      ? "Apple Silicon"
      : luna.arch === "amd64"
        ? "x64"
        : luna.arch;
  return [os, arch].filter(Boolean).join(" · ");
}
export function lunaStatus(luna: Luna): {
  label: string;
  tone: "success" | "danger" | "neutral";
} {
  return luna.revoked
    ? { label: "已注销", tone: "danger" }
    : luna.online
      ? { label: "在线", tone: "success" }
      : {
          label: timestamp(luna.last_seen) ? "离线" : "待连接",
          tone: "neutral",
        };
}
export function fileSize(value?: number): string {
  if (value === undefined) return "—";
  if (value < 1024) return `${value} B`;
  if (value < 1048576) return `${(value / 1024).toFixed(1)} KB`;
  return `${(value / 1048576).toFixed(1)} MB`;
}

export function duration(value?: number): string {
  if (value === undefined) return "—";
  if (value < 1000) return `${value} ms`;
  return `${(value / 1000).toFixed(value >= 10000 ? 1 : 2)} s`;
}

export function auditCategory(value: string): string {
  return (
    (
      {
        business: "业务调用",
        handshake: "握手",
        discovery: "能力发现",
        notification: "通知",
        protocol: "其他协议",
        oauth: "OAuth",
      } as Record<string, string>
    )[value] || "其他协议"
  );
}

export function auditOutcome(value: string): {
  label: string;
  tone: "success" | "danger" | "neutral";
} {
  return value === "ok"
    ? { label: "成功", tone: "success" }
    : { label: "失败", tone: "danger" };
}

export function initialPermissions() {
  return {
    read: true,
    write: false,
    execute: false,
    http_fetch: false,
    tunnel: false,
    computer_use: false,
  };
}
export function hasPermission(value: {
  read: boolean;
  write: boolean;
  execute: boolean;
  http_fetch: boolean;
  tunnel: boolean;
  computer_use: boolean;
}) {
  return (
    value.read ||
    value.write ||
    value.execute ||
    value.http_fetch ||
    value.tunnel ||
    value.computer_use
  );
}
export function absolutePath(value: string, os?: string) {
  return os === "windows"
    ? /^(?:[a-z]:[\\/]|\\\\)/i.test(value.trim())
    : value.trim().startsWith("/");
}
export function mountAliasFromPath(value: string): string {
  const normalized = value.trim().replace(/[\\/]+$/, "");
  if (!normalized) return value.trim() ? "root" : "";
  const segments = normalized.split(/[\\/]/).filter(Boolean);
  return segments[segments.length - 1] || "root";
}
