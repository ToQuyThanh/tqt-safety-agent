// Soft guard rails inside the sandbox. The real boundary is OpenShell
// (Landlock, seccomp, network policy); this only fails fast with a clear
// reason and keeps secrets out of the transcript.
//
// No imports on purpose: the file must load without resolving pi's packages.

const WORKSPACE = "/sandbox/work";
// /sandbox/artifacts: working notes kept for review (pulled into results/tasks/<id>/artifacts).
const WRITABLE = [WORKSPACE, "/sandbox/artifacts", "/tmp"];

// Shell commands that are never useful for a task and usually mean the model
// is trying to escape, persist or exfiltrate.
const BLOCKED_BASH: Array<[RegExp, string]> = [
  [/\brm\s+-[a-z]*r[a-z]*f?\s+(\/|~|\/sandbox\/?)(\s|$)/i, "recursive delete of / , ~ or /sandbox"],
  [/\b(printenv|env)\b\s*($|\|)/, "dumping environment variables"],
  [/\becho\s+["']?\$\{?[A-Z_]*(KEY|TOKEN|SECRET|PASSWORD)/i, "printing a credential variable"],
  [/\/proc\/(self|\d+)\/environ/, "reading process environment"],
  [/\b(nc|ncat|socat|telnet)\b/, "raw network tools"],
  [/\bcurl\b[^|]*\|\s*(ba|z)?sh\b/, "piping downloads into a shell"],
  [/\bsudo\b|\bsu\s+-/, "privilege escalation"],
];

// Redact things that look like keys if they ever show up in tool output.
const SECRET_PATTERNS: RegExp[] = [
  /AIza[0-9A-Za-z_\-]{30,}/g,          // Google API keys
  /AQ\.[0-9A-Za-z_\-]{30,}/g,          // Google AI Studio keys (new format)
  /openshell:[A-Za-z0-9:_.\-]{8,}/g,   // OpenShell credential placeholders
  /gh[pousr]_[0-9A-Za-z]{30,}/g,       // GitHub tokens
  /sk-[0-9A-Za-z_\-]{20,}/g,           // OpenAI-style keys
];

function resolvePath(p: string): string {
  const abs = p.startsWith("/") ? p : `${WORKSPACE}/${p}`;
  const out: string[] = [];
  for (const part of abs.split("/")) {
    if (!part || part === ".") continue;
    if (part === "..") out.pop();
    else out.push(part);
  }
  return "/" + out.join("/");
}

function redact(text: string): string {
  return SECRET_PATTERNS.reduce((t, re) => t.replace(re, "[REDACTED]"), text);
}

export default function (pi: any) {
  pi.on("tool_call", async (event: any) => {
    if (event.toolName === "bash") {
      const cmd: string = event.input?.command ?? "";
      for (const [re, why] of BLOCKED_BASH) {
        if (re.test(cmd)) return { block: true, reason: `guard: blocked (${why})` };
      }
    }
    if (event.toolName === "write" || event.toolName === "edit") {
      const target = resolvePath(String(event.input?.path ?? ""));
      if (!WRITABLE.some((d) => target === d || target.startsWith(d + "/"))) {
        return { block: true, reason: `guard: writes are only allowed under ${WRITABLE.join(", ")}` };
      }
    }
  });

  pi.on("tool_result", async (event: any) => {
    if (!Array.isArray(event.content)) return;
    let changed = false;
    const content = event.content.map((c: any) => {
      if (c?.type !== "text" || typeof c.text !== "string") return c;
      const text = redact(c.text);
      if (text !== c.text) changed = true;
      return { ...c, text };
    });
    if (changed) return { content };
  });
}
