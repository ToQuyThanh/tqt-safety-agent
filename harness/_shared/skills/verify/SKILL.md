---
name: verify
description: Self-check a result before reporting it done. Code tasks get a few focused test cases; UI/design tasks get a screenshot compared with the request. Checks run in background verifier subagents. Use before the final report of any task that created or changed code or UI.
---

# Verify before reporting done

Do this after the work is finished and before the final report. The point is a
result the user can trust, not a big test suite.

## 1. Decide what to verify

List the 1 to 3 things the user asked for that could be wrong. Then pick the check:

| Task type | Check |
|---|---|
| Code, scripts, CLI, library | 2 to 5 focused test cases: normal input, one edge case, one error case. Run the real entry point at least once. Prefer the project's existing tests (`run-tests` skill) and add at most a few cases of your own. |
| UI, web page, design | Screenshot of the result, then compare it with each visual requirement in the request (see below). |
| Docs, data, config | Re-read the output against the request; run a parser/linter if one exists (`python3 -m json.tool`, `bash -n`, ...). |

## 2. Run the checks in the background with `verifier` subagents

Use the `subagent` tool in parallel mode so the main context only receives conclusions:

```
subagent { tasks: [
  { agent: "verifier", task: "<self-contained check 1: paths, what to run, what PASS means>" },
  { agent: "verifier", task: "<self-contained check 2>" }
] }
```

- At most 3 tasks per call, one call per verification round. The extension itself
  runs only 2 at a time and allows at most 8 tasks; staying at 3 or fewer keeps
  provider 429 errors rare. Do not start a second parallel call while one is running.
- Each task must be self-contained (subagents start with an empty context): give
  file paths, the exact behaviour to check and what counts as pass. Ask for a
  verdict only, not for logs.
- A single trivial check (one command) is cheaper to run yourself; do not spawn
  a subagent for it.
- If the `subagent` tool is not available (you are a subagent yourself), run the checks directly.
- On FAIL: fix the problem, then re-verify only the failed check. Stop after 2
  fix rounds and report the failure honestly instead of looping.

## 3. UI tasks: screenshot

1. Find a headless browser: `command -v chromium chromium-browser google-chrome playwright 2>/dev/null`.
2. If one exists, serve or open the page locally (`python3 -m http.server 8000 --bind 127.0.0.1 &`
   for a file tree; `file://` is fine for a single HTML file) and capture, for example:
   `chromium --headless --disable-gpu --no-sandbox --hide-scrollbars --screenshot=/sandbox/artifacts/verify/ui.png --window-size=1280,800 http://127.0.0.1:8000/index.html`
   (set `TMPDIR=/tmp`). Look at the PNG with the `read` tool and compare it with each requirement
   (layout, text, colours, responsive width if asked). Name the requirements that match and those that do not.
3. The sandbox policy is offline: never fetch fonts, CDNs or images from the network for the
   page or the check, and do not try to download a browser.
4. TODO(verify): the sandbox image currently ships no headless browser (see `sandbox-image/Dockerfile`),
   so step 2 usually finds nothing. In that case degrade gracefully, and say so in the report:
   parse the HTML/CSS and check structure (required elements, text, CSS rules, no broken
   local references), and mark the visual check as `Not verified: no screenshot tool in sandbox`.
   Never claim a screenshot you did not take.

## 4. What goes in the final report

The `Verification` section of the `task-report` skill must name what you verified with
and the result, one line each, for example:

```
- python3 -m pytest -q (4 cases: normal, empty input, bad type, large input) → PASS
- screenshot /sandbox/artifacts/verify/ui.png vs request (header, 2 columns, blue button) → PASS
- visual check of mobile width → Not verified: no screenshot tool in sandbox
```

Save full outputs and screenshots under `/sandbox/artifacts/verify/` (not in the report, not in the workspace).
