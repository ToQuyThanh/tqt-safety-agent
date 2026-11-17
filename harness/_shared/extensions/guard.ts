// Soft guard rails inside the sandbox. The real boundary is OpenShell
// (Landlock, seccomp, network policy); this only fails fast with a clear
// reason, bounds bash commands in time and keeps secrets out of the transcript.
//
// No imports on purpose: the file must load without resolving pi's packages
// (and tests/harness/guard.test.ts imports it directly with plain node).

const WORKSPACE = "/sandbox/work";
// /sandbox/artifacts: working notes kept for review (pulled into results/tasks/<id>/artifacts).
const WRITABLE = [WORKSPACE, "/sandbox/artifacts", "/tmp"];

// Default timeout (seconds) for bash tool calls that do not set one. Without it a
// hanging command (server, `sleep`, interactive prompt) blocks the task until the
// orchestrator's TASK_TIMEOUT. TQT_BASH_TIMEOUT_S=0 disables the default.
function bashTimeoutDefault(): number {
	const raw = Number(process.env.TQT_BASH_TIMEOUT_S ?? "600");
	return Number.isFinite(raw) && raw >= 0 ? raw : 600;
}

// A position where a new shell command starts: start of input, after a separator
// (; & | newline, subshell/group openers, $( or backtick), optionally followed by
// variable assignments, wrapper commands (exec, nohup, xargs, ...), shell keywords
// (then, do, else) and a directory prefix (/usr/bin/, ./). Anchoring the rules to
// command starts avoids false positives such as `cp .env.example .env`,
// `cd env`, `ls x.nc` or `wget -nc`.
const CMD = String.raw`(?:^|[;&|\n(){}!]|\$\(|\x60)\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*(?:(?:exec|command|builtin|nohup|time|nice|xargs|then|do|else)\s+(?:-\S+\s+)*)*(?:\S*\/)?`;
const END = String.raw`(?=\s|$|[;&|)])`;
const cmd = (body: string, flags = "") => new RegExp(CMD + body, flags);

// A variable whose name says it holds a credential: KEY, API_KEY, *_TOKEN, ...
// The name must end with the marker, so $TOKENIZER or $KEYBOARD do not match.
const SECRET_VAR = String.raw`\$\{?(?:[A-Za-z0-9_]*_)?(?:API_?KEY|KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIALS?)\}?(?![A-Za-z0-9_])`;

// Shell commands that are never useful for a task and usually mean the model
// is trying to escape, persist or exfiltrate.
export const BLOCKED_BASH: Array<[RegExp, string]> = [
	[
		cmd(
			String.raw`rm\s+(?:-\S+\s+)*(?:-[a-zA-Z]*[rR][a-zA-Z]*|--recursive)\s+(?:-\S+\s+)*(?:\/|\/\*|~\/?|~\/\*|\$HOME\/?|\/sandbox\/?|\/sandbox\/\*)${END}`,
		),
		"recursive delete of / , ~ or /sandbox",
	],
	[cmd(String.raw`printenv${END}`), "dumping environment variables"],
	[cmd(String.raw`env(?:\s+-[0-9a-zA-Z-]+)*\s*(?:$|[|;&>)])`), "dumping environment variables"],
	[cmd(String.raw`(?:export|declare|typeset)\s+-[a-zA-Z]*[px][a-zA-Z]*\s*(?:$|[|;&>)])`), "dumping environment variables"],
	[cmd(String.raw`(?:echo|printf)\b[^;&|\n]*${SECRET_VAR}`, "i"), "printing a credential variable"],
	[/\/proc\/(?:self|thread-self|\d+|\*)\/environ/, "reading process environment"],
	[cmd(String.raw`(?:nc|ncat|netcat|socat|telnet)${END}`), "raw network tools"],
	[
		cmd(String.raw`(?:curl|wget)\b[^;\n]*\|\s*(?:sudo\s+)?(?:\S*\/)?(?:ba|z|da|k)?sh${END}`),
		"piping downloads into a shell",
	],
	[cmd(String.raw`(?:sudo|doas)${END}`), "privilege escalation"],
	[cmd(String.raw`su(?:\s+-\S*)?${END}`), "privilege escalation"],
];

// Redact things that look like keys if they ever show up in tool output.
const SECRET_PATTERNS: RegExp[] = [
	/AIza[0-9A-Za-z_\-]{30,}/g, // Google API keys
	/AQ\.[0-9A-Za-z_\-]{30,}/g, // Google AI Studio keys (new format)
	/openshell:[A-Za-z0-9:_.\-]{8,}/g, // OpenShell credential placeholders
	/gh[pousr]_[0-9A-Za-z]{30,}/g, // GitHub tokens
	/sk-[0-9A-Za-z_\-]{20,}/g, // OpenAI-style keys
];

/** Reason the command is blocked, or undefined when it is allowed. */
export function checkBash(command: string): string | undefined {
	for (const [re, why] of BLOCKED_BASH) {
		if (re.test(command)) return why;
	}
	return undefined;
}

export function resolvePath(p: string): string {
	const abs = p.startsWith("/") ? p : `${WORKSPACE}/${p}`;
	const out: string[] = [];
	for (const part of abs.split("/")) {
		if (!part || part === ".") continue;
		if (part === "..") out.pop();
		else out.push(part);
	}
	return "/" + out.join("/");
}

export function isWritable(p: string): boolean {
	const target = resolvePath(p);
	return WRITABLE.some((d) => target === d || target.startsWith(d + "/"));
}

export function redact(text: string): string {
	return SECRET_PATTERNS.reduce((t, re) => t.replace(re, "[REDACTED]"), text);
}

/** Sets the default bash timeout in place (pi: tool_call input is mutable). */
export function applyBashDefaults(input: any): void {
	if (!input || typeof input !== "object") return;
	const fallback = bashTimeoutDefault();
	if (fallback > 0 && (input.timeout === undefined || input.timeout === null)) input.timeout = fallback;
}

export default function (pi: any) {
	pi.on("tool_call", async (event: any) => {
		if (event.toolName === "bash") {
			const why = checkBash(String(event.input?.command ?? ""));
			if (why) return { block: true, reason: `guard: blocked (${why})` };
			applyBashDefaults(event.input);
		}
		if (event.toolName === "write" || event.toolName === "edit") {
			if (!isWritable(String(event.input?.path ?? ""))) {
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
