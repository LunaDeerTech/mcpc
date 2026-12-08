# This fixture is used only on an explicitly opted-in, elevated disposable runner.
param(
    [ValidateSet('Install', 'Inspect', 'Cleanup')][string]$Step,
    [string]$Account, [string]$Root, [string]$Terra, [int]$LunaPid
)
$ErrorActionPreference = 'Stop'
# A PowerShell 7 Actions shell can pass its own module path to WinPS 5.1.
$env:PSModulePath = (Join-Path $PSHOME 'Modules') + ';' + $env:PSModulePath
if ($Account -notmatch '^mcpct[0-9a-f]{12}$' -or (Split-Path $Root -Parent) -ne $env:ProgramData -or (Split-Path $Root -Leaf) -notlike 'mcpc-boot-test-*') {
    throw 'Invalid disposable Windows fixture'
}
$config = Join-Path $Root 'device\config.json'
$bootstrapName = "MCPC test installer $Account"
$bootstrap = Join-Path $Root 'bootstrap.ps1'
$result = Join-Path $Root 'result'
if ($Step -eq 'Install') {
    $password = [guid]::NewGuid().ToString('N') + 'Aa!7'
    $secure = [Security.SecureString]::new()
    try {
        foreach ($character in $password.ToCharArray()) { $secure.AppendChar($character) }
        $secure.MakeReadOnly()
        $user = New-LocalUser -Name $Account -Password $secure -PasswordNeverExpires
    } finally { $secure.Dispose() }
    Add-LocalGroupMember -SID 'S-1-5-32-544' -Member $user
    & icacls.exe $Root /inheritance:r /grant:r '*S-1-5-32-544:(OI)(CI)F' '*S-1-5-18:(OI)(CI)F' ("*{0}:(OI)(CI)M" -f $user.SID.Value) | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Unable to secure the disposable boot test directory' }
    [IO.File]::WriteAllText((Join-Path $Root 'token'), $env:MCPC_BOOT_TEST_TOKEN)
    $script = @'
param([string]$Root, [string]$Terra)
$ErrorActionPreference = 'Stop'
$result = Join-Path $Root 'result'
try {
    $tokenFile = Join-Path $Root 'token'
    $token = [IO.File]::ReadAllText($tokenFile)
    [IO.File]::Delete($tokenFile)
    $installer = [scriptblock]::Create((Invoke-RestMethod "$Terra/install.ps1"))
    & $installer -Token $token -Terra $Terra -InstallDir (Join-Path $Root 'bin') -Config (Join-Path $Root 'device\config.json') -StartupMode Boot *> (Join-Path $Root 'install.log')
    [IO.File]::WriteAllText($result, 'ok')
} catch {
    [IO.File]::WriteAllText($result, $_.Exception.Message)
    exit 1
}
'@
    [IO.File]::WriteAllText($bootstrap, $script)
    $action = New-ScheduledTaskAction -Execute "$env:SystemRoot\System32\WindowsPowerShell\v1.0\powershell.exe" -Argument ('-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "{0}" -Root "{1}" -Terra "{2}"' -f $bootstrap,$Root,$Terra)
    # A batch logon, like a service, has no logged-in user desktop.
    Register-ScheduledTask -TaskPath '\' -TaskName $bootstrapName -Action $action -User "$env:COMPUTERNAME\$Account" -Password $password -RunLevel Highest | Out-Null
    Start-ScheduledTask -TaskPath '\' -TaskName $bootstrapName
    $until = [DateTime]::UtcNow.AddSeconds(75)
    while (!(Test-Path -LiteralPath $result) -and [DateTime]::UtcNow -lt $until) { Start-Sleep -Milliseconds 300 }
    $info = Get-ScheduledTaskInfo -TaskPath '\' -TaskName $bootstrapName
    if (!(Test-Path -LiteralPath $result)) { throw "Batch installer did not complete. Task result: $($info.LastTaskResult)" }
    $status = [IO.File]::ReadAllText($result)
    if ($status -ne 'ok') { throw "Batch installation failed: $status" }
    return
}
$user = Get-LocalUser -Name $Account -ErrorAction SilentlyContinue
$tasks = if ($user) {
    @(Get-ScheduledTask -TaskPath '\' | Where-Object { $_.TaskName -like "MCPC Luna $($user.SID.Value) *" })
}
if ($Step -eq 'Cleanup') {
    foreach ($task in @($tasks) + @(Get-ScheduledTask -TaskPath '\' -TaskName $bootstrapName -ErrorAction SilentlyContinue)) {
        if (!$task) { continue }
        Stop-ScheduledTask -InputObject $task
        Unregister-ScheduledTask -InputObject $task -Confirm:$false
    }
    if ($user) {
        # Scope cleanup to this test account's processes. Its Luna is detached.
        foreach ($p in Get-CimInstance Win32_Process -Filter "Name='mcpc-luna.exe' OR Name='powershell.exe'") {
            if ((Invoke-CimMethod -InputObject $p -MethodName GetOwnerSid -ErrorAction SilentlyContinue).Sid -eq $user.SID.Value) {
                Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
            }
        }
        $profile = Get-CimInstance Win32_UserProfile -Filter "SID='$($user.SID.Value)'"
        if ($profile -and !$profile.Loaded) { Remove-CimInstance $profile }
        Remove-LocalUser -InputObject $user
    }
    return
}
$task = @($tasks)[0]
if (@($tasks).Count -ne 1 -or !$task -or $task.State -ne 'Running' -or $task.Triggers.Count -ne 1 -or !$task.Triggers[0].Enabled -or
    $task.Triggers[0].CimClass.CimClassName -ne 'MSFT_TaskBootTrigger' -or $task.Principal.LogonType -ne 'S4U' -or $task.Principal.RunLevel -ne 'Limited') {
    throw "Expected one active limited S4U boot task; count=$(@($tasks).Count) name=$($task.TaskName) state=$($task.State)"
}
$agent = Get-CimInstance Win32_Process -Filter "ProcessId=$LunaPid"
$watchers = @(Get-CimInstance Win32_Process -Filter "Name='powershell.exe'" | Where-Object { $_.CommandLine -like ('* -File "' + $config + '.watch.ps1" *') })
if ($watchers.Count -ne 1 -or !$agent) { throw "Missing active fixture processes: agent PID=$LunaPid, watchers=$($watchers.Count)" }
foreach ($p in @($agent, $watchers[0])) {
    $sid = (Invoke-CimMethod -InputObject $p -MethodName GetOwnerSid).Sid
    if ($p.SessionId -ne 0 -or $sid -ne $user.SID.Value) {
        throw "Process $($p.Name) PID=$($p.ProcessId) in session=$($p.SessionId), owner=$sid, expected session 0 and $($user.SID.Value)"
    }
    Write-Host "$($p.Name) PID=$($p.ProcessId) session=$($p.SessionId) runs under the never-interactive test account"
}
