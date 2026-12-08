# Luna startup modes

The desktop installers use the installing user's account. Luna reuses the
enrolled configuration when it restarts and retries when Terra is temporarily
offline. A locked desktop or a headless session can limit computer use even
when file and process tools are available.

## Linux

The installer enables `mcpc-luna.service` in the installing user's systemd
manager. Systemd restarts Luna if it exits unexpectedly. For startup before
login, that user's manager must start at boot and survive logout. The installer
asks logind to enable lingering under the user's existing permissions and
reports whether it verified the setting. Check it with:

```sh
loginctl show-user "$(id -u)" -p Linger
systemctl --user status mcpc-luna.service
```

If the result is `Linger=no`, an administrator can run
`loginctl enable-linger USER` for the installation account. This setting
applies to all of that account's enabled user services. Existing installations
can run the current installer once or enable lingering explicitly. A panel
binary update preserves the existing service configuration.

On a host without a working systemd user manager the installer can still
start a detached Luna. To start that installation automatically after a
reboot, configure the host's supervisor to run `mcpc-luna run --config PATH`.

## Windows

Run the Terra PowerShell installation command for an ordinary logged-in user.
The installer registers one Task Scheduler task per account and configuration.
Its logon trigger runs a watchdog in the user's interactive session. The
watchdog keeps Luna running after a terminal closes and restarts it after an
unexpected exit. The task name is printed on successful installation. An
explicit `mcpc-luna.exe stop --config ...` pauses the watchdog; an explicit
`start` resumes recovery. Logs are beside the configuration.

If the console shows a version followed by **offline**, refresh the device page,
then check the installed process under the account that installed it:

```powershell
$config = Join-Path $env:APPDATA 'mcpc-luna\config.json'
$exe = Join-Path $env:LOCALAPPDATA 'mcpc-luna\bin\mcpc-luna.exe'
& $exe status --config $config --json | ConvertFrom-Json | Select-Object running,pid,version
Test-Path -LiteralPath "$config.watch-paused"
```

For a running process, check `luna.err` beside the configuration for connection
or authentication errors at the time of the disconnect. A `.watch-paused`
marker suspends automatic recovery after the process exits. A failed manual
stop in 0.6.0 could leave this marker behind.

To repair an existing 0.6.0 installation after updating Terra, run the manual
update command from the device page in a local PowerShell window under the
original installation account, using its original privilege level. Run it
without an enrollment token to keep the device identity and configuration.

To start before anyone signs in, append `-StartupMode Boot` to the install
command and run it from an already elevated PowerShell for the same account.
This registers a startup trigger using S4U with limited privileges, without
storing a password. Use a local, unencrypted-by-EFS config and working
directory: S4U has no delegated Windows network credentials and cannot
access EFS files. Application-level HTTPS/WebSocket connections to Terra
use Luna's enrolled device credentials. Boot mode has no interactive desktop.
Run the installer again with `-StartupMode Logon` to switch back. The two modes
share one task, and upgrades without a mode argument preserve the selection.

To remove startup registration, use the exact name printed by the installer:

```powershell
Stop-ScheduledTask -TaskName '<printed task name>'
Unregister-ScheduledTask -TaskName '<printed task name>' -Confirm:$false
.\mcpc-luna.exe stop
```

## macOS

The standard installer creates a per-user LaunchAgent with `RunAtLoad` and
`KeepAlive`. It starts when the account logs in to the graphical desktop,
restarts after a crash, and stops on logout.

For a headless machine, first install and enroll Luna as a normal local
account. From a trusted checkout an administrator can then switch that
installation to a LaunchDaemon. The helper registers the service, while Luna
itself runs as the specified account. An encrypted startup volume must first
be unlocked using the Mac's configured FileVault boot procedure.

```sh
sudo sh scripts/macos-luna-boot.sh enable account
sudo launchctl print "system/com.lunadeertech.mcpc-luna.boot.$(id -u account)"
```

For a custom installation supply the absolute binary and config paths after
the account name. The helper saves the matching LaunchAgent outside its
loadable plist name to keep the two modes mutually exclusive. File, command
and networking tools can run before a graphical login. Desktop capture and
input require the interactive LaunchAgent and the usual macOS permissions.

For maintenance, restore the standard installation mode, update Luna with
the per-user installer, then enable boot mode again:

```sh
sudo sh scripts/macos-luna-boot.sh disable account
```
