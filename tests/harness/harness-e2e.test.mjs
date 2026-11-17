// Offline end-to-end tests: the real harness extensions loaded by the real `pi`
// (local install, same version as the sandbox image), against fake-llm.mjs.
// Covers: extension load (regression risk #1), H1, H4, H5, H6, H7, H10, H11.
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "node:test";
import { havePi, setup, toolResults } from "./lib.mjs";

const skip = havePi() ? false : "pi is not installed";
const KB = 1024;

test("extensions load: guard + subagent register, no extension errors", { skip }, async () => {
	const h = await setup([{ match: "LOADCHECK", steps: [{ text: "ok" }] }]);
	try {
		const r = await h.run("LOADCHECK");
		assert.equal(r.code, 0, r.stderr);
		assert.doesNotMatch(r.stderr, /error|failed|warning/i, `stderr: ${r.stderr}`);
		const req = h.requests().find((q) => q.match === "LOADCHECK");
		assert.ok(req.tools.includes("subagent"), `tools: ${req.tools}`);
		assert.ok(req.tools.includes("bash"));
	} finally {
		h.close();
	}
});

test("H1: bash without timeout gets the default (TQT_BASH_TIMEOUT_S)", { skip }, async () => {
	const h = await setup([
		{ match: "SLEEPY", steps: [{ tool: "bash", args: { command: "sleep 30; echo late" } }, { text: "after" }] },
	]);
	try {
		const r = await h.run("SLEEPY", { TQT_BASH_TIMEOUT_S: "2" });
		assert.equal(r.code, 0, r.stderr);
		const [bash] = toolResults(r.events, "bash");
		assert.ok(bash, "bash tool ran");
		assert.match(bash.text, /timed out/i);
		assert.doesNotMatch(bash.text, /late/);
		assert.ok(r.ms < 25000, `took ${r.ms}ms`);
	} finally {
		h.close();
	}
});

test("H1: guard blocks a dangerous command inside pi", { skip }, async () => {
	const h = await setup([{ match: "DUMPENV", steps: [{ tool: "bash", args: { command: "env | grep KEY" } }, { text: "x" }] }]);
	try {
		const r = await h.run("DUMPENV");
		const [bash] = toolResults(r.events, "bash");
		assert.equal(bash.isError, true);
		assert.match(bash.text, /guard: blocked \(dumping environment variables\)/);
	} finally {
		h.close();
	}
});

test("H1: subagent child timeout -> failed with 'timed out'", { skip }, async () => {
	const h = await setup([
		{
			match: "MAIN_TIMEOUT",
			steps: [{ tool: "subagent", args: { agent: "worker", task: "CHILD_HANGS" } }, { text: "main done" }],
		},
		{ match: "CHILD_HANGS", steps: [{ tool: "bash", args: { command: "sleep 60", timeout: 120 } }, { text: "late" }] },
	]);
	try {
		const r = await h.run("MAIN_TIMEOUT", { TQT_SUBAGENT_TIMEOUT_S: "3" });
		assert.equal(r.code, 0, r.stderr);
		const [sub] = toolResults(r.events, "subagent");
		assert.equal(sub.isError, true);
		assert.match(sub.text, /timed out after 3s/);
		assert.equal(sub.details.results[0].status, "failed");
		assert.ok(r.ms < 40000, `took ${r.ms}ms`);
	} finally {
		h.close();
	}
});

test("H4 + H5: parallel output capped at model size, details slim, updates throttled", { skip }, async () => {
	const names = ["A", "B", "C", "D"];
	const h = await setup([
		{
			match: "MAIN_PARALLEL",
			steps: [
				{ tool: "subagent", args: { tasks: names.map((n) => ({ agent: "scout", task: `SCOUT_${n}` })) } },
				{ text: "main done" },
			],
		},
		...names.map((n) => ({
			match: `SCOUT_${n}`,
			steps: [
				{ tool: "bash", args: { command: "echo listing" } },
				{ tool: "bash", args: { command: "echo more" } },
				{ text: `RESULT_${n}\n{{bytes:120000}}` },
			],
		})),
	]);
	try {
		const r = await h.run("MAIN_PARALLEL");
		assert.equal(r.code, 0, r.stderr);
		const [sub] = toolResults(r.events, "subagent");
		const bytes = Buffer.byteLength(sub.text);
		assert.ok(bytes <= 50 * KB, `parallel tool result ${bytes} bytes > 50KB`);
		for (const n of names) assert.match(sub.text, new RegExp(`RESULT_${n}`), `child ${n} kept in summary`);
		assert.match(sub.text, /Parallel: 4\/4 succeeded/);
		assert.match(sub.text, /Full output: .*subagents\/.*scout\.md/);
		// The main model receives the capped text.
		const next = h.requests().find((q) => q.match === "MAIN_PARALLEL" && q.step === 1);
		assert.ok(next.lastToolBytes <= 50 * KB, `main model got ${next.lastToolBytes} bytes`);
		// Details are display-only copies: no tool results / user messages, bounded size.
		const detailBytes = Buffer.byteLength(JSON.stringify(sub.details));
		assert.ok(detailBytes < 100 * KB, `final details ${detailBytes} bytes`);
		for (const child of sub.details.results) {
			assert.ok(child.messages.every((m) => m.role === "assistant"));
		}
		const updates = r.events.filter((e) => e.type === "tool_execution_update" && e.toolName === "subagent");
		const maxUpdate = Math.max(...updates.map((e) => Buffer.byteLength(JSON.stringify(e))));
		assert.ok(maxUpdate < 100 * KB, `largest update ${maxUpdate} bytes`);
		// Full transcripts are in the artifacts, compact JSON.
		const dir = path.join(h.artifacts, "subagents");
		const json = fs.readdirSync(dir).filter((f) => f.endsWith(".json"));
		assert.equal(json.length, 4);
		const raw = fs.readFileSync(path.join(dir, json[0]), "utf8");
		assert.ok(!raw.includes('\n  "'), "artifact JSON is not pretty-printed");
		assert.ok(JSON.parse(raw).messages.length >= 5, "artifact keeps the full transcript");
	} finally {
		h.close();
	}
});

test("H7: chain {previous} of 200KB does not hit E2BIG and is truncated", { skip }, async () => {
	const h = await setup([
		{
			match: "MAIN_CHAIN",
			steps: [
				{
					tool: "subagent",
					args: {
						chain: [
							{ agent: "scout", task: "STEP_ONE" },
							{ agent: "planner", task: "STEP_TWO uses: {previous}" },
						],
					},
				},
				{ text: "main done" },
			],
		},
		{ match: "STEP_ONE", steps: [{ text: "BIG_START\n{{bytes:200000}}" }] },
		{ match: "STEP_TWO", steps: [{ text: "plan ok" }] },
	]);
	try {
		const r = await h.run("MAIN_CHAIN");
		assert.equal(r.code, 0, r.stderr);
		const [sub] = toolResults(r.events, "subagent");
		assert.equal(sub.isError, false, sub.text);
		assert.equal(sub.text, "plan ok");
		const step2 = h.requests().find((q) => q.match === "STEP_TWO");
		assert.ok(step2, "step 2 reached the model");
		assert.ok(step2.firstUserBytes <= 51 * KB, `step 2 prompt ${step2.firstUserBytes} bytes`);
	} finally {
		h.close();
	}
});

test("H6: child stopReason length -> failed with message", { skip }, async () => {
	const h = await setup([
		{
			match: "MAIN_LENGTH",
			steps: [{ tool: "subagent", args: { agent: "worker", task: "CHILD_CUT" } }, { text: "main done" }],
		},
		{ match: "CHILD_CUT", steps: [{ text: "half an ans", finish: "length" }] },
	]);
	try {
		const r = await h.run("MAIN_LENGTH");
		const [sub] = toolResults(r.events, "subagent");
		assert.equal(sub.isError, true);
		assert.match(sub.text, /output token limit/);
		assert.equal(sub.details.results[0].status, "failed");
	} finally {
		h.close();
	}
});

test("H10: invalid subagent cwd -> clear error, no spawn", { skip }, async () => {
	const h = await setup([
		{
			match: "MAIN_CWD",
			steps: [
				{
					tool: "subagent",
					args: {
						tasks: [
							{ agent: "scout", task: "NEVER_RUNS", cwd: "/definitely/missing" },
							{ agent: "scout", task: "NEVER_RUNS", cwd: "/etc" },
						],
					},
				},
				{ text: "main done" },
			],
		},
		{ match: "NEVER_RUNS", steps: [{ text: "should not run" }] },
	]);
	try {
		const r = await h.run("MAIN_CWD");
		const [sub] = toolResults(r.events, "subagent");
		assert.equal(sub.isError, true);
		assert.match(sub.text, /cwd does not exist: \/definitely\/missing/);
		assert.match(sub.text, /cwd must be inside .*: \/etc/);
		assert.equal(h.requests().filter((q) => q.match === "NEVER_RUNS").length, 0);
	} finally {
		h.close();
	}
});
