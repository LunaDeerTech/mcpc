# Keeping a Luna device awake

Configure each device in **Terra → Luna → device details → 保持唤醒**.
The setting belongs to the device and applies across its projects.

| Setting | Automatic system sleep | Automatic display sleep |
| --- | --- | --- |
| 保持系统和屏幕唤醒 (`display`, default) | Prevented | Prevented |
| 仅保持系统唤醒 (`system`) | Prevented | Allowed |
| 关闭 (`off`) | System settings apply | System settings apply |

Select a mode and save. An online Luna applies the change immediately without
restarting. An offline device receives the latest saved setting when it next
connects. Terra persists the preference, including through device credential
rotation and server restart. New devices and existing devices default to
`display`.

The detail page distinguishes the saved preference from the device's reported
state. It shows pending synchronization, confirmed active/disabled state,
unsupported platforms, and native power API errors. A saved setting is not
reported as applied until Luna acknowledges that policy. Upgrade older Luna
clients that do not advertise keep-awake support. Both Terra and Luna need the
new feature for remote configuration.

## Runtime behavior

Windows and macOS use temporary operating-system power assertions for Luna's
lifetime. They work with foreground `run`, managed-background `start`, and the
macOS LaunchAgent. Stopping Luna releases its assertions. Windows releases them
when the process exits; macOS's built-in `caffeinate` helper watches Luna's PID
and exits if Luna is killed or crashes. No power-plan or `pmset` preferences
are permanently changed.

Luna keeps the last received policy while Terra is unreachable and caches it
for an offline restart. When the connection returns, Terra's current saved
policy is authoritative. These cached values are internal state, not a separate
client configuration interface. There is no need to edit a client file or run
a configuration command on the device.

An acquisition failure leaves Luna running and able to reconnect or handle
other tasks; its status reports the failure instead of claiming the assertion
is active. The client also reports unexpected macOS helper termination. Saving
the setting again retries the request. Local `mcpc-luna status --json` includes
`keep_awake` diagnostics for troubleshooting, without device credentials.

## Limits

This implementation supports Windows and macOS. Linux reports keep-awake as
unsupported and continues running normally; Linux desktop environments require
different sleep/display inhibition interfaces. Luna does not modify global X11
DPMS or screen-saver settings as a fallback.

Power assertions do not disable lock screens or screen savers, unlock a device,
override manual sleep, or guarantee operation with a laptop lid closed. Low
battery, shutdown, and system or administrator power policies may take
precedence. Computer use still requires the interactive desktop and permissions
described in [computer-use.md](computer-use.md).
