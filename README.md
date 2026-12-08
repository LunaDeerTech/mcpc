# MCPC (mcp-pc)

MCPC connects a self-hosted `mcpc-terra` service with one or more personal
computers running `mcpc-luna`. Terra exposes each project as an independent
Model Context Protocol endpoint while Luna keeps the connection outbound.

## Quick start

Build both binaries:

```sh
make build VERSION=0.5.4
```

To serve macOS/Linux/Windows downloads as well, build the six Luna
artifacts and their checksum manifest:

```sh
make build-luna VERSION=0.5.4
```

macOS computer use embeds a signed native helper in each Luna binary. Building
all six release artifacts on Linux/Windows requires the two helpers compiled
on macOS first; `make build-luna` builds them automatically on macOS. The release
workflow supplies them automatically. See [computer-use build instructions](docs/computer-use.md#building-and-testing).

Run terra locally:

```sh
MCPC_ADMIN_PASSWORD=change-me \
MCPC_PUBLIC_URL=http://localhost:8080 \
MCPC_DATA_PATH=./data/mcpc.db \
./bin/mcpc-terra
```

For deployment with the published GHCR image, copy `deploy/.env.example` to
`.env` and pull the image before starting the service:

```sh
docker login ghcr.io
docker compose -f deploy/docker-compose.ghcr.yml pull
docker compose -f deploy/docker-compose.ghcr.yml up -d
```

The GHCR Compose file uses the fixed published `0.5.4` image and only requires
`MCPC_PUBLIC_URL` and `MCPC_ADMIN_PASSWORD`. The repository package is private,
so `docker login ghcr.io` requires a GitHub token with package read access. It maps
port `8080` to the container's plain HTTP port 8080 and persists the SQLite
database in the `mcpc-data` volume. MCPC does not install or manage
Caddy, Nginx, Traefik, certificates, DNS, or HTTPS. Configure your own public
domain and reverse proxy; it must forward ordinary HTTP, Streamable HTTP
streaming responses, and WebSocket `Upgrade` connections to terra unchanged.

For local development and Dockerfile debugging, keep using the original
source-build Compose file, after placing the macOS helpers in
`internal/computer/native/bin` as described in the build instructions above:

```sh
docker compose -f deploy/docker-compose.yml up -d --build
```

The web console is available at `/login` and uses the single administrator
password configured through `MCPC_ADMIN_PASSWORD` (there is no username
field). Create a Luna, copy its one-time install command, then add its folders
to a project. The project MCP URL is shown in the project page and remains
stable when the project is renamed.

The Vue 3 console is bundled into the Terra binary by `make build`; Node/npm
are build-time dependencies only. `cmd/mcpc-terra/webdist` is generated and
ignored by Git. Run `make web` before invoking Go commands directly on Terra
or running `go test ./...` / `go vet ./...` from a clean checkout. `make build`,
`make test vet`, release builds, and Docker builds prepare the console automatically.
For frontend-only development, run
`cd web && npm run dev` while a Terra instance is listening on `:8080`.

The generated command is shaped like:

```sh
curl -fsSL https://mcpc.example.com/install.sh | sh -s -- --token '<one-time-token>'
```

It installs a user-level launchd service on macOS or a systemd user service on
Linux. Re-running it without a token upgrades the binary while keeping the
device identity and Luna ID. The installer stops older instances that use the
same configuration before replacing the binary, then restarts exactly one
instance. Linux hosts without a working systemd user manager use Luna's
managed background mode instead; its detached process writes `luna.log` and
`luna.err` beside the configuration.
The installer reports success only after the new process and version are
verified; failed upgrades restore the previous binary and service definition
when available.

### Update Luna from the console

Open the device under **Luna**, then select **客户端版本 → 更新**. The dialog shows the running
version and the release bundled with this Terra. Choose **远程更新** to update
an online device. The restart stops processes managed by Luna and disconnects
its active sessions and tunnels.
You can close the dialog and return later. Terra confirms success when the
same device reconnects and reports the target version.

The device downloads the binary for its OS and architecture from its enrolled
Terra over HTTPS (HTTP also works on loopback). Luna checks the SHA-256 and
the executable's version before restarting, and keeps its configuration and
device identity. If the new process fails its local startup checks, the
installer attempts to restore the previous binary. Local installer diagnostics
are in `luna-update.log` beside the configuration. If the device loses power
during replacement, check the log and the local Luna status. An interrupted
installer may leave an `install.lock` directory requiring manual recovery.

Luna versions that predate panel updates require one manual upgrade using
the command in the dialog. Panel updates support the installer-managed
systemd user service, macOS launchd service, and managed background process.
Foreground runs and custom services can use the manual update instructions.
Headless macOS LaunchDaemon installations switch back to login mode for
maintenance. See [Luna startup modes](docs/luna-startup.md).

### Windows

Windows 10/11 and Windows Server 2016 or newer are supported on amd64 and
arm64. In the console, choose **Windows (PowerShell)** when creating a Luna,
rotating device credentials, or updating the client. Run the copied command
in PowerShell.

The installation dialog provides separate macOS/Linux and Windows tabs. For a
new Luna, it selects a tab based on the browser's operating system; you can
switch tabs when installing on a different computer. Credential rotation uses
the Luna's reported operating system when available.

To install or rotate credentials manually, replace the Terra URL and use the
new one-time token from the console:

```powershell
$terra = 'https://mcpc.example.com'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
& ([scriptblock]::Create((Invoke-RestMethod "$terra/install.ps1"))) -Token '<one-time-token>'
```

To update an installed Luna while keeping its device credentials, run the same
installer without a token:

```powershell
$terra = 'https://mcpc.example.com'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
& ([scriptblock]::Create((Invoke-RestMethod "$terra/install.ps1")))
```

The installer selects the machine's architecture, downloads and verifies the
binary, registers a per-user Task Scheduler watchdog, and starts Luna. It
recovers the process after a crash and starts it at desktop logon. For
headless boot startup use `-StartupMode Boot` from an elevated installer
for that same account. Earlier Terra installers only start a detached process.
See [Luna startup modes](docs/luna-startup.md). If the console still shows an old interface after upgrading Terra,
refresh it with Ctrl+F5. The `/install.sh` command is for macOS/Linux.

For a manual build, use `make build-luna`, or build on Windows directly:

```powershell
go build -o mcpc-luna.exe ./cmd/mcpc-luna
```

For a prebuilt binary, download from your Terra server using PowerShell
(replace the server URL and choose `arm64` for Windows on ARM):

```powershell
$terra = 'https://mcpc.example.com'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
Invoke-WebRequest "$terra/downloads/luna/windows/amd64" -OutFile mcpc-luna.exe
Invoke-WebRequest "$terra/downloads/luna/manifest" -OutFile SHA256SUMS
$expected = ((Get-Content SHA256SUMS | Where-Object { $_ -match '  mcpc-luna-windows-amd64\.exe$' }) -split '\s+')[0]
if (!$expected -or (Get-FileHash .\mcpc-luna.exe -Algorithm SHA256).Hash -ne $expected) {
    throw 'Luna checksum mismatch'
}
.\mcpc-luna.exe enroll --terra $terra --token '<one-time-token>'
.\mcpc-luna.exe start
.\mcpc-luna.exe status --json
# To stop:
.\mcpc-luna.exe stop
```

Failed installer upgrades restore the previous binary when available.
For the manual steps above, copy the one-time token from the console. The default Windows
configuration is `%APPDATA%\mcpc-luna\config.json`. Background mode keeps running
after the terminal closes and writes `luna.log` and `luna.err` beside the config;
these manual binary-only steps do not register a startup task. Use the
PowerShell installer above for automatic recovery and startup.
For foreground use, run `.\mcpc-luna.exe run` and press Ctrl+C to exit.
Before upgrading, run `stop`, replace the executable, then run `start`; the
existing configuration keeps the device identity.

Add Windows mounts in the console using absolute paths such as
`C:\Users\Alice\Projects` or `\\server\share\project`. MCP file paths remain
relative to the mount, and may use `/` separators. Commands run through
`cmd.exe /D /S /C`, so use Windows command syntax; PowerShell commands can be
invoked explicitly with `powershell.exe -NoProfile -Command "..."`.
Command timeouts and process stops terminate the entire Windows Job Object,
and Luna exit also cleans up its managed descendants. `stop` force-terminates
the Windows Luna process and its children.

Luna also exposes `start`, `stop`, and `status` commands for the configured
instance. `status --json` reports the running PID, binary version, normalized
configuration path, and state-file paths. Every `run` process holds an
operating-system lock for its configuration, so starting the same Luna twice
fails before it can open a second Terra connection.

On Windows and macOS, Luna keeps the system and display awake while running by
default. Configure **保持唤醒** on the Luna detail page in Terra to keep both
system and display awake, keep only the system awake, or disable it. Online
changes apply immediately; offline devices synchronize when they reconnect.
See [keep-awake configuration and limits](docs/keep-awake.md).

## Publish the container image

The GitHub Actions workflow publishes the Terra image to GitHub Container
Registry whenever a semantic-version tag is pushed. It uses the repository's
`GITHUB_TOKEN`, so the repository Actions settings must allow workflows to read
and write packages.

Create and push a release tag from a clean checkout:

```sh
git tag -a v0.5.4 -m "Release v0.5.4"
git push origin main --follow-tags
```

The workflow publishes `ghcr.io/<owner>/<repository>` with `0.5.4`, `0.5`,
and `latest` tags. GitHub may keep a newly published package private until its
package visibility is changed in the repository's Packages settings. The
workflow also supports manual dispatch with a version input for retrying a
release when needed.

## Public MCP/OAuth endpoints

- `/mcp/{project_id}` — stateless Streamable HTTP MCP endpoint.
- `/api/v1/session` — password-only browser session and CSRF bootstrap for the web console.
- `/api/v1/overview` — authenticated Terra/Luna/project summary used by the dashboard.
- `/.well-known/oauth-protected-resource/mcp/{project_id}` — project resource metadata.
- `/.well-known/oauth-authorization-server` — OAuth discovery.
- `/oauth/authorize`, `/oauth/token`, `/oauth/register`, `/oauth/revoke` — PKCE S256 OAuth endpoints.
- `/agent/v1/enroll`, `/agent/v1/challenge`, `/agent/v1/connect` — Luna enrollment and reverse channel.
- `/agent/v1/tunnel-stream` — one-use Luna data channel used by public tunnels.
- `/tunnel/{secret}/...` — bearer-capability public URL for an active tunnel.

The **配置** (Settings) page manages one shared host allowlist for OAuth callback
URLs and browser CORS on the public OAuth/MCP endpoints. Its initial values are
`chatgpt.com`, `*.chatgpt.com`, `chat.openai.com`, `*.chat.openai.com`,
`localhost`, `127.0.0.1`, and `::1`. Existing installations receive these defaults
when first upgraded. Add a client's callback host and, if different, the host
of the website making browser requests to enable that client.

Enter one hostname or IP address per line, without a scheme, port, or path.
`*.example.com` matches subdomains only; add `example.com` separately to allow
the root domain. All ports are allowed. Remote URLs must use HTTPS; only
`localhost`, `127.0.0.1`, and `::1` may use HTTP. CORS origins must be origins
without paths. OAuth callbacks must still exactly match a URI registered by
the client, and the normal PKCE and authorization checks still apply.

Changes take effect immediately and persist in SQLite across restarts. An empty
list disables new OAuth registrations/authorizations and browser CORS access;
it is not replaced with defaults on restart. Removing a host does not revoke
previously issued access or refresh tokens. CORS applies only to public
OAuth/MCP endpoints; the administration API still requires a session and CSRF
protection. Administrators can also read or replace the list using `GET` or
`PUT /api/v1/settings/oauth` with `{"allowed_hosts":["example.com"]}`.

### Project Bearer connection tokens

The project detail page can create a standard Streamable HTTP bearer credential
for MCP clients that support a fixed `Authorization` header or Bearer/API key
field. The resulting configuration is:

```text
MCP URL:    https://your-domain.example/mcp/{project_id}
Header:     Authorization: Bearer <token>
```

The administrator-only token APIs are `GET`, `POST`, and `DELETE` at
`/api/v1/projects/{project_id}/mcp-token`. They use the existing administrator
session and CSRF protection. A project has at most one active token: generating
or rotating a token immediately invalidates the previous one, and revocation is
permanent until a new token is generated. The plaintext is returned only by the
create/rotate response and is not shown again after the page is refreshed; Terra
stores only its SHA-256 hash. The token has the complete MCP scope set, while
the read, write, execute, HTTP, tunnel, and computer-use permissions of each mount still
apply. Tokens in URL query parameters are not supported.

OAuth remains available for clients that need the discovery and authorization
flow. ChatGPT web uses remote MCP tools provided by its connector/plugin
surface and does not read local Codex configuration, so whether a particular
ChatGPT web account exposes a Bearer/API key field must be confirmed in that
account's connector UI. See the [official ChatGPT MCP documentation](https://learn.chatgpt.com/zh-Hans/docs/extend/mcp).

### Computer use

Agent clients can inspect and control the primary desktop of an authorized Luna
through the existing project MCP endpoint. Enable **桌面操作** on a project mount,
then grant the OAuth `computer.use` scope or rotate the project Bearer token.
Existing mounts remain disabled after upgrade and existing tokens retain their
previous scopes.

The tools are `list_computers`, `computer_status`, `computer_screenshot`, and
`computer_action`. Actions include moving, clicking, double-clicking, dragging,
scrolling, key chords, and Unicode text input. Capture the whole primary display
or a rectangle at native resolution. A cropped screenshot reports its origin
so you can convert image positions to click coordinates. Set
`return_screenshot: true` on an action to get the next frame in the same MCP call.
The `mount_id` selects the device;
**desktop access is not confined to the mount directory**.

Luna supports interactive macOS 12.3+ and Windows 10 1607+/Windows Server
2016+ sessions, Linux X11 with XTEST, and Linux Wayland sessions using Sway
with an explicitly selected output. See [desktop setup, examples, limits, and
platform testing](docs/computer-use.md).

### Working with mounted files and processes

`list_mounts` shows the operations available to the current token on each
mount. For an online execution mount, use the reported OS and shell to choose
command syntax. The tool list also reflects the token's scopes.

`list_directory` returns up to 100 entries by default (maximum 500).
`search_files` applies a bare glob such as `*.log` to filenames in every
subdirectory. Use `**` as a path component to match across directories.
Continue either operation with the returned `next_cursor` and the same query.
Search reports skipped files and whether a result, scan or response limit was
reached. Cursors traverse the live filesystem.

`read_file` accepts byte offsets. Its default SHA-256 covers the complete file.
For read-only paging use `omit_sha256: true` and the returned `next_offset`.
File resource URIs return a complete file up to 1 MiB. Use the paged tool for
larger files. File writes and patches preserve an existing file's ordinary
permission bits.

`run_command` limits stdout and stderr to 512 KiB each. A confirmed timeout
returns the captured diagnostics with the tool error. For a managed process,
pass `next_cursor` from `read_process_output` back as `cursor` for the same
stream. Each stream retains its most recent 4 MiB. Exited processes report
their exit code and finish time. Their logs are retained for up to 15 minutes,
with oldest-first eviction above 64 completed processes or 32 MiB of retained
log buffers.

### File patches

The `apply_patch` MCP tool updates **one existing UTF-8 file per call**, up to
1 MiB before and after the edit. Pass the selected `mount_id`, a `patch` string,
and preferably the `expected_sha256` returned by `read_file`. The result contains
the mount-relative `path` and the SHA-256 of the saved bytes.

For example, to replace one line with two lines, use this patch text:

```text
*** Begin Patch
*** Update File: src/example.txt
@@
-old
+first
+second
*** End Patch
```

Use real newline characters in the patch string; a JSON serializer represents
them as `\n` on the wire. Do not double-escape them into literal backslash-n text.
Both LF and CRLF patch strings are accepted, independently of the file's endings.

- Include exactly one `*** Update File: <mount-relative path>` header and one
  or more `@@` hunks. The Begin/End wrapper is optional, but must be complete
  when present. Multiple files and Add/Delete/Move operations are rejected;
  use separate calls and the dedicated file tools for those operations.
- Every hunk line starts with a space (unchanged context), `-` (removal), or
  `+` (addition). Blank lines also need the appropriate prefix. Each hunk must
  add or remove at least one line. Unrecognized lines are errors.
- Hunks match exact source text in forward, non-overlapping order against the
  original file. Indentation and trailing spaces matter. For repeated context,
  `@@ <exact source line>` starts the search at that anchor. This is not a
  unified-diff line-number header.
- Insertions into a non-empty file need context, an anchor, or a final
  `*** End of File` marker. With additions only, an anchor inserts immediately
  after its line; the EOF marker appends at EOF. With context/removals, the EOF
  marker requires the matched block to reach the end of the file. The marker
  must be the final line of the final hunk, before `*** End Patch` if wrapped.
- Matching ignores LF versus CRLF. Untouched and context lines retain their
  original endings, including mixed endings. Added lines use the original
  file's first line ending, or LF if it has none. The output retains whether
  the original file ended with a newline; an empty input defaults to LF and a
  final newline. Deleting all lines produces an empty file.

Parsing and matching finish before one atomic write. Invalid input, a failed
hunk, or a stale hash leaves the file unchanged. The final write also checks
the hash of the exact source bytes used to calculate the patch, so concurrent
Luna writes cannot silently overwrite a newer version.

Patch execution happens in **Luna**. Deploying a Terra update alone does not
update this behavior: upgrade and restart each affected Luna as well. After
upgrading, verify a multi-line patch and read the file back through MCP.

### Inspect a local HTTP response

Use `http_fetch` with the managed process ID and a path such as
`/health?format=json`. It accepts GET and HEAD. Set `max_bytes` to limit the
body returned to the client (1–2,097,152 bytes, default 2 MiB). The response
includes `returned_bytes`, and `truncated` is true if part of the body was
omitted. UTF-8 text ends at a complete character. For repeated response
headers, `header_values` contains all values and `headers` contains the first.
Using `max_bytes` requires a Luna that supports bounded HTTP responses.

### Public tunnels

Projects can grant a mount the `tunnel` permission and OAuth clients can request the
`tunnels.manage` scope. The MCP tools `create_tunnel`, `list_tunnels`, and
`close_tunnel` expose only processes that were started through MCPC and are still
known to Luna as managed processes; callers cannot provide an arbitrary Luna port.
`create_tunnel` returns a high-entropy bearer URL under `/tunnel/{secret}/`. The
default lifetime is one hour and the maximum is 24 hours. Treat that URL as a
secret: anyone who has it can reach the proxied application until the tunnel is
closed, expires, its managed process is stopped, the mount is removed or loses
`tunnel` permission, or the Luna is revoked. A temporarily offline Luna yields HTTP
503 and the same URL becomes usable again when that Luna reconnects while the
managed process is still running. Terra closes tunnels when Luna reports
that their process has exited, including after a reconnect. During the
transition a request can receive HTTP 410 for a process that has just ended;
subsequent requests to a closed tunnel receive HTTP 404.

Tunnel traffic uses a dedicated outbound Luna WebSocket per upstream connection,
separate from the MCP/control channel. Terra strips its own session cookie and CSRF
header, sanitizes forwarded headers, preserves application `Authorization` and
`Origin`, rewrites root-relative redirects and cookie paths to the tunnel prefix,
and supports ordinary HTTP streaming and WebSocket upgrades. Tunnel URLs are
path-based, so applications that hard-code origin-root asset or API URLs may require
base-path configuration. See `docs/reverse-proxy.md` for deployment requirements and
path-mode limitations.

The server uses SQLite with WAL and foreign keys. Create a consistent online
backup with:

```sh
bin/mcpc-terra backup --data /data/mcpc.db --output /backup/mcpc.db
```

`MCPC_PUBLIC_URL` is the canonical OAuth issuer/resource base and should be a
no-trailing-slash HTTPS URL in production. Do not rely on an arbitrary Host or
Forwarded header to derive it.

## Web console display contracts

The project list retains its existing array shape and project fields, with
`mount_count` and `mcp_url` added to each entry. Clients should use the returned
canonical URL rather than reconstructing it from the browser host. Luna responses
omit `last_seen` until the device has connected; the console also tolerates legacy
zero timestamps. Collection endpoints return JSON arrays, including `[]` when
there are no resources; clients do not need a separate `null` case.

The authorization page receives validated client, project, resource and normalized
scope information from Terra. Display names supplied in query parameters are not
trusted. Posting `decision=deny` to the authorization endpoint validates the request
and returns `access_denied` with the original state to the registered callback,
without issuing a code or token. Existing signed-in sessions require CSRF protection
for either decision. Recoverable consent errors return to the authorization page.

### Mount identity and metadata

Each project mount keeps both human-readable metadata and stable execution identity:

- `alias` / MCP `display_name` — user-defined display name; aliases do not need to be unique within a project.
- `description` — optional description of the directory's purpose.
- `luna_name` and `luna_id` — the device name and stable device identifier; both remain available to clients.
- `path` — the exact absolute path on that Luna.
- `mount_id` — the authoritative mount identifier used for tool calls.

This intentionally changes the meaning of MCP `display_name`: clients that previously
read a device name from it must use `luna_name` or `luna_id` instead.

MCP clients should call `list_mounts` first and select a mount using the alias,
description, device name, stable device ID, and exact path together. They must pass the returned
`mount_id` to `run_command` and `start_process`; these tools never infer a device
from the display alias. Their `cwd` is relative to the selected mount, and an empty
value runs at that mount's root.

Frontend checks are run with `cd web && npm test && npm run typecheck && npm run build`.
Backend regression checks are run with `make test vet`, which first builds the
console needed by Go's embed directive. Responsive and keyboard
checks should additionally cover the shared navigation drawer, modal focus and
focus restoration, narrow list cards, long paths, and retained data after refresh
failure. Test resource creation and authorization against an isolated database.
