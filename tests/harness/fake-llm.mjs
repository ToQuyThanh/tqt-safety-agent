// Scripted OpenAI-compatible chat completions server for offline harness tests.
//
// Usage: node fake-llm.mjs <script.json> <port-file> [request-log.jsonl]
//
// script.json: [{ "match": "<substring of the first user message>", "steps": [step, ...] }]
// A step is chosen by the number of assistant messages already in the request:
//   { "text": "..." }                      plain answer (finish_reason stop)
//   { "text": "...", "finish": "length" }  answer cut by max tokens
//   { "tool": "bash", "args": {...} }      one tool call (finish_reason tool_calls)
// Text placeholders: {{bytes:N}} -> N bytes of filler, {{last_tool}} -> last tool result.
// Every request is appended to the log as {match, step, bytes, firstUserBytes, lastToolBytes, lastTool, tools}.
import fs from "node:fs";
import http from "node:http";

const [scriptPath, portFile, logPath] = process.argv.slice(2);
const script = JSON.parse(fs.readFileSync(scriptPath, "utf8"));

function textOf(content) {
	if (typeof content === "string") return content;
	if (Array.isArray(content)) return content.map((c) => (typeof c === "string" ? c : (c.text ?? ""))).join("");
	return "";
}

function expand(text, lastTool) {
	return text
		.replace(/\{\{bytes:(\d+)\}\}/g, (_m, n) => {
			const line = "filler line 0123456789 abcdefghijklmnopqrstuvwxyz\n";
			return line.repeat(Math.ceil(Number(n) / line.length)).slice(0, Number(n));
		})
		.replace(/\{\{last_tool\}\}/g, lastTool);
}

const server = http.createServer((req, res) => {
	let body = "";
	req.on("data", (d) => (body += d));
	req.on("end", () => {
		let request;
		try {
			request = JSON.parse(body);
		} catch {
			res.writeHead(400).end();
			return;
		}
		const messages = request.messages ?? [];
		const firstUser = textOf(messages.find((m) => m.role === "user")?.content);
		const assistantCount = messages.filter((m) => m.role === "assistant").length;
		const toolMessages = messages.filter((m) => m.role === "tool");
		const lastTool = textOf(toolMessages.at(-1)?.content);
		const entry = script.find((s) => firstUser.includes(s.match));
		const step = entry?.steps[Math.min(assistantCount, entry.steps.length - 1)] ?? { text: "no script matched" };
		if (logPath) {
			fs.appendFileSync(
				logPath,
				JSON.stringify({
					match: entry?.match ?? null,
					step: assistantCount,
					bytes: Buffer.byteLength(body),
					firstUserBytes: Buffer.byteLength(firstUser),
					lastToolBytes: Buffer.byteLength(lastTool),
					lastTool: lastTool.slice(0, 2000),
					tools: (request.tools ?? []).map((t) => t.function?.name ?? t.name),
				}) + "\n",
			);
		}

		res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
		const chunk = (delta, finish = null) =>
			res.write(
				`data: ${JSON.stringify({
					id: "fake",
					object: "chat.completion.chunk",
					created: 0,
					model: request.model,
					choices: [{ index: 0, delta, finish_reason: finish }],
				})}\n\n`,
			);
		if (step.tool) {
			chunk({
				role: "assistant",
				tool_calls: [
					{
						index: 0,
						id: `call_${assistantCount}`,
						type: "function",
						function: { name: step.tool, arguments: JSON.stringify(step.args ?? {}) },
					},
				],
			});
			chunk({}, "tool_calls");
		} else {
			chunk({ role: "assistant", content: expand(step.text ?? "", lastTool) });
			chunk({}, step.finish ?? "stop");
		}
		res.write(
			`data: ${JSON.stringify({
				id: "fake",
				object: "chat.completion.chunk",
				created: 0,
				model: request.model,
				choices: [],
				usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
			})}\n\n`,
		);
		res.end("data: [DONE]\n\n");
	});
});

server.listen(0, "127.0.0.1", () => {
	fs.writeFileSync(portFile, String(server.address().port));
});
