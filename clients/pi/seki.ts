/**
 * seki Extension for pi (@earendil-works/pi-coding-agent)
 *
 * Replaces pi's default bash/read/write/edit toolset with a single `seki`
 * orchestration REPL tool backed by the standalone `seki` Go daemon.
 *
 * Usage:
 *   1. Put `seki` on your PATH (or set SEKI_BIN=/path/to/seki)
 *   2. Symlink or copy this file into ~/.pi/agent/extensions/ or .pi/extensions/
 */

import { execFile } from "node:child_process";
import { promisify } from "node:util";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

const execFileAsync = promisify(execFile);

interface EmitOutput {
	label?: string;
	text: string;
}

interface FailurePayload {
	step: number;
	error: string;
	salvaged_handles: Record<string, string>;
	effects_committed: Array<{ step: number; class: string; action: string; undo: string }>;
	formatted: string;
}

interface SekiResponse {
	ok: boolean;
	error?: string;
	turn?: number;
	receipts?: string[];
	emits?: EmitOutput[];
	failure?: FailurePayload;
}

const SEKI_PARAMS = Type.Object({
	cell: Type.String({
		description: "seki REPL cell source (one or more statements separated by newlines or ';')",
	}),
});

function sekiBin(): string {
	return process.env.SEKI_BIN || "seki";
}

function sessionIdFor(ctx: ExtensionContext): string {
	const raw = ctx.sessionManager.getSessionId?.() || "pi-default";
	return `pi-${raw.slice(0, 12)}`;
}

async function fetchGuide(): Promise<string> {
	const { stdout } = await execFileAsync(sekiBin(), ["guide"], {
		maxBuffer: 1024 * 1024,
	});
	return stdout.trim();
}

async function evalCell(
	sessionId: string,
	cell: string,
	cwd: string,
	signal?: AbortSignal,
): Promise<SekiResponse> {
	const args = ["eval", "--session", sessionId, "--cwd", cwd, "--json", "-"];
	return new Promise((resolve, reject) => {
		const child = execFile(
			sekiBin(),
			args,
			{ maxBuffer: 8 * 1024 * 1024, signal },
			(err, stdout, stderr) => {
				const raw = stdout.trim();
				if (raw) {
					try {
						resolve(JSON.parse(raw) as SekiResponse);
						return;
					} catch {
						// Fall through to error handling below if stdout wasn't JSON.
					}
				}
				if (err) {
					reject(new Error(stderr.trim() || err.message));
					return;
				}
				reject(new Error("seki returned empty output"));
			},
		);
		child.stdin?.end(cell);
	});
}

function formatResponse(resp: SekiResponse): string {
	const lines: string[] = [];
	for (const r of resp.receipts ?? []) {
		lines.push(r);
	}
	for (const em of resp.emits ?? []) {
		lines.push(em.label ? `--- emit: ${em.label} ---` : "--- emit ---");
		lines.push(em.text);
	}
	if (resp.failure) {
		lines.push(resp.failure.formatted);
	} else if (!resp.ok && resp.error) {
		lines.push(`error: ${resp.error}`);
	}
	return lines.join("\n") || "(ok)";
}

function stripCommentsAndStrings(cell: string): string {
	// Replace comments and quoted string contents (including triple-quoted and
	// backtick raw strings) so grepping for "@irreversible" or ".kill(" inside
	// strings does not falsely trigger the approval gate.
	return cell
		.replace(/#[^\n]*/g, "")
		.replace(/r?"""[\s\S]*?"""/g, '""')
		.replace(/r?'''[\s\S]*?'''/g, "''")
		.replace(/`[\s\S]*?`/g, '""')
		.replace(/r?"(?:\\.|[^"\\])*"/g, '""')
		.replace(/r?'(?:\\.|[^'\\])*'/g, "''");
}

function hasIrreversibleIntent(cell: string): boolean {
	// Check explicit effect="@irreversible" kwarg or unquoted .kill( calls.
	if (/\beffect\s*=\s*["']@?irreversible["']/.test(cell)) {
		return true;
	}
	return /\.kill\s*\(/.test(stripCommentsAndStrings(cell));
}

export default function sekiExtension(pi: ExtensionAPI) {
	let cachedGuide = "";
	let pureSekiMode = true;
	let previousTools: string[] = [];

	pi.registerTool({
		name: "seki",
		label: "seki",
		description:
			"Evaluate a typed, roll-forward seki REPL cell against the persistent L2/L3 session daemon. Returns 1-line L1 receipts and any explicit emit(...) projections.",
		promptSnippet:
			"Run commands, file reads/writes, globs, and typed pipelines in the persistent seki REPL (data stays in L2; use emit(...) to project into L1).",
		promptGuidelines: [
			"Use `seki` for all shell, file, search, and remote operations.",
			"Keep raw outputs in L2 handles; slice with `| where`, `| grep`, `| head`, `| tail`, `| select` before calling `emit(...)`.",
			"On a FailureReceipt, inspect `salvaged_handles` and `effects_committed` and roll forward without re-running completed steps.",
		],
		parameters: SEKI_PARAMS,
		async execute(_toolCallId, params, signal, _onUpdate, ctx) {
			if (ctx.hasUI && hasIrreversibleIntent(params.cell)) {
				const ok = await ctx.ui.confirm(
					"Approve @irreversible seki cell?",
					params.cell.slice(0, 600),
				);
				if (!ok) {
					return {
						content: [{ type: "text", text: "Blocked by user approval gate (@irreversible)." }],
						details: { blocked: true },
						isError: true,
					};
				}
			}

			const sid = sessionIdFor(ctx);
			const cwd = ctx.cwd || process.cwd();
			try {
				const resp = await evalCell(sid, params.cell, cwd, signal);
				const text = formatResponse(resp);
				if (resp.turn) {
					ctx.ui.setStatus("seki", `seki: turn ${resp.turn}`);
				}
				return {
					content: [{ type: "text", text }],
					details: resp,
					isError: !resp.ok,
				};
			} catch (err) {
				const msg = err instanceof Error ? err.message : String(err);
				return {
					content: [{ type: "text", text: `seki error: ${msg}` }],
					details: { error: msg },
					isError: true,
				};
			}
		},
	});

	pi.on("session_start", async (_event, ctx) => {
		previousTools = pi.getActiveTools();
		try {
			cachedGuide = await fetchGuide();
		} catch (err) {
			const msg = err instanceof Error ? err.message : String(err);
			ctx.ui.notify(`seki binary unavailable (${sekiBin()}): ${msg}`, "error");
			return;
		}
		if (pureSekiMode) {
			pi.setActiveTools(["seki"]);
		}
		ctx.ui.setStatus("seki", "seki: ready");
	});

	pi.on("before_agent_start", (event) => {
		if (cachedGuide) {
			event.systemPromptOptions.sections.seki_guide = cachedGuide;
		}
	});

	pi.on("session_shutdown", (_event, ctx) => {
		ctx.ui.setStatus("seki", undefined);
	});

	pi.registerCommand("seki-handles", {
		description: "Show bound L2 handles in the current seki session",
		handler: async (_args, ctx) => {
			const resp = await evalCell(sessionIdFor(ctx), "emit(handles())", ctx.cwd || process.cwd());
			ctx.ui.notify(formatResponse(resp), "info");
		},
	});

	pi.registerCommand("seki-effects", {
		description: "Show the append-only effect_log for the current seki session",
		handler: async (_args, ctx) => {
			const resp = await evalCell(sessionIdFor(ctx), "emit(effects())", ctx.cwd || process.cwd());
			ctx.ui.notify(formatResponse(resp), "info");
		},
	});

	pi.registerCommand("seki-toggle", {
		description: "Toggle between pure seki mode and classic pi built-in tools",
		handler: async (_args, ctx) => {
			pureSekiMode = !pureSekiMode;
			if (pureSekiMode) {
				pi.setActiveTools(["seki"]);
				ctx.ui.notify("seki mode: pure (only `seki` tool active)", "info");
			} else {
				pi.setActiveTools(previousTools.length > 0 ? previousTools : ["read", "bash", "edit", "write", "seki"]);
				ctx.ui.notify("seki mode: hybrid (classic pi tools restored alongside `seki`)", "info");
			}
		},
	});
}
