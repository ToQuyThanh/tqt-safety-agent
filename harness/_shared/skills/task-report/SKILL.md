---
name: task-report
description: Format of the final message of every task. Use when finishing a task, before your last reply.
---

# Final report

End every task with exactly these sections, in this order. Keep it short and readable by a
non-expert: what was done, how it turned out, what is still open. No log dumps, no raw
command output; quote at most a few lines when a failure needs it.

```
## Result
One or two sentences: done / partially done / not done, and why.

## Changes
- path/to/file: what changed (one line each). "None" if nothing changed.

## Verification
- what you verified with (test command, screenshot, ...) → PASS / FAIL (key numbers).
  "Not verified: <reason>" if you could not. Run the `verify` skill first; never report
  done without this section, and never mark FAIL or skipped checks as passed.

## Blocked / needs attention
- Network hosts that were blocked, missing tools, assumptions you made, open questions.
  "None" if empty.
```

Before the report, save what a reviewer needs to re-check your claims in
`/sandbox/artifacts/` (not the workspace): the plan you followed (`notes/plan.md`)
and the full output of each verification command (`logs/<name>.txt`). A later
`./agent review <task-id>` reads them and re-runs the checks.

Write the report in the language the user wrote the task in.
