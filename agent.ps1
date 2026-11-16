# PowerShell port of ./agent (CLI wrapper around the orchestrator container).
#
#   .\agent.bat run "<prompt>" [options]          run a task and wait for it
#   .\agent.bat chat ["<first prompt>"] [options]  interactive pi TUI in a sandbox
#       --workspace DIR     contents of DIR become the workspace (/sandbox/work);
#                           the agent's changes are synced back into DIR at the end
#       --no-sync           do not write changes back into --workspace
#       --input PATH        copy a file or dir into the workspace (repeatable, never synced back)
#       --profile NAME      harness profile (harness\<NAME>), default: default
#       --policy NAME       sandbox policy (policies\<NAME>.yaml), default: from profile
#       --provider NAME     vertex (default) | aistudio
#       --model ID          gemini-4-hydrogen | gemini-4-argon | gemini-4-carbon
#       --thinking LEVEL    off | minimal | low | medium | high
#       --repo URL          https git repo cloned into workspace/repo
#   .\agent.bat sync <task-id> <dir>         apply a task's changes to <dir> (3-way, safe)
#   .\agent.bat status <task-id>             print status.json
#   .\agent.bat config                       list profiles, policies, providers, models
#   .\agent.bat logs <task-id>               pi event stream (JSONL)
#   .\agent.bat shell                        shell in the orchestrator container
#
# Per task: results\tasks\<id>\input (before), work (after = /sandbox/work), changes.txt
# Keep this file ASCII-only: Windows PowerShell 5.1 reads BOM-less files as ANSI.

$ErrorActionPreference = 'Stop'
Set-Location -LiteralPath $PSScriptRoot

function Fail([string]$msg) { [Console]::Error.WriteLine("agent: $msg"); exit 2 }
function Note([string]$msg) { [Console]::Error.WriteLine($msg) }

function Show-Usage {
    Get-Content -LiteralPath $PSCommandPath -TotalCount 20 | Select-Object -Skip 1 |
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

function Get-TaskDir([string]$id) {
    Join-Path (Join-Path (Join-Path $PSScriptRoot 'results') 'tasks') $id
}

function Read-TaskFile([string]$id, [string]$name) {
    if (-not $id) { Fail "usage: .\agent.bat $cmd <task-id>" }
    $path = Join-Path (Get-TaskDir $id) $name
    if (-not (Test-Path -LiteralPath $path)) { Fail "no such task file: $path" }
    Get-Content -LiteralPath $path -Raw
}

function Join-Rel([string]$root, [string]$rel) {
    # changes.txt uses '/' separators; convert for the local filesystem.
    Join-Path $root ($rel -replace '/', [IO.Path]::DirectorySeparatorChar)
}

function Test-SameFile([string]$a, [string]$b) {
    if (-not (Test-Path -LiteralPath $a -PathType Leaf) -or -not (Test-Path -LiteralPath $b -PathType Leaf)) { return $false }
    return (Get-FileHash -LiteralPath $a -Algorithm SHA256).Hash -eq (Get-FileHash -LiteralPath $b -Algorithm SHA256).Hash
}

# 3-way merge using results\tasks\<id>\input as the common base:
#   agent changed a file you did not touch   -> written into <dir>
#   agent deleted a file you did not touch   -> deleted from <dir>
#   you also changed it while the agent ran  -> yours kept; agent's copy saved as <file>.agent-<id>
# Top-level names in $Skip (the --input paths) are never written into <dir>.
function Sync-Back([string]$Id, [string]$Dir, [string[]]$Skip = @()) {
    $t = Get-TaskDir $Id
    $changes = Join-Path $t 'changes.txt'
    if (-not (Test-Path -LiteralPath $changes)) { Note "agent: no changes.txt for task $Id (task failed early?)"; return }
    if (-not (Test-Path -LiteralPath $Dir -PathType Container)) { Fail "sync: '$Dir' is not a directory" }
    $ok = 0; $conf = 0; $skipped = 0
    foreach ($line in [IO.File]::ReadAllLines($changes)) {
        $parts = $line -split "`t", 2
        if ($parts.Count -ne 2 -or -not $parts[1]) { continue }
        $op = $parts[0]; $rel = $parts[1]
        if ($Skip -contains ($rel -split '/')[0]) { $skipped++; continue }
        $dst = Join-Rel $Dir $rel
        $new = Join-Rel (Join-Path $t 'work') $rel
        $base = Join-Rel (Join-Path $t 'input') $rel
        if ($op -eq 'A' -or $op -eq 'M') {
            if (-not (Test-Path -LiteralPath $dst) -or (Test-SameFile $dst $base) -or (Test-SameFile $dst $new)) {
                New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
                Copy-Item -LiteralPath $new -Destination $dst -Force
                Note "  $op $rel"; $ok++
            } else {
                Copy-Item -LiteralPath $new -Destination "$dst.agent-$Id" -Force
                Note "  ! $rel changed locally too -> kept yours, agent's copy: $rel.agent-$Id"; $conf++
            }
        } elseif ($op -eq 'D') {
            if (-not (Test-Path -LiteralPath $dst)) { continue }
            if (Test-SameFile $dst $base) { Remove-Item -LiteralPath $dst -Force; Note "  D $rel"; $ok++ }
            else { Note "  ! $rel deleted by agent but changed locally -> kept"; $conf++ }
        }
    }
    $extra = if ($skipped -gt 0) { ", $skipped --input files not synced" } else { '' }
    Note "synced into ${Dir}: $ok applied, $conf conflicts$extra"
}

$cmd = if ($args.Count -gt 0) { [string]$args[0] } else { '' }
$rest = if ($args.Count -gt 1) { @($args[1..($args.Count - 1)] | ForEach-Object { [string]$_ }) } else { @() }

switch ($cmd) {
    'status' { Read-TaskFile $rest[0] 'status.json'; exit 0 }
    'logs'   { Read-TaskFile $rest[0] 'events.jsonl'; exit 0 }
    'sync'   {
        if ($rest.Count -lt 2) { Fail 'usage: .\agent.bat sync <task-id> <dir>' }
        Sync-Back $rest[0] (Resolve-Path -LiteralPath $rest[1]).Path; exit 0
    }
    'config' { Invoke-Orchestrator @('config'); exit $LASTEXITCODE }
    'shell'  { & docker compose exec orchestrator bash; exit $LASTEXITCODE }
    'run'    { }
    'chat'   { }
    default  { Show-Usage; if ($cmd) { exit 2 } else { exit 0 } }
}

# ---------------------------------------------------------------- run / chat
$workspace = $null
$doSync = $true
$inputs = New-Object System.Collections.Generic.List[string]
$inputNames = New-Object System.Collections.Generic.List[string]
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
            $full = (Resolve-Path -LiteralPath $rest[$i]).Path
            $inputs.Add($full); $inputNames.Add((Split-Path -Leaf $full))
        }
        '--no-sync' { $doSync = $false }
        default { $pass.Add($rest[$i]) }
    }
}

$id = [guid]::NewGuid().ToString('N').Substring(0, 12)
$pass.Add('--task-id'); $pass.Add($id)
$tarPath = $null

try {
    if (-not $workspace -and $inputs.Count -eq 0) {
        Invoke-Orchestrator (@($cmd) + $pass.ToArray())
        $rc = $LASTEXITCODE
    } else {
        # Build one tar: workspace contents at the root, each --input under its basename.
        # Written into .\results\.incoming (mounted as /data in the orchestrator) and passed
        # by path: piping binary data between native commands is not byte-safe in
        # Windows PowerShell 5.1 / PowerShell < 7.4, and chat needs stdin for the terminal.
        if (-not (Get-Command tar -ErrorAction SilentlyContinue)) {
            Fail 'tar not found (Windows 10 1803+ ships C:\Windows\System32\tar.exe)'
        }
        $incoming = Join-Path (Join-Path $PSScriptRoot 'results') '.incoming'
        New-Item -ItemType Directory -Force -Path $incoming | Out-Null
        $tarPath = Join-Path $incoming "$id.tar"
        $tarArgs = @('-cf', $tarPath, '--exclude=.git', '--exclude=node_modules', '--exclude=.venv', '--exclude=__pycache__')
        if ($workspace) { $tarArgs += @('-C', $workspace, '.') }
        foreach ($p in $inputs) { $tarArgs += @('-C', (Split-Path -Parent $p), (Split-Path -Leaf $p)) }
        & tar @tarArgs
        if ($LASTEXITCODE -ne 0) { Fail "tar failed with exit code $LASTEXITCODE" }
        Invoke-Orchestrator (@($cmd) + $pass.ToArray() + @('--input-tar', "/data/.incoming/$id.tar"))
        $rc = $LASTEXITCODE
    }
} finally {
    if ($tarPath) { Remove-Item -LiteralPath $tarPath -Force -ErrorAction SilentlyContinue }
}

if ($workspace -and $doSync -and (Test-Path -LiteralPath (Join-Path (Get-TaskDir $id) 'changes.txt'))) {
    Note ''
    Sync-Back $id $workspace $inputNames.ToArray()
}
exit $rc
