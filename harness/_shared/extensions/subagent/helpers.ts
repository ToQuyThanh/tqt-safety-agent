/**
 * Pure helpers for the subagent extension (no pi imports, so
 * tests/harness/subagent-helpers.test.mjs can load this file with plain node).
 * pi loads only index.ts from this directory; this file is imported by it.
 */

import * as fs from "node:fs";
import * as path from "node:path";

/** Positive number from an env var, or the fallback when unset/invalid. 0 is allowed (= disabled). */
export function envSeconds(name: string, fallback: number): number {
	const raw = process.env[name];
	if (raw === undefined || raw.trim() === "") return fallback;
	const value = Number(raw);
	return Number.isFinite(value) && value >= 0 ? value : fallback;
}

/** Appends a chunk and keeps only the last `keep` characters (bounded stderr while streaming). */
export function appendCapped(current: string, chunk: string, keep: number): string {
	const next = current + chunk;
	return next.length > keep ? next.slice(next.length - keep) : next;
}

/** Random delay in [0, maxMs) so parallel children do not hit the provider at the same instant. */
export function staggerDelayMs(maxMs: number, random: () => number = Math.random): number {
	if (maxMs <= 0) return 0;
	return Math.floor(random() * maxMs);
}

/** Resolves after `ms`, or early (false) when the signal aborts. */
export function sleep(ms: number, signal?: AbortSignal): Promise<boolean> {
	if (ms <= 0) return Promise.resolve(!signal?.aborted);
	return new Promise((resolve) => {
		if (signal?.aborted) return resolve(false);
		const timer = setTimeout(() => {
			signal?.removeEventListener("abort", onAbort);
			resolve(true);
		}, ms);
		const onAbort = () => {
			clearTimeout(timer);
			resolve(false);
		};
		signal?.addEventListener("abort", onAbort, { once: true });
	});
}

/**
 * Rate limits `fn`: at most one call per `intervalMs`. A skipped call is delivered
 * once at the end of the interval (trailing), `flush()` delivers immediately and
 * `cancel()` drops the pending trailing call.
 */
export function createThrottle(fn: () => void, intervalMs: number, now: () => number = Date.now) {
	let last = Number.NEGATIVE_INFINITY;
	let timer: ReturnType<typeof setTimeout> | undefined;
	const fire = () => {
		timer = undefined;
		last = now();
		fn();
	};
	return {
		call() {
			const wait = last + intervalMs - now();
			if (wait <= 0) {
				if (timer) clearTimeout(timer);
				fire();
			} else if (!timer) {
				timer = setTimeout(fire, wait);
			}
		},
		flush() {
			if (timer) clearTimeout(timer);
			fire();
		},
		cancel() {
			if (timer) clearTimeout(timer);
			timer = undefined;
		},
	};
}

/**
 * Checks a subagent working directory: it must exist, be a directory and lie under
 * one of `roots` (after resolving symlinks). Returns an error message or undefined.
 */
export function validateCwd(cwd: string, roots: string[]): string | undefined {
	let real: string;
	try {
		real = fs.realpathSync(cwd);
	} catch {
		return `Subagent cwd does not exist: ${cwd}`;
	}
	try {
		if (!fs.statSync(real).isDirectory()) return `Subagent cwd is not a directory: ${cwd}`;
	} catch {
		return `Subagent cwd is not accessible: ${cwd}`;
	}
	const realRoots = roots.map((root) => {
		try {
			return fs.realpathSync(root);
		} catch {
			return path.resolve(root);
		}
	});
	const inside = realRoots.some((root) => real === root || real.startsWith(root.endsWith("/") ? root : `${root}/`));
	if (!inside) return `Subagent cwd must be inside ${roots.join(" or ")}: ${cwd}`;
	return undefined;
}

/** Truncates a string to at most `maxBytes` UTF-8 bytes (no notice). */
export function sliceBytes(text: string, maxBytes: number): string {
	if (Buffer.byteLength(text, "utf8") <= maxBytes) return text;
	let out = Buffer.from(text, "utf8").subarray(0, Math.max(0, maxBytes)).toString("utf8");
	// A cut inside a multi-byte character decodes to U+FFFD; drop it.
	while (out.endsWith("�")) out = out.slice(0, -1);
	return out;
}

/** Shortens long strings inside tool-call arguments (e.g. write content) for display-only copies. */
export function shrinkArgs(args: unknown, maxChars: number): Record<string, unknown> {
	if (!args || typeof args !== "object") return {};
	const out: Record<string, unknown> = {};
	for (const [key, value] of Object.entries(args as Record<string, unknown>)) {
		if (typeof value === "string") out[key] = value.length > maxChars ? `${value.slice(0, maxChars)}...` : value;
		else if (typeof value === "number" || typeof value === "boolean" || value === null) out[key] = value;
		else {
			const json = JSON.stringify(value) ?? "";
			out[key] = json.length > maxChars ? `${json.slice(0, maxChars)}...` : value;
		}
	}
	return out;
}

/** Minimal message shape the renderer reads (assistant text + tool calls). */
type SlimPart = { type: "text"; text: string } | { type: "toolCall"; id?: string; name: string; arguments: Record<string, unknown> };
type AnyMessage = { role: string; content?: unknown; [k: string]: unknown };

/**
 * Display-only copy of a child transcript for tool details: keeps assistant text and
 * tool calls (the renderer shows those), drops user/tool-result messages, thinking
 * and usage blobs. Only the last `maxMessages` assistant messages are kept, tool-call
 * arguments are shortened, and texts are capped at `maxTextBytes` except the final
 * text, which is capped at `maxFinalBytes`.
 * The full transcript lives in $TQT_ARTIFACT_DIR/subagents/<run>.json.
 */
export function slimMessages(
	messages: AnyMessage[],
	opts: { maxMessages: number; maxTextBytes: number; maxFinalBytes: number; maxArgChars: number },
): AnyMessage[] {
	const assistants = messages.filter((m) => m.role === "assistant");
	const kept = assistants.slice(-opts.maxMessages);
	return kept.map((m, i) => {
		const isLast = i === kept.length - 1;
		const parts: SlimPart[] = [];
		for (const part of Array.isArray(m.content) ? (m.content as any[]) : []) {
			if (part?.type === "text" && typeof part.text === "string") {
				parts.push({ type: "text", text: sliceBytes(part.text, isLast ? opts.maxFinalBytes : opts.maxTextBytes) });
			} else if (part?.type === "toolCall") {
				parts.push({
					type: "toolCall",
					id: part.id,
					name: String(part.name ?? ""),
					arguments: shrinkArgs(part.arguments, opts.maxArgChars),
				});
			}
		}
		return { role: "assistant", content: parts, stopReason: m.stopReason, model: m.model };
	});
}

/** Splits a byte/line budget evenly between `parts` outputs, with a floor so each keeps something. */
export function shareBudget(totalBytes: number, totalLines: number, parts: number, reserveBytes: number) {
	const n = Math.max(1, parts);
	return {
		maxBytes: Math.max(1024, Math.floor((totalBytes - reserveBytes) / n)),
		maxLines: Math.max(20, Math.floor(totalLines / n) - 4),
	};
}
