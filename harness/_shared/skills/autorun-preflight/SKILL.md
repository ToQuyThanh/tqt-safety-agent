---
name: autorun-preflight
description: Before starting any auto-running task that works until done (long agent run, batch job, scheduled task), confirm scope, done criteria and limits with the user first. Step 2 of every task, right after prompt-refiner.
---

# Auto-run preflight

An auto-running task must know, before it starts, what is in scope, when it is
done and where it must stop. Questions are asked **before** the run, never during it.

## The contract

| Item | Content |
|---|---|
| Scope | What you will change or produce; paths and components. |
| Out of scope | What you will not touch (other modules, public APIs, formatting of unrelated code, ...). |
| Done criteria | 1 to 5 checkable criteria, e.g. "`python3 -m pytest -q` passes", "`hello.py` prints `hi`". |
| Limits | Stop conditions: time or turn budget, max fix rounds (default 2 per failing check), files/size limits, no network beyond the policy, destructive actions not allowed. |
| Assumptions | Every guess the contract depends on. |

## Which mode you are in

1. **Preflight pass** (the request says `PREFLIGHT MODE`). Build the contract from the
   (refined) request and return it in the JSON shape the request gives. Add at most 3
   questions, only ones whose answer changes what you would do (scope, done criteria,
   limits, a risky or destructive step). Each question gets a default answer the run
   can safely use; use `[]` when the request is already clear. Do not ask about things
   the workspace file list or the request already settles. Do no work in this pass.

2. **Run with a confirmed contract** (the prompt has a
   `## Preflight (confirmed by the user before the run)` section). The user already
   answered. Treat that section as the contract: do not re-ask, do not widen the scope.
   Save it to `/sandbox/artifacts/notes/preflight.md` and start.

3. **Run without a contract** (`agent run --yes`, no terminal, batch). No human will
   answer. Do not ask and do not stop to wait. Write the contract yourself to
   `/sandbox/artifacts/notes/preflight.md`, choosing the narrowest reasonable scope and
   conservative limits, and list your guesses as assumptions. Repeat the assumptions
   in the `Blocked / needs attention` section of the final report.

4. **Interactive chat** (`agent chat`, a person is typing). If something in the
   contract is unclear and matters, ask up to 3 short questions in one message, each
   with a proposed default, and wait. Otherwise state the contract in two or three
   lines and start.

## During the run

- Stay inside the scope. If the task turns out to need more (a new dependency, edits
  outside the scope, a destructive step), do not do it: finish what is in scope and
  report what more is needed.
- Respect the limits. When one is hit, stop, keep the partial work, and report it
  honestly instead of looping.
- The task is done only when every done criterion is checked (`verify` skill). Report
  each criterion as PASS / FAIL / Not verified in the `Verification` section.
