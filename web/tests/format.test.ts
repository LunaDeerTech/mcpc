import { describe, expect, it } from "vitest";
import {
  timestamp,
  dateTime,
  platform,
  initialPermissions,
  hasPermission,
  absolutePath,
  auditCategory,
  auditOutcome,
  duration,
  fileSize,
  mountAliasFromPath,
} from "../src/format";

describe("display contracts", () => {
  it("never displays missing, invalid or Go zero dates as a historical connection", () => {
    for (const value of [undefined, "", "invalid", "0001-01-01T00:00:00Z"]) {
      expect(timestamp(value)).toBe(0);
      expect(dateTime(value)).toBe("尚未连接");
    }
    expect(timestamp("2026-09-09T00:00:00Z")).toBeGreaterThan(0);
  });

  it("joins only available platform details", () => {
    expect(platform({ os: "darwin", arch: "arm64" })).toBe(
      "macOS · Apple Silicon",
    );
    expect(platform({ os: "linux" })).toBe("Linux");
  });

  it("starts each new permission form independently with read only", () => {
    const previous = initialPermissions();
    previous.execute = true;
    previous.read = false;
    expect(initialPermissions()).toEqual({
      read: true,
      write: false,
      execute: false,
      http_fetch: false,
      tunnel: false,
      computer_use: false,
    });
    expect(
      hasPermission({
        read: false,
        write: false,
        execute: false,
        http_fetch: false,
        tunnel: false,
        computer_use: false,
      }),
    ).toBe(false);
  });

  it("recognizes desktop-only permission and keeps it disabled by default", () => {
    expect(initialPermissions().computer_use).toBe(false);
    expect(
      hasPermission({
        ...initialPermissions(),
        read: false,
        computer_use: true,
      }),
    ).toBe(true);
  });

  it("validates absolute paths for the selected device", () => {
    expect(absolutePath("/workspace", "linux")).toBe(true);
    expect(absolutePath("workspace", "linux")).toBe(false);
    expect(absolutePath("C:\\workspace", "windows")).toBe(true);
  });

  it("derives mount aliases from path endings", () => {
    expect(mountAliasFromPath("/data/runtime")).toBe("runtime");
    expect(mountAliasFromPath("/data/proj-src/")).toBe("proj-src");
    expect(mountAliasFromPath("/")).toBe("root");
    expect(mountAliasFromPath("")).toBe("");
  });

  it("formats audit summaries without exposing payloads", () => {
    expect(fileSize(1536)).toBe("1.5 KB");
    expect(duration(1250)).toBe("1.25 s");
    expect(auditCategory("discovery")).toBe("能力发现");
    expect(auditCategory("oauth")).toBe("OAuth");
    expect(auditOutcome("error")).toEqual({ label: "失败", tone: "danger" });
  });
});
