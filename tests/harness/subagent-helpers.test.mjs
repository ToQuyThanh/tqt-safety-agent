// Unit tests for harness/_shared/extensions/subagent/helpers.ts (H3, H5, H10, H11).
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import {
	appendCapped,
	createThrottle,
	envSeconds,
	shareBudget,
	sliceBytes,
	slimMessages,
	staggerDelayMs,
	validateCwd,
} from "../../harness/_shared/extensions/subagent/helpers.ts";

test("H11: appendCapped keeps only the tail", () => {
	let s = "";
	for (let i = 0; i < 1000; i++) s = appendCapped(s, "x".repeat(100), 20 * 1024);
	assert.equal(s.length, 20 * 1024);
	assert.equal(appendCapped("ab", "cd", 3), "bcd");
});

test("H3: stagger delay within [0, max)", () => {
	assert.equal(staggerDelayMs(1500, () => 0), 0);
	assert.equal(staggerDelayMs(1500, () => 0.999999), 1499);
	assert.equal(staggerDelayMs(0), 0);
	for (let i = 0; i < 100; i++) {
		const d = staggerDelayMs(1500);
		assert.ok(d >= 0 && d < 1500);
	}
});

test("envSeconds: default, override, 0, invalid", () => {
	const k = "TQT_TEST_ENV_SECONDS";
	delete process.env[k];
	assert.equal(envSeconds(k, 900), 900);
	process.env[k] = "30";
	assert.equal(envSeconds(k, 900), 30);
	process.env[k] = "0";
	assert.equal(envSeconds(k, 900), 0);
	process.env[k] = "abc";
	assert.equal(envSeconds(k, 900), 900);
	delete process.env[k];
});

test("H5: throttle emits at most once per interval, trailing call, flush, cancel", async () => {
	let calls = 0;
	const t = createThrottle(() => calls++, 100);
	for (let i = 0; i < 50; i++) t.call();
	assert.equal(calls, 1, "leading call only");
	await new Promise((r) => setTimeout(r, 150));
	assert.equal(calls, 2, "one trailing call");
	t.flush();
	assert.equal(calls, 3);
	t.call();
	t.cancel();
	await new Promise((r) => setTimeout(r, 150));
	assert.equal(calls, 3, "cancelled trailing call never fires");
});

test("H5: slimMessages keeps assistant text/tool calls only, bounded", () => {
	const big = "y".repeat(100 * 1024);
	const messages = [];
	for (let i = 0; i < 30; i++) {
		messages.push({ role: "user", content: [{ type: "text", text: big }] });
		messages.push({
			role: "assistant",
			content: [
				{ type: "thinking", thinking: big },
				{ type: "text", text: big },
				{ type: "toolCall", id: `c${i}`, name: "write", arguments: { path: "a.txt", content: big } },
			],
			usage: { input: 1 },
			stopReason: "toolUse",
		});
		messages.push({ role: "toolResult", content: [{ type: "text", text: big }] });
	}
	const slim = slimMessages(messages, { maxMessages: 12, maxTextBytes: 2048, maxFinalBytes: 16384, maxArgChars: 200 });
	assert.equal(slim.length, 12);
	assert.ok(slim.every((m) => m.role === "assistant"));
	assert.ok(slim.every((m) => m.content.every((p) => p.type === "text" || p.type === "toolCall")));
	const size = Buffer.byteLength(JSON.stringify(slim));
	assert.ok(size < 64 * 1024, `slim size ${size}`);
	assert.equal(Buffer.byteLength(slim.at(-1).content[0].text), 16384, "final text keeps 16KB");
	assert.equal(slim[0].content[1].arguments.path, "a.txt");
});

test("H4: shareBudget splits the model cap between children", () => {
	const b = shareBudget(50 * 1024, 2000, 4, 1024);
	assert.ok(b.maxBytes * 4 + 1024 <= 50 * 1024);
	assert.ok(b.maxLines * 4 <= 2000);
	assert.ok(shareBudget(50 * 1024, 2000, 100, 1024).maxBytes >= 1024, "floor");
});

test("sliceBytes never splits a multi-byte character", () => {
	const s = "ẞ".repeat(10); // 3 bytes each
	const out = sliceBytes(s, 10);
	assert.equal(out, "ẞ".repeat(3));
});

test("H10: validateCwd", () => {
	const root = fs.mkdtempSync(path.join(os.tmpdir(), "tqt-cwd-"));
	const sub = path.join(root, "a");
	fs.mkdirSync(sub);
	fs.writeFileSync(path.join(root, "f"), "");
	try {
		assert.equal(validateCwd(sub, [root]), undefined);
		assert.equal(validateCwd(root, [root]), undefined);
		assert.match(validateCwd(path.join(root, "missing"), [root]), /does not exist/);
		assert.match(validateCwd(path.join(root, "f"), [root]), /not a directory/);
		assert.match(validateCwd("/etc", [root]), /must be inside/);
		assert.match(validateCwd(`${root}-other`, [root]) ?? "", /does not exist|must be inside/);
		fs.symlinkSync("/etc", path.join(root, "link"));
		assert.match(validateCwd(path.join(root, "link"), [root]), /must be inside/, "symlink escape");
	} finally {
		fs.rmSync(root, { recursive: true, force: true });
	}
});
