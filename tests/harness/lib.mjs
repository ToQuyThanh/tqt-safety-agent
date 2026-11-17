// Offline end-to-end helpers: run the real harness (harness/_shared + profile) in the
// locally installed `pi` against the scripted fake provider in fake-llm.mjs.
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
export const REPO = path.resolve(HERE, "..", "..");
// TQT_HARNESS_DIR: test another harness tree (e.g. `git archive` of an older commit).
const HARNESS = process.env.TQT_HARNESS_DIR ?? path.join(REPO, "harness");

export function havePi() {
	return spawnSync("pi", ["--version"], { encoding: "utf8" }).status === 0;
}

function copyDir(src, dst) {
	fs.cpSync(src, dst, { recursive: true });
}

/**
 * Builds an agent dir like the orchestrator does (_shared, then the profile overlay),
 * points every model at the fake provider and starts the fake server.
 */
export async function setup(script, profile = "default") {
	const root = fs.mkdtempSync(path.join(os.tmpdir(), "tqt-harness-test-"));
	const agentDir = path.join(root, "agent");
	const cwd = path.join(root, "work");
	const artifacts = path.join(root, "artifacts");
	fs.mkdirSync(cwd, { recursive: true });
	fs.mkdirSync(artifacts, { recursive: true });
	copyDir(path.join(HARNESS, "_shared"), agentDir);
	const overlay = path.join(HARNESS, profile);
	for (const name of fs.readdirSync(overlay)) {
		if (name === "profile.json") continue; // not pushed into the sandbox
		copyDir(path.join(overlay, name), path.join(agentDir, name));
	}
	// Agents pinned to a real provider (scout -> deepseek) inherit the task model,
	// exactly like the orchestrator does for a provider without a key.
	const agentsDir = path.join(agentDir, "agents");
	for (const f of fs.readdirSync(agentsDir)) {
		const p = path.join(agentsDir, f);
		fs.writeFileSync(p, fs.readFileSync(p, "utf8").replace(/^model:.*\n/m, ""));
	}

	const scriptPath = path.join(root, "script.json");
	const portFile = path.join(root, "port");
	const requestLog = path.join(root, "requests.jsonl");
	fs.writeFileSync(scriptPath, JSON.stringify(script));
	const server = spawn(process.execPath, [path.join(HERE, "fake-llm.mjs"), scriptPath, portFile, requestLog], {
		stdio: "ignore",
	});
	for (let i = 0; i < 100 && !fs.existsSync(portFile); i++) await new Promise((r) => setTimeout(r, 50));
	const port = fs.readFileSync(portFile, "utf8").trim();
	fs.writeFileSync(
		path.join(agentDir, "models.json"),
		JSON.stringify({
			providers: {
				fake: {
					baseUrl: `http://127.0.0.1:${port}/v1`,
					api: "openai-completions",
					apiKey: "fake",
					models: [{ id: "fake-model", name: "Fake" }],
				},
			},
		}),
	);

	return {
		root,
		agentDir,
		cwd,
		artifacts,
		requests() {
			if (!fs.existsSync(requestLog)) return [];
			return fs
				.readFileSync(requestLog, "utf8")
				.split("\n")
				.filter(Boolean)
				.map((l) => JSON.parse(l));
		},
		/** Runs `pi --mode json` like the orchestrator; resolves {code, stdout, stderr, events, ms}. */
		run(prompt, env = {}, timeoutMs = 120000) {
			return new Promise((resolve) => {
				const started = Date.now();
				const child = spawn(
					"pi",
					["--mode", "json", "-p", "--no-session", "--model", "fake/fake-model", prompt],
					{
						cwd,
						env: {
							...process.env,
							PI_CODING_AGENT_DIR: agentDir,
							PI_OFFLINE: "1",
							TQT_ARTIFACT_DIR: artifacts,
							TQT_SUBAGENT_DEPTH: "0",
							...env,
						},
						stdio: ["ignore", "pipe", "pipe"],
					},
				);
				let stdout = "";
				let stderr = "";
				child.stdout.on("data", (d) => (stdout += d));
				child.stderr.on("data", (d) => (stderr += d));
				const timer = setTimeout(() => child.kill("SIGKILL"), timeoutMs);
				child.on("close", (code) => {
					clearTimeout(timer);
					const events = stdout
						.split("\n")
						.filter(Boolean)
						.map((l) => {
							try {
								return JSON.parse(l);
							} catch {
								return { type: "unparsed", line: l };
							}
						});
					resolve({ code, stdout, stderr, events, ms: Date.now() - started });
				});
			});
		},
		close() {
			server.kill();
			fs.rmSync(root, { recursive: true, force: true });
		},
	};
}

/** Text of every toolResult message for `toolName` in an event list. */
export function toolResults(events, toolName) {
	return events
		.filter((e) => e.type === "tool_execution_end" && e.toolName === toolName)
		.map((e) => ({
			isError: e.isError,
			text: (e.result?.content ?? []).map((c) => c.text ?? "").join(""),
			details: e.result?.details,
		}));
}
