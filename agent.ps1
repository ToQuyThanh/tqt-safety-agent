# PowerShell port of ./agent (CLI wrapper around the orchestrator container).
#
#   .\agent.bat run "<prompt>" [options]     run a task and wait for it
#       --workspace DIR     contents of DIR become the workspace (/sandbox/work)
#       --input PATH        copy a file or dir into the workspace (repeatable)
#       --profile NAME      harness profile (harness\<NAME>), default: default
#       --policy NAME       sandbox policy (policies\<NAME>.yaml), default: from profile
#       --provider NAME     vertex (default) | aistudio
#       --model ID          gemini-4-hydrogen | gemini-4-argon | gemini-4-carbon
#       --thinking LEVEL    off | minimal | low | medium | high
#       --repo URL          https git repo cloned into workspace/repo
#   .\agent.bat chat ["<first prompt>"] [options]  interactive pi TUI in a sandbox
#   .\agent.bat status <task-id>             print status.json
#   .\agent.bat config                       list profiles, policies, providers, models
#   .\agent.bat logs <task-id>               pi event stream (JSONL)
#   .\agent.bat shell                        shell in the orchestrator container
#
# Results: .\results\tasks\<task-id>\output\
# Keep this file ASCII-only: Windows PowerShell 5.1 reads BOM-less files as ANSI.

$ErrorActionPreference = 'Stop'
Set-Location -LiteralPath $PSScriptRoot

function Fail([string]$msg) { [Console]::Error.WriteLine("agent: $msg"); exit 2 }

function Show-Usage {
    Get-Content -LiteralPath $PSCommandPath -TotalCount 17 | Select-Object -Skip 1 |
        ForEach-Object { $_ -replace '^# ?', '' }
}

# PowerShell < 7.3 drops embedded double quotes when calling native programs.
function Protect-NativeArgs([string[]]$a) {
    if ($PSVersionTable.PSVersion -lt [version]'7.3') { return @($a | ForEach-Object { $_ -replace '"', '\"' }) }
    return $a
}

# Output flows straight to the caller; read $LASTEXITCODE afterwards.
function Invoke-Orchestrator([string[]]$OrchArgs) {
    # chat needs a TTY: no -T for it.
    $tflag = if ($OrchArgs[0] -eq 'chat') { @() } else { @('-T') }
    $full = @('compose', 'exec') + $tflag + @('orchestrator', 'python', '/app/orchestrator.py') + (Protect-NativeArgs $OrchArgs)
    & docker @full
}

function Read-TaskFile([string]$id, [string]$name) {
    if (-not $id) { Fail "usage: .\agent.bat $cmd <task-id>" }
    $path = Join-Path (Join-Path (Join-Path $PSScriptRoot 'results') (Join-Path 'tasks' $id)) $name
    if (-not (Test-Path -LiteralPath $path)) { Fail "no such task file: $path" }
    Get-Content -LiteralPath $path -Raw
}

$cmd = if ($args.Count -gt 0) { [string]$args[0] } else { '' }
$rest = if ($args.Count -gt 1) { @($args[1..($args.Count - 1)] | ForEach-Object { [string]$_ }) } else { @() }

switch ($cmd) {
    'status' { Read-TaskFile $rest[0] 'status.json'; exit 0 }
    'logs'   { Read-TaskFile $rest[0] 'events.jsonl'; exit 0 }
    'config' { Invoke-Orchestrator @('config'); exit $LASTEXITCODE }
    'shell'  { & docker compose exec orchestrator bash; exit $LASTEXITCODE }
    'run'    { }
    'chat'   { }
    default  { Show-Usage; if ($cmd) { exit 2 } else { exit 0 } }
}

# ---------------------------------------------------------------- run
$workspace = $null
$inputs = New-Object System.Collections.Generic.List[string]
$pass = New-Object System.Collections.Generic.List[string]
for ($i = 0; $i -lt $rest.Count; $i++) {
    switch ($rest[$i]) {
        '--workspace' {
            $i++
            if ($i -ge $rest.Count -or -not (Test-Path -LiteralPath $rest[$i] -PathType Container)) {
                Fail '--workspace needs an existing directory'
            }
            $workspace = (Resolve-Path -LiteralPath $rest[$i]).Path
        }
        '--input' {
            $i++
            if ($i -ge $rest.Count -or -not (Test-Path -LiteralPath $rest[$i])) {
                Fail "--input: '$(if ($i -lt $rest.Count) { $rest[$i] })' does not exist"
            }
            $inputs.Add((Resolve-Path -LiteralPath $rest[$i]).Path)
        }
        default { $pass.Add($rest[$i]) }
    }
}

if (-not $workspace -and $inputs.Count -eq 0) {
    Invoke-Orchestrator (@($cmd) + $pass.ToArray())
    exit $LASTEXITCODE
}

# Build one tar: workspace contents at the root, each --input under its basename.
# It is written into .\results\.incoming (mounted as /data in the orchestrator) and
# passed by path: piping binary data between native commands is not byte-safe in
# Windows PowerShell 5.1 / PowerShell < 7.4.
if (-not (Get-Command tar -ErrorAction SilentlyContinue)) {
    Fail 'tar not found (Windows 10 1803+ ships C:\Windows\System32\tar.exe)'
}
$incoming = Join-Path (Join-Path $PSScriptRoot 'results') '.incoming'
New-Item -ItemType Directory -Force -Path $incoming | Out-Null
$tarName = "$([guid]::NewGuid().ToString('N')).tar"
$tarPath = Join-Path $incoming $tarName

$tarArgs = @('-cf', $tarPath, '--exclude=.git', '--exclude=node_modules', '--exclude=.venv', '--exclude=__pycache__')
if ($workspace) { $tarArgs += @('-C', $workspace, '.') }
foreach ($p in $inputs) {
    $tarArgs += @('-C', (Split-Path -Parent $p), (Split-Path -Leaf $p))
}

try {
    & tar @tarArgs
    if ($LASTEXITCODE -ne 0) { Fail "tar failed with exit code $LASTEXITCODE" }
    Invoke-Orchestrator (@($cmd) + $pass.ToArray() + @('--input-tar', "/data/.incoming/$tarName"))
    $rc = $LASTEXITCODE
} finally {
    Remove-Item -LiteralPath $tarPath -Force -ErrorAction SilentlyContinue
}
exit $rc
