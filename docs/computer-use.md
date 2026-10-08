# Computer use through Luna

Computer use reuses the existing project MCP endpoint and Luna's outbound
WebSocket. Terra routes authorized calls to Luna; screen capture and input run
on the Luna device. No additional inbound port or Python installation is needed.

## Enable a device

1. Upgrade and restart both Terra and Luna.
2. In the project page, enable **桌面操作** on a mount belonging to the target
   Luna. The mount selects and authorizes that device's desktop; its directory
   is **not** a boundary for desktop input or screen capture. Multiple mounts
   on one device share its desktop.
3. Reauthorize the MCP client with OAuth scope `computer.use`, or generate/rotate
   the project's Bearer token and update the client's credential. Existing
   tokens retain their stored scopes, even after refreshing. A new project
   Bearer token includes the new scope but still requires the mount permission.
4. Call `list_computers`, choose the returned `mount_id`, and call
   `computer_status`. Resolve any desktop/session/OS-permission diagnostic.

New and migrated mounts default to `computer_use: false`. Both Terra and Luna
check the permission. Calls with another project's mount, a revoked Luna, or
a missing OAuth scope are rejected. Disabling the permission rejects subsequent
calls; it does not undo already injected input or revoke another mount's grant
to the same desktop. `list_computers` needs only `computer.use`, not file access.

The existing administrator mount create/update APIs accept `computer_use` as a
boolean. Omitting it when updating preserves its value for older clients. The
scope is advertised in the normal OAuth discovery endpoints.

## Platform setup

| Platform | Desktop requirements |
| --- | --- |
| macOS 12.3+ | Signed-in, unlocked console session; Screen Recording for capture and Accessibility for input. |
| Windows 10 1607+ / Server 2016+ | Signed-in, unlocked interactive user session. Services in session 0 and secure desktops are unavailable. |
| Linux X11 | An accessible `DISPLAY`, the user's Xauthority credentials, TrueColor display, and XTEST extension for input. |

Only the primary display is supported. Wayland sessions are rejected explicitly,
including sessions where an XWayland display is available. Select an X11 session
at login to use the Linux backend. Linux's X11 API does not provide a portable
lock-screen detector; use Luna in an unlocked desktop session.

On Windows and macOS, Luna keeps the system and display awake while running by
default. This prevents idle sleep during remote work; it does not unlock a
device or override manual sleep or lid closure. See
[keep-awake modes and diagnostics](keep-awake.md) to change this preference.

On macOS, the native helper is embedded in Luna and extracted to a private,
content-addressed path beneath `~/Library/Caches/mcpc/computer/`. The status
diagnostic includes the exact helper path when permissions are missing. Grant
Screen Recording and Accessibility in **System Settings → Privacy & Security**
to the responsible Luna process/helper, then restart Luna. Status checks never
open a permission prompt. A helper change on upgrade can require granting its
permissions again. These permissions are separate from the Terra project grant.

On Windows, run the installed Luna using your normal desktop account. Input
cannot target applications with higher elevation than Luna, and does not
dismiss UAC or control the login screen. Disconnected desktop sessions are
reported as unavailable. Unicode typing uses native Unicode input events.

For a Linux systemd user installation, import the graphical session environment
from a terminal **inside the X11 desktop**, then restart the service if it did
not inherit that environment at login:

```sh
systemctl --user import-environment DISPLAY XAUTHORITY XDG_SESSION_TYPE
systemctl --user restart mcpc-luna.service
```

Use the normal user's X11 authorization; do not disable X server access control.
For a managed-background installation, stop and start Luna from that user's
desktop terminal. X11 Unicode typing temporarily borrows unused keycodes and
restores their mappings on completion or cancellation; it does not use the
clipboard. If no unused keycode exists, the tool reports that limitation.

## MCP tools and examples

| Tool | Input | Result |
| --- | --- | --- |
| `list_computers` | `{}` | Authorized mount/device identities, online state and protocol support. |
| `computer_status` | `mount_id` | Platform/backend, `capture_available`, `input_available`, primary pixel dimensions and optional `reason`. |
| `computer_screenshot` | `mount_id` | MCP image content plus width, height, MIME type and coordinate space. |
| `computer_action` | `mount_id`, `action`, action-specific fields | Action name and `completed: true` after successful input injection. |

`supported` in discovery means Luna understands the computer protocol; call
`computer_status` to find out whether its current desktop and permissions are
ready. Older Luna versions report `COMPUTER_UNSUPPORTED` and must be upgraded.

The following are the `arguments` objects for successive MCP tool calls:

```json
{"mount_id":"<from list_computers>"}
```

Use this for `computer_status`, then `computer_screenshot`. Inspect the returned
image before sending input. Screenshot pixels map directly to action coordinates
with the primary display's top-left corner at `(0, 0)`; screenshots are never
resized. Platform backends handle Retina and Windows DPI conversion.

```json
{"mount_id":"<id>","action":"click","x":420,"y":280}
```

```json
{"mount_id":"<id>","action":"type","text":"你好，Luna 🙂"}
```

```json
{"mount_id":"<id>","action":"key","keys":["ctrl","a"]}
```

On macOS use `meta` for Command shortcuts. Other named keys are `alt`, `shift`,
`enter`, `tab`, `escape`, `backspace`, `delete`, `space`, `left`, `right`, `up`,
`down`, `home`, `end`, `pageup`, `pagedown`, and `f1`–`f12`. ASCII letters and
digits are accepted; use `type` for text and other characters. Chords contain
1–8 distinct keys, and modifier keys are pressed first and released last.

```json
{"mount_id":"<id>","action":"drag","x":100,"y":100,"to_x":500,"to_y":350,"button":"left"}
```

```json
{"mount_id":"<id>","action":"scroll","x":600,"y":400,"delta_y":3}
```

Mouse actions (`move`, `click`, `double_click`, `drag`, `scroll`) require `x`
and `y`. Click/drag buttons are `left` (default), `middle`, or `right`. Scroll
deltas are wheel ticks, with positive values scrolling down/right, and a maximum
absolute value of 100 on either axis. `type` accepts 1–16,384 UTF-8 bytes without
NUL. Unknown actions, inappropriate fields, and out-of-bounds coordinates fail
before input injection.

Capture another screenshot after an action to verify what the application did.
`completed` confirms input injection, not the application's interpretation of it.
Do not automatically retry an input action after a timeout or disconnected
channel: some input may already have been applied. Capture a fresh screenshot
after resolution/display changes or reconnects before continuing.

## Limits and execution behavior

- Desktop operations, including captures, are serialized within each Luna
  process. This prevents simultaneous calls from interleaving a chord or drag;
  separate requests do not reserve the desktop for one client.
- Calls have a 30-second deadline. Cancellation while waiting does not inject
  input. Backends release owned keys/buttons and restore temporary keyboard
  mappings when requests stop; input already delivered cannot be rolled back.
- Captures allow up to 64 megapixels and dimensions no larger than 16,384 pixels.
  PNG is preferred; larger encoded images fall back to JPEG without resizing.
  Encoded images are limited to 4 MiB, fitting the 8 MiB control-channel limit
  after base64 encoding. An image that still exceeds the cap returns an error.
- Screenshots are returned as MCP `image` content, not a base64 JSON text blob.
  The MCP client needs to expose image tool results to its model. Structured
  metadata contains no duplicate image data.
- MCPC does not save screenshots or typed text to disk. Its existing audit log
  records request/result byte counts and hashes, tool identity and outcome.

## Building and testing

Linux and Windows backends compile as pure Go with `CGO_ENABLED=0`. macOS embeds
a small native helper, compiled using Xcode Command Line Tools and ad-hoc signed
on macOS. The final downloadable Luna remains one binary per architecture.

On macOS, `make build` builds the local helper automatically; `make build-luna`
and `scripts/build-release.sh` build any missing helpers for release targets.
To build both helpers explicitly:

```sh
sh scripts/build-computer-helper.sh
```

For all-platform release or Docker builds on Linux/Windows, first copy these
two files from a macOS build of **the same source revision**:

```text
internal/computer/native/bin/helper-darwin-amd64
internal/computer/native/bin/helper-darwin-arm64
```

The publish workflow builds them on a macOS runner and downloads them into the
Docker build context before building all six Luna binaries. Release builds fail
explicitly when required helpers are missing. A plain `go build ./cmd/mcpc-luna`
on macOS is a development build without computer support; use `make build` or
`go build -tags computer_helper` after compiling the helper. Without that tag,
other Luna features remain available and `computer_status` explains what is
missing. Local Linux/Windows development with `make build` needs no macOS assets.

To build only Linux and Windows release targets, without macOS assets:

```sh
MCPC_LUNA_TARGETS="linux-amd64 linux-arm64 windows-amd64 windows-arm64" make build-luna
```

Run the normal checks:

```sh
make web
go test ./...
go vet ./...
cd web && npm test && npm run typecheck
```

`make web` generates Terra's embedded console before Go scans all packages;
these generated files are not tracked in Git. `make test vet` prepares the
console automatically.

Install Xvfb on Linux to run the isolated native desktop integration test (it
starts its own display, never the user's desktop):

```sh
go test ./internal/computer -run TestX11DesktopIntegration -v
```

Platform CI compiles the macOS helpers, exercises the embedded status protocol,
runs Windows native ABI/Unicode/cleanup tests, and runs Linux Xvfb tests. Before
release, manually verify macOS and Windows on a signed-in desktop: permission
denial/grant, Retina/DPI coordinates, visible Unicode text, scrolling, dragging,
lock/unlock, and cancellation. Cross-compilation alone does not verify native
screen capture or input delivery.
