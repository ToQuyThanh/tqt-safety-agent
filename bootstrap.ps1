# One-time (idempotent) setup for Windows + Docker Desktop (WSL2 backend).
# PowerShell port of bootstrap.sh. Works on Windows PowerShell 5.1 and PowerShell 7+.
#
#   .\bootstrap.bat            (from cmd / Explorer: bypasses execution policy)
#   .\bootstrap.ps1            (from PowerShell, if scripts are allowed)
#
# Keep this file ASCII-only: Windows PowerShell 5.1 reads BOM-less files as ANSI.

$ErrorActionPreference = 'Stop'
Set-Location -LiteralPath $PSScriptRoot

$Utf8NoBom = New-Object System.Text.UTF8Encoding $false
$SupervisorImage = 'ghcr.io/nvidia/openshell/supervisor:0.1.8'
$GoImage = 'golang:1.27.4-bookworm'

function Say([string]$msg) { Write-Host ''; Write-Host "==> $msg" -ForegroundColor Cyan }
function Fail([string]$msg) { Write-Host "ERROR: $msg" -ForegroundColor Red; exit 1 }

# Native commands do not throw on non-zero exit in PS 5.1; check explicitly.
function Invoke-Native {
    param([Parameter(Mandatory)][string]$Exe, [string[]]$ArgList = @(), [switch]$Quiet)
    if ($Quiet) { & $Exe @ArgList *> $null } else { & $Exe @ArgList }
    if ($LASTEXITCODE -ne 0) { Fail "'$Exe $($ArgList -join ' ')' exited with code $LASTEXITCODE" }
}

# .env helpers: compose expects plain KEY=VALUE, UTF-8 without BOM, LF line endings.
function Read-DotEnv {
    $map = @{}
    foreach ($line in [IO.File]::ReadAllLines((Join-Path $PSScriptRoot '.env'))) {
        if ($line -match '^\s*([A-Za-z_][A-Za-z0-9_]*)=(.*)$') { $map[$Matches[1]] = $Matches[2].Trim() }
    }
    return $map
}

function Set-DotEnv([string]$Key, [string]$Value) {
    $path = Join-Path $PSScriptRoot '.env'
    $lines = [System.Collections.Generic.List[string]]::new()
    $found = $false
    foreach ($line in [IO.File]::ReadAllLines($path)) {
        if ($line -match "^$([regex]::Escape($Key))=") { $lines.Add("$Key=$Value"); $found = $true }
        else { $lines.Add($line) }
    }
    if (-not $found) { $lines.Add("$Key=$Value") }
    [IO.File]::WriteAllText($path, (($lines -join "`n") + "`n"), $Utf8NoBom)
}

# ---------------------------------------------------------------- .env
if (-not (Test-Path -LiteralPath '.env')) {
    $example = [IO.File]::ReadAllText((Join-Path $PSScriptRoot '.env.example')) -replace "`r`n", "`n"
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot '.env'), $example, $Utf8NoBom)
    Write-Host 'Created .env - fill GOOGLE_CLOUD_API_KEY (Vertex) or GEMINI_API_KEY (notepad .env), then rerun bootstrap.bat.'
    exit 1
}
# Normalise an .env edited in Notepad (CRLF / BOM) so compose parses it cleanly.
$raw = [IO.File]::ReadAllText((Join-Path $PSScriptRoot '.env'))
$clean = $raw.TrimStart([char]0xFEFF) -replace "`r`n", "`n"
if ($clean -ne $raw) { [IO.File]::WriteAllText((Join-Path $PSScriptRoot '.env'), $clean, $Utf8NoBom) }

$envMap = Read-DotEnv
if (-not ($envMap['GOOGLE_CLOUD_API_KEY'] -or $envMap['GEMINI_API_KEY'])) {
    Fail 'No LLM key in .env: set GOOGLE_CLOUD_API_KEY (Vertex, default) or GEMINI_API_KEY'
}
$gatewayPort = if ($envMap['GATEWAY_PORT']) { $envMap['GATEWAY_PORT'] } else { '8080' }

# ---------------------------------------------------------------- checks
Say 'Host checks'
if (-not (Get-Command docker -ErrorAction SilentlyContinue)) { Fail 'docker not found. Install/start Docker Desktop first.' }
& docker info --format '{{.ServerVersion}}' *> $null
if ($LASTEXITCODE -ne 0) { Fail 'Docker engine is not reachable. Start Docker Desktop and wait until it is running.' }
$serverOs = (& docker version --format '{{.Server.Os}}').Trim()
if ($serverOs -ne 'linux') { Fail "Docker is in '$serverOs' containers mode. Right-click Docker Desktop tray icon > Switch to Linux containers." }
Write-Host "Docker $((& docker version --format '{{.Server.Version}}').Trim()) ($serverOs)"
Write-Host "Engine kernel: $((& docker info --format '{{.KernelVersion}}').Trim()) (Landlock needs >= 5.13)"

# ---------------------------------------------------------------- host values
Say 'Writing host-specific values to .env'
# Read docker.sock owner/mode as containers see it (it lives in the Docker Desktop VM).
$sock = (& docker run --rm -v /var/run/docker.sock:/var/run/docker.sock busybox:1.37 stat -c '%g %a' /var/run/docker.sock)
if ($LASTEXITCODE -ne 0 -or -not $sock) { Fail 'Could not inspect /var/run/docker.sock from a container.' }
$sockGid, $sockMode = ($sock.Trim() -split '\s+')
Write-Host "docker.sock inside containers: gid=$sockGid mode=$sockMode"
Set-DotEnv 'DOCKER_GID' $sockGid
# Gateway runs as uid 1000 + DOCKER_GID; if that group cannot write the socket,
# run it as root inside its container (it already controls Docker).
$groupDigit = [int]::Parse($sockMode.Substring($sockMode.Length - 2, 1))
Set-DotEnv 'GATEWAY_UID' $(if ($groupDigit -band 2) { '1000' } else { '0' })
# Windows has no uid/gid; bind mounts from Windows ignore ownership anyway.
Set-DotEnv 'HOST_UID' '1000'
Set-DotEnv 'HOST_GID' '1000'
New-Item -ItemType Directory -Force -Path 'results' | Out-Null

Say "Rendering gateway/gateway.toml (port $gatewayPort)"
$tmpl = [IO.File]::ReadAllText((Join-Path (Join-Path $PSScriptRoot 'gateway') 'gateway.toml.tmpl')) -replace "`r`n", "`n"
[IO.File]::WriteAllText((Join-Path (Join-Path $PSScriptRoot 'gateway') 'gateway.toml'), ($tmpl -replace '__GATEWAY_PORT__', $gatewayPort), $Utf8NoBom)

# ---------------------------------------------------------------- build + start
Say 'Pulling OpenShell images'
Invoke-Native docker @('pull', '-q', $SupervisorImage)

Say 'Building images (orchestrator + sandbox)'
Invoke-Native docker @('compose', '--profile', 'build', 'build')

# The agent CLI (bin\tqt-agent.exe): a local Go toolchain when there is one, else the pinned
# golang image (cross-compiled for Windows).
Say 'Building the agent CLI (bin\tqt-agent.exe)'
$goArch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
New-Item -ItemType Directory -Force -Path 'bin' | Out-Null
if (Get-Command go -ErrorAction SilentlyContinue) {
    $env:CGO_ENABLED = '0'
    Invoke-Native go @('build', '-trimpath', '-o', 'bin\tqt-agent.exe', './cmd/agent')
} else {
    Invoke-Native docker @('run', '--rm', '-v', "${PSScriptRoot}:/src", '-w', '/src', '-e', 'HOME=/tmp',
        '-e', 'GOCACHE=/src/.cache/go/build', '-e', 'GOMODCACHE=/src/.cache/go/mod', '-e', 'CGO_ENABLED=0',
        '-e', 'GOOS=windows', '-e', "GOARCH=$goArch", $GoImage, 'go', 'build', '-trimpath', '-o', 'bin/tqt-agent.exe', './cmd/agent')
}
# Earlier bootstraps built bin\agent.exe: on PATH it would clash with other `agent` CLIs.
Remove-Item -LiteralPath (Join-Path $PSScriptRoot 'bin\agent.exe') -Force -ErrorAction SilentlyContinue

Say 'Starting gateway + orchestrator'
Invoke-Native docker @('compose', 'up', '-d', 'gateway', 'orchestrator')

Say 'Waiting for gateway'
$ready = $false
for ($i = 0; $i -lt 30; $i++) {
    & docker compose exec -T orchestrator sh -c 'openshell gateway add http://gateway:8080 --local --name compose >/dev/null 2>&1; openshell gateway select compose >/dev/null 2>&1; openshell status' *> $null
    if ($LASTEXITCODE -eq 0) { $ready = $true; break }
    Start-Sleep -Seconds 2
}
if (-not $ready) { Fail 'Gateway did not become ready. Check: docker compose logs gateway --tail 50' }

$defaultProvider = if ($envMap['DEFAULT_PROVIDER']) { $envMap['DEFAULT_PROVIDER'] } else { 'vertex' }
Say "Registering LLM providers (default: $defaultProvider)"
Invoke-Native docker @('compose', 'exec', '-T', 'orchestrator', 'orchestrator', 'setup')

# ---------------------------------------------------------------- verify keys
$models = 'gemini-4-hydrogen', 'gemini-4-argon', 'gemini-4-carbon'
if ($envMap['GOOGLE_CLOUD_API_KEY']) {
    Say 'Verifying Gemini 4 model IDs on Vertex AI (express mode)'
    # Express mode has no model list for API keys; countTokens is free and 404s on unknown IDs.
    $body = '{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}'
    # Same URL as pi uses: locations/global when GOOGLE_CLOUD_PROJECT is set.
    $vbase = 'https://aiplatform.googleapis.com/v1'
    if ($envMap['GOOGLE_CLOUD_PROJECT']) { $vbase += "/projects/$($envMap['GOOGLE_CLOUD_PROJECT'])/locations/global" }
    foreach ($m in $models) {
        try {
            Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Method Post -Body $body `
                -ContentType 'application/json' `
                -Uri "$vbase/publishers/google/models/${m}:countTokens" `
                -Headers @{ 'x-goog-api-key' = $envMap['GOOGLE_CLOUD_API_KEY'] } | Out-Null
            Write-Host "  OK   $m" -ForegroundColor Green
        } catch {
            $code = if ($_.Exception.Response) { [int]$_.Exception.Response.StatusCode } else { 'n/a' }
            if ($code -eq 401 -or $code -eq 403) {
                Fail "Vertex AI returned HTTP $code - check GOOGLE_CLOUD_API_KEY (and that the Vertex AI API is enabled)"
            }
            Write-Host "  MISS $m (HTTP $code)" -ForegroundColor Yellow
        }
    }
}
if ($envMap['GEMINI_API_KEY']) {
    Say 'Verifying Gemini 4 model IDs on AI Studio'
    try {
        $resp = Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 `
            -Uri 'https://generativelanguage.googleapis.com/v1beta/models?pageSize=1000' `
            -Headers @{ 'x-goog-api-key' = $envMap['GEMINI_API_KEY'] }
    } catch {
        $code = if ($_.Exception.Response) { [int]$_.Exception.Response.StatusCode } else { 'n/a' }
        Fail "Gemini API returned HTTP $code - check GEMINI_API_KEY in .env, then rerun bootstrap.bat"
    }
    foreach ($m in $models) {
        if ($resp.Content -match "`"models/$m`"") { Write-Host "  OK   $m" -ForegroundColor Green }
        else { Write-Host "  MISS $m (not listed for this key)" -ForegroundColor Yellow }
    }
}
if ($envMap['DEEPSEEK_API_KEY']) {
    Say 'Verifying DeepSeek key (scout subagent, --provider deepseek)'
    try {
        Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri 'https://api.deepseek.com/models' `
            -Headers @{ 'Authorization' = "Bearer $($envMap['DEEPSEEK_API_KEY'])" } | Out-Null
        Write-Host '  OK   api.deepseek.com (scout subagent uses deepseek/deepseek-flash)' -ForegroundColor Green
    } catch {
        $code = if ($_.Exception.Response) { [int]$_.Exception.Response.StatusCode } else { 'n/a' }
        if ($code -eq 401 -or $code -eq 403) { Fail "DeepSeek returned HTTP $code - check DEEPSEEK_API_KEY in .env" }
        Write-Host "  WARN DeepSeek returned HTTP $code" -ForegroundColor Yellow
    }
} else {
    Write-Host '  (no DEEPSEEK_API_KEY: the scout subagent falls back to the task model)'
}

# The `tqt-agent` command on PATH (never clashes with other `agent` CLIs): <repo>\bin
# (bin\tqt-agent.exe finds the repo next to itself),
# so it runs from any folder and relative --workspace / --input paths are the current
# folder's. User PATH only (no admin); AGENT_INSTALL=0 skips.
$cmd = '.\agent.bat'
if ($env:AGENT_INSTALL -ne '0') {
    $binDir = Join-Path $PSScriptRoot 'bin'
    Say "Installing the tqt-agent command ($binDir on your user PATH)"
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $parts = @($userPath -split ';' | Where-Object { $_ })
    if ($parts -notcontains $binDir) {
        [Environment]::SetEnvironmentVariable('Path', (($parts + $binDir) -join ';'), 'User')
        Write-Host "  added $binDir to the user PATH (new terminals see it)"
    } else {
        Write-Host "  $binDir is already on the user PATH"
    }
    if (($env:Path -split ';') -notcontains $binDir) { $env:Path = "$env:Path;$binDir" }
    $other = Get-Command tqt-agent -All -ErrorAction SilentlyContinue | Where-Object { $_.Source -and -not $_.Source.StartsWith($binDir) } | Select-Object -First 1
    if ($other) { Write-Host "  warning: another 'tqt-agent' is on PATH ($($other.Source)); it may win over bin\tqt-agent.exe" -ForegroundColor Yellow }
    else { $cmd = 'tqt-agent' }
}

Say 'Done. From any project folder (open a new terminal first), try:'
Write-Host "  $cmd run `"Create hello.py that prints hi, then run it`""
Write-Host "  cd C:\code\myapp; $cmd run `"Run the tests and fix failures`" --workspace ."

Write-Host "  or the HTTP API on http://127.0.0.1:$(if ($envMap['API_PORT']) { $envMap['API_PORT'] } else { '3000' })  (see docs/files.md)"
