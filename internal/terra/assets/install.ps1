param(
    [string]$Token = '',
    [string]$Terra = __MCPC_PUBLIC_URL__,
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA 'mcpc-luna\bin'),
    [string]$Config = (Join-Path $env:APPDATA 'mcpc-luna\config.json')
)
$ErrorActionPreference = 'Stop'
$Terra = $Terra.TrimEnd('/')
if (!$Terra) { throw 'Terra URL is required' }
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
$InstallDir = (Resolve-Path -LiteralPath $InstallDir).Path
$stage = Join-Path $InstallDir ('.install-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $stage | Out-Null
$download = Join-Path $stage 'mcpc-luna.exe'
$binary = Join-Path $InstallDir 'mcpc-luna.exe'
$backup = Join-Path $stage 'previous.exe'
$wasRunning = $false
$replaced = $false
try {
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
    $version = & $download version
    $versionMatch = [regex]::Match([string]$version, '^mcpc-luna (\S+)$')
    if ($LASTEXITCODE -ne 0 -or !$versionMatch.Success) { throw 'Invalid Luna binary' }
    $expectedVersion = $versionMatch.Groups[1].Value
    $state = & $download status --config $Config --json
    if ($LASTEXITCODE -ne 0) { throw 'Unable to inspect existing Luna instance' }
    $wasRunning = ($state | ConvertFrom-Json).running
    & $download stop --config $Config
    if ($LASTEXITCODE -ne 0) { throw 'Unable to stop existing Luna instance' }
    if (Test-Path -LiteralPath $binary) { Move-Item -LiteralPath $binary -Destination $backup }
    $replaced = $true
    Move-Item -LiteralPath $download -Destination $binary
    if ($Token) {
        & $binary enroll --terra $Terra --token $Token --config $Config
        if ($LASTEXITCODE -ne 0) { throw 'Luna enrollment failed' }
    }
    & $binary start --config $Config
    if ($LASTEXITCODE -ne 0) { throw 'Luna startup failed' }
    $state = & $binary status --config $Config --json
    if ($LASTEXITCODE -ne 0) { throw 'Unable to verify Luna startup' }
    $state = $state | ConvertFrom-Json
    if (!$state.running -or $state.version -ne $expectedVersion) { throw 'Luna did not report the installed version' }
    Write-Host "Luna $expectedVersion is running (pid $($state.pid))."
    Write-Host "Configuration: $Config"
    Write-Host 'Background mode does not register a service or start automatically at login.'
} catch {
    $failure = $_
    if ($replaced) {
        if (Test-Path -LiteralPath $binary) {
            & $binary stop --config $Config | Out-Null
            if ($LASTEXITCODE -ne 0) { throw "Upgrade failed and Luna could not be stopped. Previous binary retained at $backup. $failure" }
            Remove-Item -LiteralPath $binary -Force
        }
        if (Test-Path -LiteralPath $backup) {
            Move-Item -LiteralPath $backup -Destination $binary
            if ($wasRunning) { & $binary start --config $Config | Out-Null }
        }
    }
    throw $failure
} finally {
    # Keep a previous binary if rollback could not restore it.
    if (!(Test-Path -LiteralPath $backup)) { Remove-Item -LiteralPath $stage -Recurse -Force }
}
