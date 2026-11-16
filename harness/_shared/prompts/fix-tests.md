---
description: Make the failing tests in the workspace pass
argument-hint: "[test path or name]"
---
Run the tests in the workspace (use the run-tests skill). Fix the code so that
${1:-all tests} pass. Do not weaken, skip or delete tests unless a test is
clearly wrong; if so, explain why in the report. Re-run the tests at the end.
