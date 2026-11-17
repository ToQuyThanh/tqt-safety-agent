// Measures the main agent's event stream for a 4-scout parallel run with large
// child transcripts (H4/H5). Compare harness trees:
//   node tests/harness/measure-events.mjs                         # working tree
//   TQT_HARNESS_DIR=/path/to/old/harness node tests/harness/measure-events.mjs
import { setup, toolResults } from "./lib.mjs";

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
			...Array.from({ length: 6 }, (_, i) => ({ tool: "bash", args: { command: `head -c 20000 /dev/zero | tr '\\0' x; echo ${i}` } })),
			{ text: `RESULT_${n}\n{{bytes:60000}}` },
		],
	})),
]);
try {
	const r = await h.run("MAIN_PARALLEL");
	const updates = r.events.filter((e) => e.type === "tool_execution_update" && e.toolName === "subagent");
	const [sub] = toolResults(r.events, "subagent");
	const next = h.requests().find((q) => q.match === "MAIN_PARALLEL" && q.step === 1);
	const kb = (n) => `${(n / 1024).toFixed(1)} KB`;
	console.log(`harness:                      ${process.env.TQT_HARNESS_DIR ?? "working tree"}`);
	console.log(`exit code:                    ${r.code}`);
	console.log(`events.jsonl (main agent):    ${kb(Buffer.byteLength(r.stdout))}`);
	console.log(`subagent update events:       ${updates.length}`);
	console.log(`largest update event:         ${kb(Math.max(0, ...updates.map((e) => Buffer.byteLength(JSON.stringify(e)))))}`);
	console.log(`final tool details:           ${kb(Buffer.byteLength(JSON.stringify(sub?.details ?? {})))}`);
	console.log(`tool result text to model:    ${kb(next?.lastToolBytes ?? 0)}`);
} finally {
	h.close();
}
