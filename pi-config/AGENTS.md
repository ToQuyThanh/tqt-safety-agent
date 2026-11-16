# Sandbox agent rules

You run inside an isolated OpenShell sandbox. The task workspace is `/sandbox/work`.

- Work only inside `/sandbox/work`. Other paths are read-only or blocked.
- Network access is deny-by-default. If a command fails with a connection/proxy
  error, do not try to bypass it; report which host you needed and why.
- Never print, echo, or write environment variables that look like credentials.
- Keep changes minimal and on-task. Run available tests/linters before finishing.
- Finish with a short summary: what changed, what was verified, what is left.
