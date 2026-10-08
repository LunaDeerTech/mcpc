import { describe, expect, it } from "vitest";
import { browserCommandPlatform } from "../src/commandPlatform";

describe("browser command platform detection", () => {
  it("prefers modern browser client hints over legacy platform and user agent", () => {
    expect(
      browserCommandPlatform({
        userAgentData: { platform: "Windows" },
        platform: "Linux x86_64",
        userAgent: "Linux",
      }),
    ).toBe("windows");
    expect(
      browserCommandPlatform({
        userAgentData: { platform: "macOS" },
        platform: "Win32",
        userAgent: "Windows NT 10.0",
      }),
    ).toBe("unix");
  });

  it("falls back to the user agent when platform information is absent", () => {
    expect(
      browserCommandPlatform({
        platform: "",
        userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64)",
      }),
    ).toBe("windows");
    expect(
      browserCommandPlatform({
        platform: "",
        userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)",
      }),
    ).toBe("unix");
  });

  it("uses the Unix default for unknown clients and does not confuse Darwin with Windows", () => {
    expect(browserCommandPlatform({ platform: "", userAgent: "" })).toBe(
      "unix",
    );
    expect(browserCommandPlatform({ platform: "Darwin", userAgent: "" })).toBe(
      "unix",
    );
  });
});
