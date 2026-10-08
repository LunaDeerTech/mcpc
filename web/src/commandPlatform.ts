export type CommandPlatform = "unix" | "windows";

type ClientNavigator = Pick<Navigator, "platform" | "userAgent"> & {
  userAgentData?: { platform?: string };
};

export function browserCommandPlatform(
  client: ClientNavigator | undefined = typeof navigator === "undefined"
    ? undefined
    : navigator,
): CommandPlatform {
  // Prefer browser client hints, then the legacy platform field. Only use the
  // user agent when neither platform field is available.
  const platform = client?.userAgentData?.platform || client?.platform;
  const windows = platform
    ? /^win/i.test(platform)
    : /\bWindows\b/i.test(client?.userAgent || "");
  return windows ? "windows" : "unix";
}

export function enrollmentCommandPlatform(targetOs?: string): CommandPlatform {
  if (targetOs === "windows") return "windows";
  if (targetOs === "darwin" || targetOs === "linux") return "unix";
  return browserCommandPlatform();
}
