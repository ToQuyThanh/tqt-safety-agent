// Tests for harness/_shared/extensions/truncation.ts (issue #10).
// Run: node --test tests/harness/   (node >= 23.6 strips TypeScript types natively)
import assert from "node:assert/strict";
import { test } from "node:test";
import truncation, { truncationNotice } from "../../harness/_shared/extensions/truncation.ts";

test("notice only for assistant messages stopped by length", () => {
	assert.equal(truncationNotice({ role: "assistant", stopReason: "stop" }), null);
	assert.equal(truncationNotice({ role: "user", stopReason: "length" }), null);
	assert.equal(truncationNotice(undefined), null);
	const n = truncationNotice({ role: "assistant", stopReason: "length", usage: { output: 65536 } });
	assert.match(n, /output limit after 65536 output tokens/);
	assert.match(n, /thinking/);
});

test("message_end notifies the TUI, and only when there is one", async () => {
	let handler;
	truncation({ on: (name, fn) => { if (name === "message_end") handler = fn; } });
	assert.ok(handler, "message_end handler registered");
	const seen = [];
	const ui = { notify: (msg, level) => seen.push([level, msg]) };
	await handler({ message: { role: "assistant", stopReason: "length", usage: {} } }, { hasUI: true, ui });
	await handler({ message: { role: "assistant", stopReason: "stop" } }, { hasUI: true, ui });
	await handler({ message: { role: "assistant", stopReason: "length" } }, { hasUI: false, ui });
	assert.equal(seen.length, 1);
	assert.equal(seen[0][0], "warning");
	assert.match(seen[0][1], /^Answer truncated/);
});
