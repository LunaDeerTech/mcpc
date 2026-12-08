param(
    [string]$Token = '',
    [string]$Terra = __MCPC_PUBLIC_URL__,
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA 'mcpc-luna\bin'),
    [string]$Config = (Join-Path $env:APPDATA 'mcpc-luna\config.json'),
    [string]$PanelUpdate = '',
    [string]$PanelVersion = '',
    [int]$PanelPID = 0,
    [ValidateSet('Logon', 'Boot')][string]$StartupMode
)
$ErrorActionPreference = 'Stop'
if ($PanelUpdate) { Write-Host "Panel update $PanelUpdate started (installer PID $PID)." }
$Terra = $Terra.TrimEnd('/')
if (!$Terra -and !$PanelUpdate) { throw 'Terra URL is required' }
$architecture = $env:PROCESSOR_ARCHITEW6432
if (!$architecture) { $architecture = $env:PROCESSOR_ARCHITECTURE }
$arch = switch ($architecture.ToUpperInvariant()) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "Unsupported Windows architecture: $architecture" }
}
if (!(Test-Path -LiteralPath $Config) -and !$Token) {
    throw 'An enrollment token is required for the first installation'
}
# TLS 1.2 for Windows PowerShell 5.1.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
$InstallDir = [IO.Path]::GetFullPath((Resolve-Path -LiteralPath $InstallDir).Path)
$Config = [IO.Path]::GetFullPath($Config)
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
if ($StartupMode -eq 'Boot' -and !([Security.Principal.WindowsPrincipal]$identity).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Boot startup requires an already elevated installer for this user. Use Logon for desktop control.'
}
# Use a different task for every account and config, including test installations.
$keyHash = [Security.Cryptography.SHA256]::Create()
try { $key = $keyHash.ComputeHash([Text.Encoding]::UTF8.GetBytes($Config.ToUpperInvariant())) }
finally { $keyHash.Dispose() }
$taskName = 'MCPC Luna ' + $identity.User.Value + ' ' + [BitConverter]::ToString($key, 0, 8).Replace('-', '')
$watcher = "$Config.watch.ps1"
$previousTask = Get-ScheduledTask -TaskPath '\' -TaskName $taskName -ErrorAction SilentlyContinue
$watchState = @{ Changed = $false; Installed = $false; OldXml = $null }
# File.Replace requires source, destination and backup on the same volume.
$tempId = [guid]::NewGuid().ToString('N')
$watchNext = "$watcher.$tempId.next"
$watchBackup = "$watcher.$tempId.previous"
if (!$StartupMode) {
    $StartupMode = if ($previousTask -and $previousTask.Principal.LogonType -eq 'S4U') { 'Boot' } else { 'Logon' }
}
$watchScript = @'
param([string]$Binary, [string]$Config)
$ErrorActionPreference = 'Stop'
$env:MCPC_LUNA_BACKGROUND_CONFIG = $Config
$dir = Split-Path -Parent $Config
$lock = Join-Path $dir 'install.lock'
while ($true) {
    if ((!(Test-Path -LiteralPath $lock) -or (Test-Path -LiteralPath (Join-Path $lock 'start-ready'))) -and
        !(Test-Path -LiteralPath "$Config.watch-paused")) {
        try {
            $state = & $Binary status --config $Config --json | ConvertFrom-Json
            if ($LASTEXITCODE -eq 0 -and $state.running) {
                $running = [Diagnostics.Process]::GetProcessById($state.pid)
                try { $null = $running.WaitForExit(60000) } finally { $running.Dispose() }
            } elseif ($LASTEXITCODE -eq 0) {
                # Start uses the native detached child and per-config append logs.
                # The installed watchdog owns the restart decision for this desktop.
                & $Binary start --config $Config | Out-Null
            }
        } catch {
            Add-Content -LiteralPath (Join-Path $dir 'luna-watch.log') -Value $_.Exception.Message
        }
    }
    Start-Sleep -Seconds 3
}
'@
function Test-TaskAccount([string]$Name) {
    if (!$Name) { return $false }
    if ($Name -eq $identity.User.Value -or $Name -eq $identity.Name) { return $true }
    try { return ([Security.Principal.NTAccount]::new($Name).Translate([Security.Principal.SecurityIdentifier]).Value -eq $identity.User.Value) } catch { return $false }
}
function Test-InstalledWatch($Task) {
    if (!$Task -or !(Test-TaskAccount $Task.Principal.UserId) -or $Task.Actions.Count -ne 1) { return $false }
    $powerShell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $action = $Task.Actions[0]
    if ($action.Execute -ne $powerShell -or $action.Arguments -cnotmatch '^-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy RemoteSigned -File "([^"]+)" -Binary "([^"]+)" -Config "([^"]+)"$') { return $false }
    return ([IO.Path]::GetFullPath($Matches[1]) -eq $watcher -and
        [IO.Path]::GetFullPath($Matches[2]) -eq $binary -and [IO.Path]::GetFullPath($Matches[3]) -eq $Config)
}
function Stop-InstalledWatch($Task) {
    Stop-ScheduledTask -InputObject $Task
    $until = [DateTime]::UtcNow.AddSeconds(10)
    while ((Get-ScheduledTask -TaskPath '\' -TaskName $taskName).State -in 'Running', 'Queued') {
        if ([DateTime]::UtcNow -ge $until) { throw "Previous watcher for '$taskName' did not stop" }
        Start-Sleep -Milliseconds 200
    }
}
function Install-LunaWatch {
    # Replace the helper atomically. Existing scheduled actions finish their
    # current run with the original in-memory script.
    [IO.File]::WriteAllText($watchNext, $watchScript, [Text.UTF8Encoding]::new($true))
    if (Test-Path -LiteralPath $watcher) {
        [IO.File]::Replace($watchNext, $watcher, $watchBackup)
    } else { [IO.File]::Move($watchNext, $watcher) }
    $watchState.Installed = $true
    $sameTask = $previousTask -and $previousTask.Settings.Enabled -and $previousTask.Triggers.Count -eq 1 -and
        $previousTask.Triggers[0].Enabled -and $previousTask.Principal.RunLevel -eq 'Limited' -and
        (Test-TaskAccount $previousTask.Principal.UserId) -and (
        ($StartupMode -eq 'Logon' -and $previousTask.Principal.LogonType -eq 'Interactive' -and
            $previousTask.Triggers[0].CimClass.CimClassName -eq 'MSFT_TaskLogonTrigger' -and (Test-TaskAccount $previousTask.Triggers[0].UserId)) -or
        ($StartupMode -eq 'Boot' -and $previousTask.Principal.LogonType -eq 'S4U' -and
            $previousTask.Triggers[0].CimClass.CimClassName -eq 'MSFT_TaskBootTrigger'))
    $powerShell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $argsLine = '-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy RemoteSigned -File "' + $watcher + '" -Binary "' + $binary + '" -Config "' + $Config + '"'
    if ($sameTask -and (Test-InstalledWatch $previousTask)) { return }
    if ($PanelUpdate -and $previousTask) { throw 'The registered startup task changed. Use the manual installer to repair it.' }
    $action = New-ScheduledTaskAction -Execute $powerShell -Argument $argsLine
    if ($StartupMode -eq 'Boot') {
        $trigger = New-ScheduledTaskTrigger -AtStartup
        $principal = New-ScheduledTaskPrincipal -UserId $identity.Name -LogonType S4U -RunLevel Limited
    } else {
        $trigger = New-ScheduledTaskTrigger -AtLogOn -User $identity.Name
        $principal = New-ScheduledTaskPrincipal -UserId $identity.Name -LogonType Interactive -RunLevel Limited
    }
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval ([TimeSpan]::FromMinutes(1)) -StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -MultipleInstances IgnoreNew
    if ($previousTask) {
        $watchState.OldXml = Export-ScheduledTask -TaskName $taskName -TaskPath '\'
        $currentTask = Get-ScheduledTask -TaskPath '\' -TaskName $taskName
        if (!(Test-InstalledWatch $currentTask)) { throw "Startup task '$taskName' has an unexpected owner or action. Inspect the task before replacing it." }
        if ($currentTask.State -in 'Running', 'Queued') { Stop-InstalledWatch $currentTask }
    }
    $watchState.Changed = $true
    Register-ScheduledTask -TaskName $taskName -TaskPath '\' -Description 'MCPC Luna connection and process recovery' -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
}
function Start-InstalledLuna {
    [IO.File]::Delete("$Config.watch-paused")
    [IO.File]::WriteAllText((Join-Path $lock 'start-ready'), '')
    $current = Get-ScheduledTask -TaskPath '\' -TaskName $taskName
    if ($current.State -ne 'Running') { Start-ScheduledTask -InputObject $current }
    $until = [DateTime]::UtcNow.AddSeconds(25)
    do {
        $state = & $binary status --config $Config --json | ConvertFrom-Json
        if ($LASTEXITCODE -eq 0 -and $state.running -and $state.version -ceq $expectedVersion) { return $state }
        Start-Sleep -Milliseconds 250
    } while ([DateTime]::UtcNow -lt $until)
    throw "Task '$taskName' did not start Luna $expectedVersion. Check the task history and luna-watch.log; Logon mode requires an active user session."
}
$lock = Join-Path (Split-Path -Parent $Config) 'install.lock'
if ($PanelUpdate) {
    # The running agent owns this private staging directory and lock. It has
    # already checked the artifact against the exact digest supplied by Terra.
    $stage = if ($PSScriptRoot) { [IO.Path]::GetFullPath($PSScriptRoot) }
    if ($PanelUpdate -notmatch '^[a-f0-9-]{36}$' -or !$stage -or
        $stage -ne (Join-Path $InstallDir ('.mcpc-update-' + $PanelUpdate)) -or
        [IO.File]::ReadAllText((Join-Path $lock 'owner')) -cne $PanelUpdate) {
        throw 'Invalid staged panel update'
    }
    Write-Host 'Validated the staged update and installer lock.'
} else {
    New-Item -ItemType Directory -Path (Split-Path -Parent $Config) -Force | Out-Null
    New-Item -ItemType Directory -Path $lock -ErrorAction Stop | Out-Null
    $stage = Join-Path $InstallDir ('.install-' + [guid]::NewGuid().ToString('N'))
}
$download = Join-Path $stage 'mcpc-luna.exe'
$binary = Join-Path $InstallDir 'mcpc-luna.exe'
$backup = Join-Path $stage 'previous.exe'
$wasRunning = $false
$replaced = $false
$stopped = $false
$installed = $false
$pausedBeforeInstall = [IO.File]::Exists("$Config.watch-paused")
$stopAttempted = $false
$manualWatchWasActive = $false
try {
    if (!$PanelUpdate) {
        New-Item -ItemType Directory -Path $stage | Out-Null
        Write-Host "Downloading Luna for windows/$arch..."
        Invoke-WebRequest -UseBasicParsing "$Terra/downloads/luna/windows/$arch" -OutFile $download
        $manifest = (Invoke-WebRequest -UseBasicParsing "$Terra/downloads/luna/manifest").Content
        $artifact = "mcpc-luna-windows-$arch.exe"
        $pattern = '(?m)^([0-9a-fA-F]{64})\s+\*?' + [regex]::Escape($artifact) + '\r?$'
        $match = [regex]::Match($manifest, $pattern)
        if (!$match.Success) {
            throw 'Luna checksum mismatch; the installed binary has not been replaced'
        }
        # Use .NET directly: Get-FileHash may be unavailable when Windows
        # PowerShell inherits a module path from PowerShell 7 or another host.
        $hasher = [Security.Cryptography.SHA256]::Create()
        $stream = $null
        try {
            $stream = [IO.File]::OpenRead($download)
            $actualHash = [BitConverter]::ToString($hasher.ComputeHash($stream)).Replace('-', '')
        } finally {
            if ($null -ne $stream) { $stream.Dispose() }
            $hasher.Dispose()
        }
        if ($actualHash -ne $match.Groups[1].Value) {
            throw 'Luna checksum mismatch; the installed binary has not been replaced'
        }
    }
    $version = & $download version
    $versionMatch = [regex]::Match([string]$version, '^mcpc-luna (\S+)$')
    if ($LASTEXITCODE -ne 0 -or !$versionMatch.Success) { throw 'Invalid Luna binary' }
    $expectedVersion = $versionMatch.Groups[1].Value
    $state = & $download status --config $Config --json
    if ($LASTEXITCODE -ne 0) { throw 'Unable to inspect existing Luna instance' }
    $oldState = $state | ConvertFrom-Json
    $wasRunning = $oldState.running
    if ($PanelUpdate) {
        if ($expectedVersion -cne $PanelVersion -or !$wasRunning -or $oldState.pid -ne $PanelPID) {
            throw 'The running installation changed while staging the panel update'
        }
        $origin = Get-CimInstance -ClassName Win32_Process -Filter "ProcessId=$PanelPID"
        if (!$origin.ExecutablePath -or [IO.Path]::GetFullPath($origin.ExecutablePath) -ne $binary) {
            throw 'Unable to verify the executable that requested the panel update'
        }
        # Stop just the authenticated agent, without terminating the installer
        # child. The candidate CLI rechecks the expected PID and configuration.
        Write-Host "Stopping verified Luna PID $PanelPID."
        $stopAttempted = $true
        & $download stop --config $Config --pid $PanelPID
        if ($LASTEXITCODE -ne 0) { throw 'Unable to stop the Luna instance that requested the panel update' }
    } else {
        # Let the scheduler stop its own process tree before asking the CLI to
        # stop any surviving Luna. A limited installer may not have termination
        # access to the agent that the same user's scheduled task launched.
        if ($previousTask) {
            $currentTask = Get-ScheduledTask -TaskPath '\' -TaskName $taskName
            if ($currentTask.State -in 'Running', 'Queued') {
                if (!(Test-InstalledWatch $currentTask)) { throw "Active startup task '$taskName' does not match this installation." }
                $manualWatchWasActive = $true
                Stop-InstalledWatch $currentTask
            }
        }
        $stopAttempted = $true
        & $download stop --config $Config
        if ($LASTEXITCODE -ne 0) { throw "Unable to stop existing Luna (PID $($oldState.pid)) for '$Config'. Use the account and privilege level that originally started it, then retry." }
    }
    $stopped = $true
    if (Test-Path -LiteralPath $binary) { Move-Item -LiteralPath $binary -Destination $backup }
    $replaced = $true
    Move-Item -LiteralPath $download -Destination $binary
    if ($PanelUpdate) { Write-Host "Installed Luna $expectedVersion; checking the scheduled task." }
    if ($Token) {
        & $binary enroll --terra $Terra --token $Token --config $Config
        if ($LASTEXITCODE -ne 0) { throw 'Luna enrollment failed' }
    }
    Install-LunaWatch
    if ($PanelUpdate) { Write-Host "Starting Luna via task '$taskName'." }
    $state = Start-InstalledLuna
    Write-Host "Luna $expectedVersion is running (pid $($state.pid))."
    Write-Host "Configuration: $Config"
    Write-Host "Startup: $StartupMode (Task Scheduler: $taskName)"
    $installed = $true
} catch {
    $failure = $_
    if ($PanelUpdate) { Write-Warning ("Panel update failed: " + $failure.Exception.Message) }
    [IO.File]::Delete((Join-Path $lock 'start-ready'))
    if ($PanelUpdate) {
        # Keep detailed errors in the local installer log, not in control frames.
        $receipt = "$Config.update-failure"
        $msg = if ($stopped) { 'Installation failed; inspect luna-update.log for rollback details.' } else { 'Update failed before replacement. See luna-update.log.' }
        try {
            [IO.File]::WriteAllText("$receipt.tmp", "$PanelUpdate`n$msg", (New-Object Text.UTF8Encoding($false)))
            if (Test-Path -LiteralPath $receipt) { [IO.File]::Replace("$receipt.tmp", $receipt, [System.Management.Automation.Language.NullString]::Value) }
            else { [IO.File]::Move("$receipt.tmp", $receipt) }
        } catch { Write-Warning "Could not record update failure locally: $_" }
    }
    # Failure to repair a task definition must never skip the binary rollback.
    $recoveryErrors = @()
    if ($watchState.Changed) {
        try {
            if (Get-ScheduledTask -TaskPath '\' -TaskName $taskName -ErrorAction SilentlyContinue) {
                Stop-ScheduledTask -TaskPath '\' -TaskName $taskName
                Unregister-ScheduledTask -TaskPath '\' -TaskName $taskName -Confirm:$false
            }
            if ($watchState.OldXml) { Register-ScheduledTask -TaskPath '\' -TaskName $taskName -Xml $watchState.OldXml -Force | Out-Null }
        } catch { $recoveryErrors += $_.Exception.Message }
    }
    try {
        if (Test-Path -LiteralPath $watchBackup) {
            [IO.File]::Replace($watchBackup, $watcher, [System.Management.Automation.Language.NullString]::Value)
        } elseif (!$previousTask -and $watchState.Installed) { [IO.File]::Delete($watcher) }
    } catch { $recoveryErrors += $_.Exception.Message }
    if ($replaced) {
        if (Test-Path -LiteralPath $binary) {
            # The new executable may itself be the cause of failure. Use the
            # previous version's verified process identity/stop implementation.
            $stopper = if (Test-Path -LiteralPath $backup) { $backup } else { $binary }
            & $stopper stop --config $Config | Out-Null
            if ($LASTEXITCODE -ne 0) { throw "Upgrade failed and Luna could not be stopped. Previous binary retained at $backup. $failure" }
            Remove-Item -LiteralPath $binary -Force
        }
        if (Test-Path -LiteralPath $backup) {
            Move-Item -LiteralPath $backup -Destination $binary
        }
    }
    if ($stopped -and $wasRunning -and (Test-Path -LiteralPath $binary)) {
        try {
            if ($previousTask) {
                $expectedVersion = $oldState.version
                Start-InstalledLuna | Out-Null
            } else {
                & $binary start --config $Config | Out-Null
                if ($LASTEXITCODE -ne 0) { throw 'Previous binary restored but restart failed' }
            }
        } catch { $recoveryErrors += $_.Exception.Message }
    }
    if ($stopAttempted) {
        if ($pausedBeforeInstall -and ![IO.File]::Exists("$Config.watch-paused")) { [IO.File]::WriteAllText("$Config.watch-paused", '') }
        elseif (!$pausedBeforeInstall) { [IO.File]::Delete("$Config.watch-paused") }
    }
    if ($manualWatchWasActive) {
        try {
            $restoredTask = Get-ScheduledTask -TaskPath '\' -TaskName $taskName
            if ((Test-InstalledWatch $restoredTask) -and $restoredTask.State -notin 'Running', 'Queued') {
                Start-ScheduledTask -InputObject $restoredTask
            }
        } catch { $recoveryErrors += $_.Exception.Message }
    }
    if ($recoveryErrors.Count) { throw "$failure; startup recovery: $($recoveryErrors -join ', ')" }
    throw $failure
} finally {
    # Keep a previous binary if rollback could not restore it.
    try {
        [IO.File]::Delete($watchNext)
        if ($installed) { [IO.File]::Delete($watchBackup) }
        if (($installed -or !(Test-Path -LiteralPath $backup)) -and (Test-Path -LiteralPath $stage)) {
            if ($PanelUpdate) {
                foreach ($path in @($backup, $download, $PSCommandPath)) {
                    if (Test-Path -LiteralPath $path) { Remove-Item -LiteralPath $path -Force }
                }
                [IO.Directory]::Delete($stage)
            } else { Remove-Item -LiteralPath $stage -Recurse -Force }
        }
    } finally {
        [IO.File]::Delete((Join-Path $lock 'start-ready'))
        if ($PanelUpdate) { [IO.File]::Delete((Join-Path $lock 'owner')) }
        [IO.Directory]::Delete($lock)
    }
}
