---
name: secure-code-review
description: Systematic security review of source code producing SECURITY_REPORT.md. Use for security reviews, audits, or vulnerability hunting in the workspace.
---

# Secure code review

1. Map the code: entry points (HTTP handlers, CLI args, message consumers, file
   parsers), trust boundaries, and where secrets/config are loaded.
   Use `rg` to search; do not read every file blindly.
2. Check, in this order:
   - Injection: SQL/NoSQL, shell (`subprocess`, `exec`, backticks), template, path traversal, SSRF.
   - AuthN/AuthZ: missing checks, IDOR, insecure session/JWT handling.
   - Secrets: hard-coded keys, secrets in logs, weak crypto, predictable randomness.
   - Deserialization and file handling: `pickle`, `yaml.load`, unsafe archive extraction.
   - Dependencies: pinned versions with known-bad patterns (note only; you are offline).
3. For each finding record: severity (critical/high/medium/low), file:line,
   the vulnerable snippet (≤5 lines), an exploit scenario, and a concrete fix.
4. Write `SECURITY_REPORT.md`: summary table first (severity, title, location),
   then one section per finding, then "Reviewed but not vulnerable" notes.
   Never include real secrets found in the code: show only the first 4 chars.
