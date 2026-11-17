# PowerShell port of ./agent (CLI wrapper around the orchestrator container).
#
#   .\agent.bat run "<prompt>" [options]          run a task and wait for it
#   .\agent.bat chat ["<first prompt>"] [options]  interactive pi TUI in a sandbox
#       --workspace DIR     contents of DIR become the workspace (/sandbox/work);
#                           the agent's changes are synced back into DIR at the end
#       --no-sync           do not write changes back into --workspace
#       --all-files         upload the whole --workspace; default for a git repo is
#                           only files git does not ignore (tracked + untracked)
#       --input PATH        copy a file or dir into the workspace (repeatable, never synced back;
#                           its name must not exist at the top level of --workspace)
#       --profile NAME      harness profile (harness\<NAME>), default: default
#       --policy NAME       sandbox policy (policies\<NAME>.yaml), default: from profile
#       --provider NAME     vertex (default) | aistudio | deepseek
#       --model ID          gemini-4-hydrogen | gemini-4-argon | gemini-4-carbon
#                           (deepseek: deepseek-flash | deepseek-v4-pro)
#       --thinking LEVEL    off | minimal | low | medium | high
#       --repo URL          https git repo cloned into workspace/repo
#   .\agent.bat review <task-id> [options]   re-validate a finished task in a new sandbox
#   .\agent.bat artifacts <task-id>          list working notes + subagent runs of a task
#   .\agent.bat sync <task-id> <dir>         apply a task's changes to <dir> (3-way, safe);
#                                            AGENT_RESULTS_DIR overrides the results dir
#   .\agent.bat status <task-id>             print status.json
#   .\agent.bat config                       list profiles, policies, providers, models
#   .\agent.bat logs <task-id>               pi event stream (JSONL)
#   .\agent.bat shell                        shell in the orchestrator container
#
# Per task: results\tasks\<id>\input (before), work (after = /sandbox/work), changes.txt,
#   changes.patch, artifacts\ (notes, subagents\), session\ (pi session JSONL)
#
# Exit codes (run, chat, sync): the task's exit code when it is non-zero (1 = task failed);
#   otherwise 0 = done and synced cleanly, 3 = synced with conflicts (<file>.agent-<id>
#   copies written), 4 = sync failures (refused changes.txt rows, failed copy/delete,
#   missing changes.txt). 2 = usage error.
# Keep this file ASCII-only: Windows PowerShell 5.1 reads BOM-less files as ANSI.

$ErrorActionPreference = 'Stop'
Set-Location -LiteralPath $PSScriptRoot

function Fail([string]$msg) { [Console]::Error.WriteLine("agent: $msg"); exit 2 }
function Note([string]$msg) { [Console]::Error.WriteLine($msg) }

function Show-Usage {
    Get-Content -LiteralPath $PSCommandPath | Select-Object -Skip 1 |
        ForEach-Object -Begin { $on = $true } -Process {
            if ($on -and $_ -match '^#') { $_ -replace '^# ?', '' } else { $on = $false }
        } | Where-Object { $_ -notmatch '^Keep this file ASCII-only' }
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
    if ((Get-Item -LiteralPath $a -Force).Length -ne (Get-Item -LiteralPath $b -Force).Length) { return $false }
    return (Get-FileHash -LiteralPath $a -Algorithm SHA256).Hash -eq (Get-FileHash -LiteralPath $b -Algorithm SHA256).Hash
}

# Conflict copies written by Sync-Back: <file>.agent-<12 hex task id>. Never uploaded again.
$AgentCopyRegex = '\.agent-[0-9a-f]{12}$'
$OnWindows = [IO.Path]::DirectorySeparatorChar -eq '\'

# Attributes of a path without following a final symlink/junction; $null when absent.
function Get-Attr([string]$p) {
    try { return [IO.File]::GetAttributes($p) } catch { return $null }
}
function Test-Reparse($attr) { return ($null -ne $attr) -and (($attr -band [IO.FileAttributes]::ReparsePoint) -ne 0) }
function Test-IsDir($attr) { return ($null -ne $attr) -and (($attr -band [IO.FileAttributes]::Directory) -ne 0) }
# A regular file (not a directory, not a symlink/junction)?
function Test-RegularFile([string]$p) {
    $a = Get-Attr $p
    return ($null -ne $a) -and -not (Test-Reparse $a) -and -not (Test-IsDir $a)
}

# changes.txt contract: relative posix path, no '' / . / .. component, no TAB/CR/LF.
# On Windows also no '\' or ':' and no component made of / ending in dots or spaces,
# since Win32 would reinterpret them. Returns the reason, or $null when fine.
function Get-BadPathReason([string]$rel) {
    if (-not $rel) { return 'empty path' }
    if ($rel.StartsWith('/')) { return 'absolute path' }
    if ($rel.IndexOfAny([char[]]@("`t", "`r", "`n")) -ge 0) { return 'control character in path' }
    if ($OnWindows -and $rel.IndexOfAny([char[]]@('\', ':')) -ge 0) { return "'\' or ':' in path" }
    foreach ($c in $rel.Split('/')) {
        if ($c -eq '' -or $c -eq '.' -or $c -eq '..') { return "bad path component '$c'" }
        if ($OnWindows -and ($c.EndsWith('.') -or $c.EndsWith(' '))) { return "component '$c' ends in a dot or space" }
    }
    return $null
}

# 0 = every parent dir of <root>/<rel> below root is a real dir (or absent),
# 1 = one is a symlink/junction, 2 = one is not a directory.
function Get-ParentState([string]$root, [string]$rel) {
    $parts = $rel.Split('/'); $cur = $root
    for ($k = 0; $k -lt $parts.Count - 1; $k++) {
        $cur = Join-Path $cur $parts[$k]
        $a = Get-Attr $cur
        if ($null -eq $a) { return 0 }
        if (Test-Reparse $a) { return 1 }
        if (-not (Test-IsDir $a)) { return 2 }
    }
    return 0
}

# Copy a regular file; never writes through a symlink at $dst. Returns $true on success.
function Copy-Safe([string]$src, [string]$dst) {
    try {
        $a = Get-Attr $dst
        if (Test-Reparse $a) {
            if (Test-IsDir $a) { [IO.Directory]::Delete($dst, $false) } else { [IO.File]::Delete($dst) }
        } elseif (Test-IsDir $a) { return $false }
        [IO.File]::Copy($src, $dst, $true)
        return $true
    } catch { Note "  !! $($_.Exception.Message)"; return $false }
}

# 3-way merge using <results>\tasks\<id>\input as the common base:
#   agent changed a file you did not touch   -> written into <dir>
#   agent deleted a file you did not touch   -> deleted from <dir> (emptied dirs the agent
#                                               removed are removed too)
#   you also changed it while the agent ran  -> yours kept; agent's copy saved as <file>.agent-<id>
#   you deleted a file the agent modified    -> not recreated; agent's copy as <file>.agent-<id>
# Top-level names in $Skip (the --input paths) are never written into <dir>.
# changes.txt is not trusted: rows that break the contract or do not match input\ and
# work\ are refused, and nothing is written or deleted outside <dir> or through a link.
# Returns 0 = clean, 3 = conflicts, 4 = failures. Same semantics as sync_back in ./agent.
function Sync-Back([string]$Id, [string]$Dir, [string[]]$Skip = @(), [string]$ResultsDir = '') {
    if ($Id -cnotmatch '^[A-Za-z0-9_-]+$') { Note "agent: sync: bad task id '$Id'"; return 4 }
    # .NET resolves relative paths against the process cwd, not the PowerShell location.
    if ($ResultsDir) { $ResultsDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($ResultsDir) }
    $t = if ($ResultsDir) { Join-Path (Join-Path $ResultsDir 'tasks') $Id } else { Get-TaskDir $Id }
    $changes = Join-Path $t 'changes.txt'
    if (-not (Test-Path -LiteralPath $changes -PathType Leaf)) {
        Note "agent: no changes.txt for task $Id (task failed early?), nothing synced"; return 4
    }
    if (-not (Test-Path -LiteralPath $Dir -PathType Container)) { Note "agent: sync: '$Dir' is not a directory"; return 4 }
    $work = Join-Path $t 'work'; $input0 = Join-Path $t 'input'
    $dirFull = [IO.Path]::GetFullPath($Dir).TrimEnd([IO.Path]::DirectorySeparatorChar) + [IO.Path]::DirectorySeparatorChar
    $script:sbOk = 0; $script:sbConf = 0; $script:sbFail = 0; $skipped = 0
    function SbFail([string]$m) { Note "  !! $m"; $script:sbFail++ }
    function SbConf([string]$m) { Note "  ! $m"; $script:sbConf++ }

    # Pass 0: parse + validate. Split on LF only (ReadAllLines would also split on CR).
    $dels = New-Object System.Collections.Generic.List[string]
    $puts = New-Object System.Collections.Generic.List[string[]]
    $text = [IO.File]::ReadAllText($changes, (New-Object Text.UTF8Encoding $false))
    if ($text.EndsWith("`n")) { $text = $text.Substring(0, $text.Length - 1) }
    $lines = if ($text) { $text.Split("`n") } else { @() }
    $row = 0
    foreach ($line in $lines) {
        $row++
        $tab = $line.IndexOf("`t")
        if ($tab -lt 0) { SbFail "changes.txt row $row refused: no TAB"; continue }
        $op = $line.Substring(0, $tab); $rel = $line.Substring($tab + 1)
        if ($op -cne 'A' -and $op -cne 'M' -and $op -cne 'D') { SbFail "changes.txt row $row refused: bad op '$op'"; continue }
        $why = Get-BadPathReason $rel
        if ($why) { SbFail "changes.txt row $row refused: $why"; continue }
        if (-not ([IO.Path]::GetFullPath((Join-Rel $Dir $rel))).StartsWith($dirFull)) {
            SbFail "changes.txt row $row refused: resolves outside $Dir"; continue
        }
        if ($Skip -ccontains $rel.Split('/')[0]) { $skipped++; continue }
        if ($op -ceq 'D') { $dels.Add($rel) } else { $puts.Add([string[]]@($op, $rel)) }
    }

    # Pass 1: deletions (first, so dir <-> file type swaps work).
    foreach ($rel in $dels) {
        $dst = Join-Rel $Dir $rel; $new = Join-Rel $work $rel; $base = Join-Rel $input0 $rel
        if ((Get-ParentState $input0 $rel) -ne 0 -or -not (Test-RegularFile $base)) { SbFail "D $rel refused: not a file in input/"; continue }
        if (Test-RegularFile $new) { SbFail "D $rel refused: still a file in work/"; continue }
        $ps = Get-ParentState $Dir $rel
        if ($ps -eq 1) { SbFail "D $rel refused: a parent directory is a symlink"; continue }
        if ($ps -eq 2) { continue }
        $a = Get-Attr $dst
        if ($null -eq $a) { continue }
        if (Test-Reparse $a) { SbConf "$rel deleted by agent but is a symlink locally -> kept"; continue }
        if (Test-IsDir $a) { SbConf "$rel deleted by agent but is a directory locally -> kept"; continue }
        if (-not (Test-SameFile $dst $base)) { SbConf "$rel deleted by agent but changed locally -> kept"; continue }
        try { [IO.File]::Delete($dst) } catch { SbFail "D ${rel}: $($_.Exception.Message)"; continue }
        Note "  D $rel"; $script:sbOk++
        # Remove parent dirs the agent removed too, if they are now empty locally.
        $q = $rel
        while ($q.Contains('/')) {
            $q = $q.Substring(0, $q.LastIndexOf('/'))
            if (Test-Path -LiteralPath (Join-Rel $work $q) -PathType Container) { break }
            $d = Join-Rel $Dir $q; $da = Get-Attr $d
            if (-not (Test-IsDir $da) -or (Test-Reparse $da)) { break }
            if (@([IO.Directory]::EnumerateFileSystemEntries($d)).Count -gt 0) { break }
            try { [IO.Directory]::Delete($d, $false) } catch { break }
        }
    }

    # Pass 2: additions and modifications.
    foreach ($pr in $puts) {
        $op = $pr[0]; $rel = $pr[1]
        $dst = Join-Rel $Dir $rel; $new = Join-Rel $work $rel; $base = Join-Rel $input0 $rel
        $copy = "$dst.agent-$Id"
        if ((Get-ParentState $work $rel) -ne 0 -or -not (Test-RegularFile $new)) { SbFail "$op $rel refused: not a file in work/"; continue }
        if ($op -ceq 'M') {
            if ((Get-ParentState $input0 $rel) -ne 0 -or -not (Test-RegularFile $base)) { SbFail "M $rel refused: not a file in input/"; continue }
        } elseif (Test-RegularFile $base) { SbFail "A $rel refused: already a file in input/"; continue }
        $ps = Get-ParentState $Dir $rel
        if ($ps -eq 1) { SbFail "$op $rel refused: a parent directory is a symlink"; continue }
        if ($ps -eq 2) { SbConf "${rel}: a parent is a file locally -> agent's copy left in $new"; continue }
        $par = Split-Path -Parent $dst
        $a = Get-Attr $dst
        if ($null -eq $a) {
            if ($op -ceq 'M') {  # you deleted it locally: do not resurrect
                if ((Test-Path -LiteralPath $par -PathType Container) -and (Copy-Safe $new $copy)) {
                    SbConf "$rel deleted locally but modified by agent -> not recreated, agent's copy: $rel.agent-$Id"
                } else { SbConf "$rel deleted locally but modified by agent -> not recreated, agent's copy left in $new" }
                continue
            }
            try {
                [void][IO.Directory]::CreateDirectory($par)
                [IO.File]::Copy($new, $dst, $false)
                Note "  $op $rel"; $script:sbOk++
            } catch { SbFail "$op ${rel}: $($_.Exception.Message)" }
        } elseif (-not (Test-Reparse $a) -and -not (Test-IsDir $a) -and ((($op -ceq 'M') -and (Test-SameFile $dst $base)) -or (Test-SameFile $dst $new))) {
            try { [IO.File]::Copy($new, $dst, $true); Note "  $op $rel"; $script:sbOk++ }
            catch { SbFail "$op ${rel}: $($_.Exception.Message)" }
        } elseif (Copy-Safe $new $copy) {
            SbConf "$rel changed locally too -> kept yours, agent's copy: $rel.agent-$Id"
        } else { SbFail "$op ${rel}: changed locally too, and writing $rel.agent-$Id failed" }
    }

    $extra = if ($skipped -gt 0) { ", $skipped --input files not synced" } else { '' }
    Note "synced into ${Dir}: $($script:sbOk) applied, $($script:sbConf) conflicts, $($script:sbFail) failed$extra"
    if ($script:sbFail -gt 0) { return 4 }
    if ($script:sbConf -gt 0) { return 3 }
    return 0
}

$cmd = if ($args.Count -gt 0) { [string]$args[0] } else { '' }
$rest = if ($args.Count -gt 1) { @($args[1..($args.Count - 1)] | ForEach-Object { [string]$_ }) } else { @() }

switch ($cmd) {
    'status' { Read-TaskFile $rest[0] 'status.json'; exit 0 }
    'logs'   { Read-TaskFile $rest[0] 'events.jsonl'; exit 0 }
    'sync'   {
        if ($rest.Count -lt 2) { Fail 'usage: .\agent.bat sync <task-id> <dir>' }
        $src = Sync-Back $rest[0] (Resolve-Path -LiteralPath $rest[1]).Path @() $env:AGENT_RESULTS_DIR
        exit $src
    }
    'config' { Invoke-Orchestrator @('config'); exit $LASTEXITCODE }
    'review' {
        if ($rest.Count -lt 1) { Fail 'usage: .\agent.bat review <task-id> [--policy P] [--model M] ...' }
        $rid = [guid]::NewGuid().ToString('N').Substring(0, 12)
        Invoke-Orchestrator (@('review') + $rest + @('--task-id', $rid))
        $rrc = $LASTEXITCODE
        $report = Join-Path (Join-Path (Get-TaskDir $rid) 'artifacts') 'REVIEW.md'
        if (Test-Path -LiteralPath $report) { Note "report: $report" }
        exit $rrc
    }
    'artifacts' {
        $adir = if ($rest.Count -gt 0) { Join-Path (Get-TaskDir $rest[0]) 'artifacts' } else { $null }
        if (-not $adir -or -not (Test-Path -LiteralPath $adir -PathType Container)) {
            Fail 'usage: .\agent.bat artifacts <task-id> (no artifacts for that task)'
        }
        Get-ChildItem -LiteralPath $adir -Recurse -File | Where-Object { $_.Extension -ne '.json' } |
            ForEach-Object { $_.FullName.Substring($adir.Length + 1) } | Sort-Object
        exit 0
    }
    'shell'  { & docker compose exec orchestrator bash; exit $LASTEXITCODE }
    'run'    { }
    'chat'   { }
    default  { Show-Usage; if ($cmd) { exit 2 } else { exit 0 } }
}

# ---------------------------------------------------------------- run / chat
$workspace = $null
$doSync = $true
$allFiles = $false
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
        '--all-files' { $allFiles = $true }
        default { $pass.Add($rest[$i]) }
    }
}

# An --input lands at the workspace top level under its basename and is never synced
# back, so a clash would hide the agent's edits to that workspace entry: refuse it.
for ($k = 0; $k -lt $inputNames.Count; $k++) {
    $n = $inputNames[$k]
    if ($workspace -and ($null -ne (Get-Attr (Join-Path $workspace $n)))) {
        Fail "--input '$n' clashes with '$(Join-Path $workspace $n)' (top level of --workspace); rename or move the input"
    }
    for ($j = 0; $j -lt $k; $j++) {
        if ($inputNames[$j] -eq $n) { Fail "two --input paths share the name '$n'" }
    }
}

$id = [guid]::NewGuid().ToString('N').Substring(0, 12)
$pass.Add('--task-id'); $pass.Add($id)
$tarPath = $null
$listPath = $null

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
        # <file>.agent-<id> conflict copies from earlier syncs stay home too.
        $tarArgs = @('-cf', $tarPath, '--exclude=.git', '--exclude=node_modules', '--exclude=.venv', '--exclude=__pycache__',
                     ('--exclude=*.agent-' + ('[0-9a-f]' * 12)))
        # In a git work tree only non-ignored files go (build output, caches stay home).
        $listed = @()
        if ($workspace -and -not $allFiles -and (Get-Command git -ErrorAction SilentlyContinue)) {
            $inside = & git -C $workspace rev-parse --is-inside-work-tree 2>$null
            if ($LASTEXITCODE -eq 0 -and $inside -eq 'true') {
                $listed = @(& git -C $workspace -c core.quotepath=off ls-files -co --exclude-standard |
                    Where-Object { $_ -and ($_ -cnotmatch $AgentCopyRegex) -and (Test-Path -LiteralPath (Join-Rel $workspace $_)) })
            }
        }
        if ($listed.Count -gt 0) {
            Note "workspace is in a git repo: uploading $($listed.Count) non-ignored files (--all-files for everything)"
            $listPath = Join-Path $incoming "$id.list"
            [IO.File]::WriteAllLines($listPath, [string[]]$listed, (New-Object Text.UTF8Encoding $false))
            $tarArgs += @('-C', $workspace, '-T', $listPath)
        } elseif ($workspace) { $tarArgs += @('-C', $workspace, '.') }
        foreach ($p in $inputs) { $tarArgs += @('-C', (Split-Path -Parent $p), (Split-Path -Leaf $p)) }
        & tar @tarArgs
        if ($LASTEXITCODE -ne 0) { Fail "tar failed with exit code $LASTEXITCODE" }
        Invoke-Orchestrator (@($cmd) + $pass.ToArray() + @('--input-tar', "/data/.incoming/$id.tar"))
        $rc = $LASTEXITCODE
    }
} finally {
    if ($tarPath) { Remove-Item -LiteralPath $tarPath -Force -ErrorAction SilentlyContinue }
    if ($listPath) { Remove-Item -LiteralPath $listPath -Force -ErrorAction SilentlyContinue }
}

$src = 0
if ($workspace -and $doSync) {
    Note ''
    $src = Sync-Back $id $workspace $inputNames.ToArray()
}
if ($rc -ne 0) { exit $rc }
exit $src
