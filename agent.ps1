# PowerShell port of ./agent (CLI wrapper around the orchestrator container).
#
#   .\agent.bat run "<prompt>" [options]          run a task and wait for it. In a console it
#                                                first refines the prompt and asks up to 3
#                                                questions (scope, done criteria, limits), then
#                                                runs without asking anything else
#       --yes, -y           run: skip those questions (also AGENT_PREFLIGHT=0, or redirected I/O)
#       --json              run: print the final status as JSON (the default when output is
#                           redirected); in a console the result is shown as text and command
#                           traces go to results\tasks\<id>\orchestrator.log
#                           (AGENT_VERBOSE=1 keeps them on screen; NO_COLOR=1: no colours)
#   .\agent.bat chat ["<first prompt>"] [options]  interactive pi TUI in a sandbox
#       --workspace DIR     contents of DIR become the workspace (/sandbox/work, a git repo
#                           whose first commit is the upload); the agent's changes are synced
#                           back into DIR: at the end (run) or every few seconds while
#                           chatting (chat; log: results\tasks\<id>\live-sync.log); while
#                           chatting, your own edits in DIR are sent to the agent too
#       --no-sync           do not write changes back into --workspace
#       --resume TASK-ID    continue an earlier chat (its conversation, and its files unless
#                           --workspace is given); --workspace defaults to the folder TASK-ID
#                           ran against, when it still exists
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
#   .\agent.bat status <task-id> --follow    live progress until the task ends (also printed
#                                            on stderr by `run`; AGENT_PROGRESS=0 turns it off)
#   .\agent.bat config                       list profiles, policies, providers, models
#   .\agent.bat logs <task-id>               pi event stream (JSONL)
#   .\agent.bat shell                        shell in the orchestrator container
#
# Per task: results\tasks\<id>\input (before), work (after = /sandbox/work), changes.txt,
#   changes.patch, artifacts\ (notes, subagents\), session\ (pi session JSONL),
#   workspace.path (the --workspace folder, used by --resume)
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
    # chat and preflight (questions before a run) need a TTY: no -T for them.
    $tflag = if ($OrchArgs[0] -eq 'chat' -or $OrchArgs[0] -eq 'preflight') { @() } else { @('-T') }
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

# Sync-Apply <base> <new> <rows-file> <dir> <id> [skip]: 3-way merge of the agent's changes
# (<rows-file>, changes.txt format, from <base> to <new>) into <dir>, <base> being the common base:
#   agent changed a file you did not touch   -> written into <dir>
#   agent deleted a file you did not touch   -> deleted from <dir> (emptied dirs the agent
#                                               removed are removed too)
#   you also changed it while the agent ran  -> yours kept; agent's copy saved as <file>.agent-<id>
#   you deleted a file the agent modified    -> not recreated; agent's copy as <file>.agent-<id>
# Top-level names in $Skip (the --input paths) are never written into <dir>, nor are the
# paths in $Echo (live sync: the user's own pushed edits coming back).
# The rows are not trusted: rows that break the contract, have a .git path component or do
# not match <base> and <new> are refused, and nothing is written or deleted outside <dir>
# or through a link.
# Returns 0 = clean, 3 = conflicts, 4 = failures. Same semantics as _sync_apply in ./agent.
# Sets $script:saOk / saConf / saFail (counts) for callers that aggregate several runs.
function Sync-Apply([string]$BaseDir, [string]$NewDir, [string]$RowsFile, [string]$Dir, [string]$Id, [string[]]$Skip = @(), [string[]]$Echo = @()) {
    $script:saOk = 0; $script:saConf = 0; $script:saFail = 1
    if ($Id -cnotmatch '^[A-Za-z0-9_-]+$') { Note "agent: sync: bad task id '$Id'"; return 4 }
    $changes = $RowsFile
    if (-not (Test-Path -LiteralPath $changes -PathType Leaf)) {
        Note "agent: sync: no $changes, nothing synced"; return 4
    }
    if (-not (Test-Path -LiteralPath $Dir -PathType Container)) { Note "agent: sync: '$Dir' is not a directory"; return 4 }
    $work = $NewDir; $input0 = $BaseDir
    $rl = Split-Path -Leaf $RowsFile; $bl = (Split-Path -Leaf $BaseDir) + '/'; $nl = (Split-Path -Leaf $NewDir) + '/'
    $dirFull = [IO.Path]::GetFullPath($Dir).TrimEnd([IO.Path]::DirectorySeparatorChar) + [IO.Path]::DirectorySeparatorChar
    $script:saOk = 0; $script:saConf = 0; $script:saFail = 0; $skipped = 0; $echoed = 0
    $echoSet = New-Object 'System.Collections.Generic.HashSet[string]' ([StringComparer]::Ordinal)
    foreach ($e in $Echo) { if ($e) { [void]$echoSet.Add($e) } }
    function SbFail([string]$m) { Note "  !! $m"; $script:saFail++ }
    function SbConf([string]$m) { Note "  ! $m"; $script:saConf++ }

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
        if ($tab -lt 0) { SbFail "${rl} row $row refused: no TAB"; continue }
        $op = $line.Substring(0, $tab); $rel = $line.Substring($tab + 1)
        if ($op -cne 'A' -and $op -cne 'M' -and $op -cne 'D') { SbFail "${rl} row $row refused: bad op '$op'"; continue }
        $why = Get-BadPathReason $rel
        if ($why) { SbFail "${rl} row $row refused: $why"; continue }
        if (-not ([IO.Path]::GetFullPath((Join-Rel $Dir $rel))).StartsWith($dirFull)) {
            SbFail "${rl} row $row refused: resolves outside $Dir"; continue
        }
        if ($rel.Split('/') -contains '.git') { SbFail "${rl} row $row refused: .git path component"; continue }
        if ($Skip -ccontains $rel.Split('/')[0]) { $skipped++; continue }
        if ($echoSet.Contains($rel)) { $echoed++; continue }
        if ($op -ceq 'D') { $dels.Add($rel) } else { $puts.Add([string[]]@($op, $rel)) }
    }

    # Pass 1: deletions (first, so dir <-> file type swaps work).
    foreach ($rel in $dels) {
        $dst = Join-Rel $Dir $rel; $new = Join-Rel $work $rel; $base = Join-Rel $input0 $rel
        if ((Get-ParentState $input0 $rel) -ne 0 -or -not (Test-RegularFile $base)) { SbFail "D $rel refused: not a file in $bl"; continue }
        if (Test-RegularFile $new) { SbFail "D $rel refused: still a file in $nl"; continue }
        $ps = Get-ParentState $Dir $rel
        if ($ps -eq 1) { SbFail "D $rel refused: a parent directory is a symlink"; continue }
        if ($ps -eq 2) { continue }
        $a = Get-Attr $dst
        if ($null -eq $a) { continue }
        if (Test-Reparse $a) { SbConf "$rel deleted by agent but is a symlink locally -> kept"; continue }
        if (Test-IsDir $a) { SbConf "$rel deleted by agent but is a directory locally -> kept"; continue }
        if (-not (Test-SameFile $dst $base)) { SbConf "$rel deleted by agent but changed locally -> kept"; continue }
        try { [IO.File]::Delete($dst) } catch { SbFail "D ${rel}: $($_.Exception.Message)"; continue }
        Note "  D $rel"; $script:saOk++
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
        if ((Get-ParentState $work $rel) -ne 0 -or -not (Test-RegularFile $new)) { SbFail "$op $rel refused: not a file in $nl"; continue }
        if ($op -ceq 'M') {
            if ((Get-ParentState $input0 $rel) -ne 0 -or -not (Test-RegularFile $base)) { SbFail "M $rel refused: not a file in $bl"; continue }
        } elseif (Test-RegularFile $base) { SbFail "A $rel refused: already a file in $bl"; continue }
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
                Note "  $op $rel"; $script:saOk++
            } catch { SbFail "$op ${rel}: $($_.Exception.Message)" }
        } elseif (-not (Test-Reparse $a) -and -not (Test-IsDir $a) -and ((($op -ceq 'M') -and (Test-SameFile $dst $base)) -or (Test-SameFile $dst $new))) {
            try { [IO.File]::Copy($new, $dst, $true); Note "  $op $rel"; $script:saOk++ }
            catch { SbFail "$op ${rel}: $($_.Exception.Message)" }
        } elseif (Copy-Safe $new $copy) {
            SbConf "$rel changed locally too -> kept yours, agent's copy: $rel.agent-$Id"
        } else { SbFail "$op ${rel}: changed locally too, and writing $rel.agent-$Id failed" }
    }

    $extra = if ($skipped -gt 0) { ", $skipped --input files not synced" } else { '' }
    if ($echoed -gt 0) { $extra += ", $echoed of your own edits" }
    Note "synced into ${Dir}: $($script:saOk) applied, $($script:saConf) conflicts, $($script:saFail) failed$extra"
    if ($script:saFail -gt 0) { return 4 }
    if ($script:saConf -gt 0) { return 3 }
    return 0
}

# Sync-Back <task-id> <dir> [skip] [results-dir]: Sync-Apply of a finished task, with
# <results>\tasks\<id>\input as the base and work\ + changes.txt as the agent's side.
function Sync-Back([string]$Id, [string]$Dir, [string[]]$Skip = @(), [string]$ResultsDir = '') {
    if ($Id -cnotmatch '^[A-Za-z0-9_-]+$') { Note "agent: sync: bad task id '$Id'"; return 4 }
    # .NET resolves relative paths against the process cwd, not the PowerShell location.
    if ($ResultsDir) { $ResultsDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($ResultsDir) }
    $t = if ($ResultsDir) { Join-Path (Join-Path $ResultsDir 'tasks') $Id } else { Get-TaskDir $Id }
    if (-not (Test-Path -LiteralPath (Join-Path $t 'changes.txt') -PathType Leaf)) {
        Note "agent: no changes.txt for task $Id (task failed early?), nothing synced"; return 4
    }
    return (Sync-Apply (Join-Path $t 'input') (Join-Path $t 'work') (Join-Path $t 'changes.txt') $Dir $Id $Skip)
}

# Live sync during `chat --workspace` (orchestrator `chat --live`). The orchestrator keeps
# <task>\live\: 000000\ = input\, then after each mirror pull that changed work\ it writes
# <seq>.echo (optional: rows that only carry back your own pushed edits), <seq>.changes
# (rows from snapshot seq-1 to seq) and then the snapshot dir <seq>\ (a dir's existence
# means its .changes is complete); at chat end it writes DONE = the final seq.
# Invoke-LiveLoop applies the snapshots in order (base = previous snapshot), deletes each
# applied base, sends your own edits the other way (Invoke-LivePush), and returns once the
# seq in DONE is applied. It runs in a separate hidden PowerShell process (internal command
# _live-sync) whose stderr is the log file: it must never write to the terminal (pi's TUI
# owns it).
# Returns the worst Sync-Apply code (0, 3, 4); 9 = the wrapper (ParentPid) vanished first.
function Invoke-LiveLoop([string]$Id, [string]$Dir, [int]$ParentPid, [string[]]$Skip, [string]$ResultsDir) {
    $t = if ($ResultsDir) { Join-Path (Join-Path $ResultsDir 'tasks') $Id } else { Get-TaskDir $Id }
    $live = Join-Path $t 'live'
    $cur = 0; $worst = 0; $n = 0; $ok = 0; $conf = 0; $fail = 0
    $iv = 2; if ($env:AGENT_LIVE_INTERVAL) { $iv = [double]$env:AGENT_LIVE_INTERVAL }
    $doPush = $env:AGENT_LIVE_PUSH -ne '0'
    # Edits made since the upload count: AGENT_LIVE_SINCE = UTC ticks taken before staging.
    $script:lpSince = [DateTime]::UtcNow
    if ($env:AGENT_LIVE_SINCE) { $script:lpSince = New-Object DateTime ([long]$env:AGENT_LIVE_SINCE), ([DateTimeKind]::Utc) }
    $script:lpWait = $null; $script:lpN = 1; $script:lpSent = 0; $script:lpPrev = $null; $script:lpGit = $false
    if ($doPush -and $env:AGENT_ALL_FILES -ne '1' -and (Get-Command git -ErrorAction SilentlyContinue)) {
        $inside = Invoke-NativeQuiet { git -C $Dir rev-parse --is-inside-work-tree }
        $script:lpGit = ($LASTEXITCODE -eq 0 -and $inside -eq 'true')
    }
    while ($true) {
        while ($true) {
            $a = '{0:D6}' -f $cur; $b = '{0:D6}' -f ($cur + 1)
            if (-not (Test-Path -LiteralPath (Join-Path $live $b) -PathType Container)) { break }
            Note "== snapshot $b ($(Get-Date -Format 'HH:mm:ss'))"
            $echo = @()
            $echoFile = Join-Path $live "$b.echo"
            if (Test-Path -LiteralPath $echoFile -PathType Leaf) {
                $echo = @([IO.File]::ReadAllText($echoFile, (New-Object Text.UTF8Encoding $false)).Split("`n") | Where-Object { $_ })
            }
            $r = Sync-Apply (Join-Path $live $a) (Join-Path $live $b) (Join-Path $live "$b.changes") $Dir $Id $Skip ([string[]]$echo)
            if ($r -gt $worst) { $worst = $r }
            $n++; $ok += $script:saOk; $conf += $script:saConf; $fail += $script:saFail
            Remove-Item -LiteralPath (Join-Path $live $a) -Recurse -Force -ErrorAction SilentlyContinue
            Remove-Item -LiteralPath (Join-Path $live "$a.changes") -Force -ErrorAction SilentlyContinue
            Remove-Item -LiteralPath (Join-Path $live "$a.echo") -Force -ErrorAction SilentlyContinue
            $cur++
        }
        $doneFile = Join-Path $live 'DONE'
        if (Test-Path -LiteralPath $doneFile -PathType Leaf) {
            $d = ([IO.File]::ReadAllText($doneFile) -replace '[^0-9]', '')
            if ($d -and ([int]$d -le $cur)) {
                if ($script:lpWait) { Note "== push batch $($script:lpWait) not answered before the chat ended (your files are unchanged)" }
                Note ("== summary: $n snapshots, $ok applied, $conf conflicts, $fail failed; $($script:lpSent) of your edits sent to the agent")
                Note ("== done: snapshot " + ('{0:D6}' -f $cur) + ' applied')
                return $worst
            }
        } elseif ($doPush) {
            $baseDir = Join-Path $live ('{0:D6}' -f $cur)
            if (Test-Path -LiteralPath $baseDir -PathType Container) {
                try { Invoke-LivePush $t $Dir $baseDir $Skip } catch { Note "  !! push round failed: $($_.Exception.Message)" }
            }
        }
        if (-not (Get-Process -Id $ParentPid -ErrorAction SilentlyContinue)) {
            Note '== wrapper gone before the chat finished'
            return 9
        }
        Start-Sleep -Seconds $iv
    }
}

# Same names the upload and the pull leave out, at any depth.
$PushPrune = @('.git', 'node_modules', '.venv', '__pycache__', '.pytest_cache')

# Get-TreeEntries <root> [-Prune]: {posix rel path: FileSystemInfo} of the files and links
# under root, never descending into a symlink/junction ($PushPrune dirs skipped with -Prune).
function Get-TreeEntries([string]$root, [switch]$Prune) {
    $out = New-Object 'System.Collections.Generic.Dictionary[string,object]' ([StringComparer]::Ordinal)
    $stack = New-Object System.Collections.Generic.Stack[string]
    $stack.Push('')
    while ($stack.Count -gt 0) {
        $rel = $stack.Pop()
        $abs = if ($rel) { Join-Rel $root $rel } else { $root }
        try { $items = @((New-Object IO.DirectoryInfo $abs).GetFileSystemInfos()) } catch { continue }
        foreach ($e in $items) {
            $r = if ($rel) { "$rel/$($e.Name)" } else { $e.Name }
            if ((Test-IsDir $e.Attributes) -and -not (Test-Reparse $e.Attributes)) {
                if ($Prune -and ($PushPrune -ccontains $e.Name)) { continue }
                $stack.Push($r)
            } else { $out[$r] = $e }
        }
    }
    return ,$out
}

function Get-Entry($dict, [string]$key) {
    $v = $null
    if ($dict.TryGetValue($key, [ref]$v)) { return $v }
    return $null
}
function Test-PlainFile($e) { return ($null -ne $e) -and -not (Test-Reparse $e.Attributes) -and -not (Test-IsDir $e.Attributes) }

function Copy-Into([string]$src, [string]$dst) {
    [void][IO.Directory]::CreateDirectory((Split-Path -Parent $dst))
    [IO.File]::Copy($src, $dst, $true)
}

# Invoke-LivePush <task-dir> <dir> <base-dir> [skip]: one round of the other direction:
# your edits in <dir> while chatting are sent to /sandbox/work. Same contract as _live_push
# in ./agent: files modified since the previous round that differ from <base-dir> (the
# snapshot last applied), plus files of <base-dir> that were in <dir> last round and are
# gone now, go to the orchestrator as <task>\push\<n>\ (rows, new\, base\); one batch in
# flight; the answer is <task>\push\<n>.result (ok|same|conflict|refused|error <TAB> path).
# The sandbox copy is overwritten only while it still equals the base (or your previous
# push); otherwise it is a conflict and the agent's version arrives as <file>.agent-<id>.
function Invoke-LivePush([string]$t, [string]$Dir, [string]$Base, [string[]]$Skip) {
    $push = Join-Path $t 'push'
    $utf8 = New-Object Text.UTF8Encoding $false
    if ($script:lpWait) {
        $res = Join-Path $push "$($script:lpWait).result"
        if (-not (Test-Path -LiteralPath $res -PathType Leaf)) { return }
        $sent = 0; $nconf = 0; $nbad = 0
        foreach ($line in [IO.File]::ReadAllText($res, $utf8).Split("`n")) {
            $tab = $line.IndexOf("`t")
            if ($tab -lt 0) { continue }
            $st = $line.Substring(0, $tab); $p = $line.Substring($tab + 1)
            if ($st -ceq 'ok') { $sent++; Note "  > $p" }
            elseif ($st -ceq 'same') { }
            elseif ($st -ceq 'conflict') {
                $nconf++
                Note "  ! ${p}: changed in the sandbox too -> not sent (yours kept here, the agent's version arrives as $p.agent-<id>)"
            } else { $nbad++; Note "  !! ${p}: not sent ($st)" }
        }
        Note "pushed batch $($script:lpWait): $sent sent, $nconf conflicts, $nbad failed"
        Remove-Item -LiteralPath $res -Force -ErrorAction SilentlyContinue
        $script:lpWait = $null; $script:lpSent += $sent
    }
    $baseEntries = Get-TreeEntries $Base
    if ($null -eq $script:lpPrev) {  # first round: the base is what this folder held
        $script:lpPrev = New-Object 'System.Collections.Generic.HashSet[string]' ([StringComparer]::Ordinal)
        foreach ($k in $baseEntries.Keys) { if (Test-PlainFile (Get-Entry $baseEntries $k)) { [void]$script:lpPrev.Add($k) } }
    }
    $stamp = [DateTime]::UtcNow  # taken before the scan: edits made during it are seen next round
    $ws = Get-TreeEntries $Dir -Prune
    $mod = New-Object System.Collections.Generic.List[string]
    foreach ($k in $ws.Keys) {
        $e = Get-Entry $ws $k
        if ((Test-PlainFile $e) -and $e.LastWriteTimeUtc -gt $script:lpSince) { $mod.Add($k) }
    }
    if ($script:lpGit -and $mod.Count -gt 0) {
        $keep = New-Object 'System.Collections.Generic.HashSet[string]' ([StringComparer]::Ordinal)
        foreach ($f in @(Invoke-NativeQuiet { git -C $Dir -c core.quotepath=off ls-files -co --exclude-standard })) { [void]$keep.Add([string]$f) }
        $mod = New-Object System.Collections.Generic.List[string] (, [string[]]@($mod | Where-Object { $keep.Contains($_) }))
    }
    $bt = Join-Path $push ('.tmp-{0:D6}' -f $script:lpN)
    Remove-Item -LiteralPath $bt -Recurse -Force -ErrorAction SilentlyContinue
    [void][IO.Directory]::CreateDirectory($bt)
    $rows = New-Object System.Text.StringBuilder
    $nrows = 0
    foreach ($p in $mod) {
        if (Get-BadPathReason $p) { continue }
        if ($p -cmatch $AgentCopyRegex) { continue }
        if ($Skip -ccontains $p.Split('/')[0]) { continue }
        $src = Join-Rel $Dir $p
        $op = 'A'
        if (Test-PlainFile (Get-Entry $baseEntries $p)) {
            if (Test-SameFile $src (Join-Rel $Base $p)) { continue }  # e.g. an agent change applied by live sync
            $op = 'M'
            try { Copy-Into (Join-Rel $Base $p) (Join-Rel (Join-Path $bt 'base') $p) } catch { continue }
        }
        try { Copy-Into $src (Join-Rel (Join-Path $bt 'new') $p) } catch { continue }
        [void]$rows.Append("$op`t$p`n"); $nrows++
    }
    foreach ($p in $script:lpPrev) {
        if ($ws.ContainsKey($p) -or -not (Test-PlainFile (Get-Entry $baseEntries $p))) { continue }
        if (Get-BadPathReason $p) { continue }
        if ($Skip -ccontains $p.Split('/')[0]) { continue }
        try { Copy-Into (Join-Rel $Base $p) (Join-Rel (Join-Path $bt 'base') $p) } catch { continue }
        [void]$rows.Append("D`t$p`n"); $nrows++
    }
    if ($nrows -gt 0) {
        [IO.File]::WriteAllText((Join-Path $bt 'rows'), $rows.ToString(), $utf8)
        $name = '{0:D6}' -f $script:lpN
        [IO.Directory]::Move($bt, (Join-Path $push $name))
        $script:lpWait = $name; $script:lpN++
        Note "== push batch $name ($(Get-Date -Format 'HH:mm:ss')): $nrows of your changes"
    } else {
        Remove-Item -LiteralPath $bt -Recurse -Force -ErrorAction SilentlyContinue
    }
    $script:lpSince = $stamp
    $script:lpPrev = New-Object 'System.Collections.Generic.HashSet[string]' ([StringComparer]::Ordinal)
    foreach ($k in $ws.Keys) { [void]$script:lpPrev.Add($k) }
}

# Quote one argument for Start-Process -ArgumentList (it joins the array with spaces).
function Quote-Arg([string]$a) {
    # CommandLineToArgvW rules: backslashes before a quote are doubled and the quote escaped;
    # trailing backslashes are doubled so they do not escape the closing quote.
    $q = $a -replace '(\\*)"', '$1$1\"'
    $q = $q -replace '(\\+)$', '$1$1'
    return '"' + $q + '"'
}

# Stage the tar at $TarPath into tasks/<id>/input via `orchestrator.py stage` (no copy on
# disk in results\). PowerShell 5.1 corrupts binary data in native-to-native pipes, so the
# tar goes in through a cmd.exe `<` redirect (byte-safe). cmd must run in the repo folder so
# `docker compose` finds docker-compose.yml (and .env). The id and tar path reach cmd through
# env vars after --% (verbatim, no PowerShell quoting), so paths with spaces stay intact.
function Invoke-Stage([string]$Id, [string]$TarPath) {
    $env:AGENT_STAGE_ID = $Id
    $env:AGENT_STAGE_TAR = $TarPath
    Push-Location -LiteralPath $PSScriptRoot
    try {
        cmd /d /s /c --% "docker compose exec -T orchestrator python /app/orchestrator.py stage --task-id %AGENT_STAGE_ID% --input-tar - < "%AGENT_STAGE_TAR%""
    } finally {
        Pop-Location
        Remove-Item -LiteralPath Env:AGENT_STAGE_ID, Env:AGENT_STAGE_TAR -ErrorAction SilentlyContinue
    }
}

# Run a native command whose stderr is noise (e.g. a git probe outside a repo). Windows
# PowerShell 5.1 wraps redirected native stderr in ErrorRecords, which the script-wide
# $ErrorActionPreference = 'Stop' turns into a terminating error; 'Continue' here is local.
# Read $LASTEXITCODE afterwards.
function Invoke-NativeQuiet([scriptblock]$Block) {
    $ErrorActionPreference = 'Continue'
    & $Block 2>$null
}

# Live progress (issue #14). The orchestrator folds pi's event stream into status.json:
# "state" (queued | running | retrying | done | failed | error) and progress.line /
# progress.elapsed_s. Invoke-ProgressLoop prints a line whenever state or step changes
# (and every AGENT_PROGRESS_HEARTBEAT s, default 30). -Follow (`status --follow`): print the
# final line and "status: <state>", then return. Without it (inside `run`, as the hidden
# internal command _progress): stop at a final state, printing nothing for it (run prints
# the final JSON), or when the wrapper (ParentPid) is gone.
function Invoke-ProgressLoop([string]$Id, [int]$ParentPid, [switch]$Follow) {
    $f = Join-Path (Get-TaskDir $Id) 'status.json'
    $iv = 1; if ($env:AGENT_PROGRESS_INTERVAL) { $iv = [double]$env:AGENT_PROGRESS_INTERVAL }
    $beat = 30; if ($env:AGENT_PROGRESS_HEARTBEAT) { $beat = [double]$env:AGENT_PROGRESS_HEARTBEAT }
    $prev = $null; $last = [DateTime]::UtcNow
    while ($true) {
        $st = $null
        if (Test-Path -LiteralPath $f -PathType Leaf) {
            # Atomically replaced by the orchestrator; a read can still race on Windows.
            try { $st = [IO.File]::ReadAllText($f, (New-Object Text.UTF8Encoding $false)) | ConvertFrom-Json } catch { $st = $null }
        }
        if ($st) {
            $state = if ($st.state) { [string]$st.state } else { [string]$st.status }  # tasks from before issue #14
            $line = ''; $el = '--:--'
            if ($st.progress) {
                $line = [string]$st.progress.line
                if ($null -ne $st.progress.elapsed_s) {
                    $s = [int][Math]::Floor([double]$st.progress.elapsed_s)
                    $el = '{0:D2}:{1:D2}' -f [int][Math]::Floor($s / 60), ($s % 60)
                }
            }
            $final = @('done', 'failed', 'error') -contains $state
            if ((-not $final) -or $Follow) {
                if ("$state|$line" -ne $prev -or ([DateTime]::UtcNow - $last).TotalSeconds -ge $beat) {
                    Note ('[{0}] {1,-8} {2}' -f $el, $state, $line)
                    $prev = "$state|$line"; $last = [DateTime]::UtcNow
                }
            }
            if ($final) {
                if ($Follow) { Write-Output "status: $state" }
                return
            }
        }
        if (-not $Follow -and -not (Get-Process -Id $ParentPid -ErrorAction SilentlyContinue)) { return }
        Start-Sleep -Milliseconds ([int]($iv * 1000))
    }
}


$cmd = if ($args.Count -gt 0) { [string]$args[0] } else { '' }
# Typed array: an `if` expression unrolls a one-element array into a bare string, and
# $rest[0] would then be its first character (`run "hello"` sent the prompt "h").
[string[]]$rest = if ($args.Count -gt 1) { @($args[1..($args.Count - 1)] | ForEach-Object { [string]$_ }) } else { @() }

switch ($cmd) {
    'status' {
        $follow = @($rest | Where-Object { $_ -eq '--follow' -or $_ -eq '-f' }).Count -gt 0
        $sid = @($rest | Where-Object { $_ -ne '--follow' -and $_ -ne '-f' }) | Select-Object -First 1
        if (-not $follow) { Read-TaskFile $sid 'status.json'; exit 0 }
        if (-not $sid -or $sid -cnotmatch '^[A-Za-z0-9_-]+$') { Fail 'usage: .\agent.bat status <task-id> [--follow]' }
        if (-not (Test-Path -LiteralPath (Join-Path (Get-TaskDir $sid) 'status.json'))) { Fail "no such task: $sid" }
        Invoke-ProgressLoop $sid 0 -Follow
        exit 0
    }
    # Internal entry point: progress lines of `run` (a separate process sharing the console).
    # usage: _progress <task-id> <wrapper-pid>
    '_progress' {
        if ($rest.Count -lt 2) { Fail 'usage: .\agent.bat _progress <task-id> <wrapper-pid>' }
        Invoke-ProgressLoop $rest[0] ([int]$rest[1])
        exit 0
    }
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
    # Internal entry point: the background live-sync loop of `chat --workspace` (not part of the CLI).
    # usage: _live-sync <task-id> <dir> <wrapper-pid> [skip-name...]
    '_live-sync' {
        if ($rest.Count -lt 3) { Fail 'usage: .\agent.bat _live-sync <task-id> <dir> <wrapper-pid> [skip...]' }
        $lskip = if ($rest.Count -gt 3) { [string[]]@($rest[3..($rest.Count - 1)]) } else { [string[]]@() }
        $lres = if ($env:AGENT_RESULTS_DIR) { $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($env:AGENT_RESULTS_DIR) } else { '' }
        exit (Invoke-LiveLoop $rest[0] $rest[1] ([int]$rest[2]) $lskip $lres)
    }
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
$resume = $null
$ask = $true
$json = $false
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
        { $_ -eq '--yes' -or $_ -eq '-y' } { $ask = $false }
        '--json' { if ($cmd -eq 'run') { $json = $true } }
        '--resume' {
            $i++
            if ($i -ge $rest.Count -or $rest[$i] -cnotmatch '^[A-Za-z0-9_-]+$') { Fail '--resume needs a task id' }
            $resume = $rest[$i]; $pass.Add('--resume'); $pass.Add($resume)
        }
        default { $pass.Add($rest[$i]) }
    }
}

# --resume X without --workspace: reuse the folder X ran against, if it still exists.
if ($resume -and -not $workspace) {
    $wp = Join-Path (Get-TaskDir $resume) 'workspace.path'
    if (Test-Path -LiteralPath $wp -PathType Leaf) {
        $prev = ([IO.File]::ReadAllText($wp, (New-Object Text.UTF8Encoding $false)) -split "`r?`n")[0].Trim()
        if ($prev -and (Test-Path -LiteralPath $prev -PathType Container)) {
            $workspace = (Resolve-Path -LiteralPath $prev).Path
            Note "resuming $resume with --workspace $workspace"
        } else {
            Note "agent: $resume ran against '$prev', which no longer exists; resuming without --workspace"
        }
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
$liveProc = $null
$progressProc = $null
$savedEncoding = $null
$savedInputEncoding = $null
$liveLog = $null
$chatReturned = $false
$rc = 0
# chat --workspace with sync on: changes reach the workspace while chatting (live sync)
# instead of once at the end.
$live = ($cmd -eq 'chat') -and $workspace -and $doSync
if ($live) {
    $pass.Add('--live')
    # Read by the live-sync process: your edits from now on (before the upload) are sent
    # to the agent, with the same file selection as the upload.
    $env:AGENT_LIVE_SINCE = [DateTime]::UtcNow.Ticks.ToString()
    $env:AGENT_ALL_FILES = if ($allFiles) { '1' } else { '0' }
}

try {
    if ($workspace -or $inputs.Count -gt 0) {
        # Build one tar: workspace contents at the root, each --input under its basename.
        # Written to a temp file OUTSIDE results\ and fed to `orchestrator.py stage` through a
        # cmd.exe redirect: piping binary data between native commands is not byte-safe in
        # Windows PowerShell 5.1 / PowerShell < 7.4. The temp tar is deleted right after.
        if (-not (Get-Command tar -ErrorAction SilentlyContinue)) {
            Fail 'tar not found (Windows 10 1803+ ships C:\Windows\System32\tar.exe)'
        }
        $tmpDir = [IO.Path]::GetTempPath().TrimEnd([IO.Path]::DirectorySeparatorChar)
        $tarPath = Join-Path $tmpDir "agent-stage-$id.tar"
        # <file>.agent-<id> conflict copies from earlier syncs stay home too.
        $tarArgs = @('-cf', $tarPath, '--exclude=.git', '--exclude=node_modules', '--exclude=.venv', '--exclude=__pycache__',
                     ('--exclude=*.agent-' + ('[0-9a-f]' * 12)))
        # In a git work tree only non-ignored files go (build output, caches stay home).
        $listed = @()
        if ($workspace -and -not $allFiles -and (Get-Command git -ErrorAction SilentlyContinue)) {
            $inside = Invoke-NativeQuiet { git -C $workspace rev-parse --is-inside-work-tree }
            if ($LASTEXITCODE -eq 0 -and $inside -eq 'true') {
                $gitFiles = @(Invoke-NativeQuiet { git -C $workspace -c core.quotepath=off ls-files -co --exclude-standard })
                if ($LASTEXITCODE -eq 0) {
                    $listed = @($gitFiles | Where-Object {
                        $_ -and ($_ -cnotmatch $AgentCopyRegex) -and (Test-Path -LiteralPath (Join-Rel $workspace $_)) })
                }
            }
        }
        if ($listed.Count -gt 0) {
            Note "workspace is in a git repo: uploading $($listed.Count) non-ignored files (--all-files for everything)"
            $listPath = Join-Path $tmpDir "agent-stage-$id.list"
            [IO.File]::WriteAllLines($listPath, [string[]]$listed, (New-Object Text.UTF8Encoding $false))
            $tarArgs += @('-C', $workspace, '-T', $listPath)
        } elseif ($workspace) { $tarArgs += @('-C', $workspace, '.') }
        foreach ($p in $inputs) { $tarArgs += @('-C', (Split-Path -Parent $p), (Split-Path -Leaf $p)) }
        & tar @tarArgs
        if ($LASTEXITCODE -ne 0) { Fail "tar failed with exit code $LASTEXITCODE" }
        Invoke-Stage $id $tarPath
        $strc = $LASTEXITCODE
        Remove-Item -LiteralPath $tarPath -Force -ErrorAction SilentlyContinue
        $tarPath = $null
        if ($strc -ne 0) { Note "agent: staging the workspace failed (exit $strc)"; exit $strc }
        # Remembered for `--resume <id>` (the default --workspace of a resumed chat).
        if ($workspace) {
            try {
                [IO.File]::WriteAllText((Join-Path (Get-TaskDir $id) 'workspace.path'), "$workspace`n", (New-Object Text.UTF8Encoding $false))
            } catch {
                Note "agent: could not write results\tasks\$id\workspace.path (--resume will need --workspace)"
            }
        }
    }
    if ($live) {
        # Background loop in its own hidden PowerShell process; its stderr is the log file.
        $liveLog = Join-Path (Get-TaskDir $id) 'live-sync.log'
        $liveOut = Join-Path (Get-TaskDir $id) 'live-sync.out'
        $hostExe = (Get-Process -Id $PID).Path
        $largs = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Quote-Arg $PSCommandPath),
                   '_live-sync', $id, (Quote-Arg $workspace), "$PID") + @($inputNames | ForEach-Object { Quote-Arg $_ })
        $liveProc = Start-Process -FilePath $hostExe -ArgumentList $largs -WindowStyle Hidden -PassThru `
            -RedirectStandardOutput $liveOut -RedirectStandardError $liveLog
        $null = $liveProc.Handle  # keep the handle so ExitCode is readable after exit
    }
    $fmt = @()
    if ($cmd -eq 'run') {
        $console = -not [Console]::IsInputRedirected -and -not [Console]::IsOutputRedirected
        # Readable output in a console; JSON for scripts, redirects and --json.
        if (-not $json -and -not [Console]::IsOutputRedirected) {
            $fmt = @('--format', 'text')
            # ANSI colours only where they render (Windows Terminal); NO_COLOR turns them off.
            if ($env:NO_COLOR -or -not $env:WT_SESSION) { $fmt += '--no-color' }
            if ($env:AGENT_VERBOSE -eq '1') { $fmt += '--verbose' }
            # The orchestrator writes UTF-8 (Vietnamese text, check marks): show it as such.
            $savedEncoding = [Console]::OutputEncoding
            [Console]::OutputEncoding = New-Object Text.UTF8Encoding $false
        }
        # Preflight: questions before the run, none during it (prompt-refiner +
        # autorun-preflight skills). Needs a console; on cancel nothing runs (exit 130).
        if ($ask -and $env:AGENT_PREFLIGHT -ne '0' -and $console) {
            # Answers are typed into the container's TTY: send them as UTF-8, or a non-UTF-8
            # console (cp1252/cp1258) turns Vietnamese text into bytes Python cannot write back.
            $savedInputEncoding = [Console]::InputEncoding
            try { [Console]::InputEncoding = New-Object Text.UTF8Encoding $false } catch { $savedInputEncoding = $null }
            if (-not $savedEncoding) {
                $savedEncoding = [Console]::OutputEncoding
                [Console]::OutputEncoding = New-Object Text.UTF8Encoding $false
            }
            Invoke-Orchestrator (@('preflight') + $pass.ToArray() + $fmt)
            if ($LASTEXITCODE -ne 0) { $rc = $LASTEXITCODE; $chatReturned = $true; exit $rc }
        }
    }
    if ($cmd -eq 'run' -and $env:AGENT_PROGRESS -ne '0') {
        # Progress lines on stderr while the task runs (AGENT_PROGRESS=0: off), from a
        # separate PowerShell process sharing this console; the final JSON stays on stdout.
        $hostExe = (Get-Process -Id $PID).Path
        $pargs = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Quote-Arg $PSCommandPath),
                   '_progress', $id, "$PID")
        $progressProc = Start-Process -FilePath $hostExe -ArgumentList $pargs -NoNewWindow -PassThru
    }
    Invoke-Orchestrator (@($cmd) + $pass.ToArray() + $fmt)
    $rc = $LASTEXITCODE
    $chatReturned = $true
} finally {
    if ($progressProc -and -not $progressProc.HasExited) { try { $progressProc.Kill() } catch { } }
    if ($savedEncoding) { [Console]::OutputEncoding = $savedEncoding }
    if ($savedInputEncoding) { try { [Console]::InputEncoding = $savedInputEncoding } catch { } }
    if ($tarPath) { Remove-Item -LiteralPath $tarPath -Force -ErrorAction SilentlyContinue }
    if ($listPath) { Remove-Item -LiteralPath $listPath -Force -ErrorAction SilentlyContinue }
    if ($liveProc -and -not $liveProc.HasExited -and -not $chatReturned) {
        # interrupted (Ctrl-C, error): stop the loop; unapplied snapshots stay in live\
        try { $liveProc.Kill() } catch { }
        Note "agent: live sync stopped; unapplied snapshots kept in $(Join-Path (Get-TaskDir $id) 'live') (log: $liveLog)"
    }
}

$src = 0
if ($live) {
    Note ''
    Note "chat ended; applying the last changes to $workspace ..."
    # Wait (AGENT_LIVE_DRAIN s, default 60) for the loop to apply the seq in live\DONE.
    $drain = 60; if ($env:AGENT_LIVE_DRAIN) { $drain = [int]$env:AGENT_LIVE_DRAIN }
    $exited = $liveProc.WaitForExit($drain * 1000)
    $liveDir = Join-Path (Get-TaskDir $id) 'live'
    $lcode = -1
    if ($exited) { $lcode = $liveProc.ExitCode } else { try { $liveProc.Kill() } catch { } }
    Remove-Item -LiteralPath $liveOut -Force -ErrorAction SilentlyContinue
    if ($lcode -ge 0 -and $lcode -le 4) {
        $sum = 'live sync'
        if (Test-Path -LiteralPath $liveLog -PathType Leaf) {
            $m = @(Get-Content -LiteralPath $liveLog | Where-Object { $_ -like '== summary: *' }) | Select-Object -Last 1
            if ($m) { $sum = 'live sync into ' + $workspace + ': ' + ($m -replace '^== summary: ', '') }
        }
        Remove-Item -LiteralPath $liveDir -Recurse -Force -ErrorAction SilentlyContinue
        Remove-Item -LiteralPath (Join-Path (Get-TaskDir $id) 'push') -Recurse -Force -ErrorAction SilentlyContinue
        Note "$sum (log: $liveLog)"
        $src = $lcode
    } else {
        Note "agent: live sync did not finish; unapplied snapshots kept in $liveDir (log: $liveLog)"
        $src = 4
    }
} elseif ($workspace -and $doSync) {
    Note ''
    $src = Sync-Back $id $workspace $inputNames.ToArray()
}
if ($rc -ne 0) { exit $rc }
exit $src
