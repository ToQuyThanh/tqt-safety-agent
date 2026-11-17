// Explains a truncated answer (stopReason "length") in the TUI. pi itself only shows
// "Response was truncated before completion.", and Gemini 4 thinking shares the output
// budget (maxTokens in models.json), so a long reasoning turn can end before any answer.
//
// No imports on purpose: the file must load without resolving pi's packages
// (tests/harness/truncation.test.mjs imports it directly with plain node).

export function truncationNotice(message: any): string | null {
	if (!message || message.role !== "assistant" || message.stopReason !== "length") return null;
	const out = Number(message.usage?.output ?? 0);
	const used = out > 0 ? ` after ${out} output tokens` : "";
	return (
		`Answer truncated: the model hit its output limit${used} (thinking counts toward it). ` +
		"Try a lower thinking level (/thinking or --thinking low), ask for the answer in parts, " +
		"or switch model (/model)."
	);
}

export default function (pi: any) {
	pi.on("message_end", async (event: any, ctx: any) => {
		const notice = truncationNotice(event?.message);
		if (notice && ctx?.hasUI && ctx.ui?.notify) ctx.ui.notify(notice, "warning");
	});
}
