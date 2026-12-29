/**
 * seki Extension for pi (@earendil-works/pi-coding-agent)
 *
 * Replaces pi's default bash/read/write/edit toolset with a single `seki`
 * orchestration REPL tool backed by the standalone `seki` Go daemon.
 *
 * Supports bili-style chapter range compaction via pi's native `context_edit`
 * boundary drafts:
 *   - Model calls `compact("summary")` or `compact("merged", from="s2")` inside seki
 *   - User runs `/seki-compact [all | sN] [-- summary]` in pi
 *
 * Usage:
 *   1. Put `seki` on your PATH (or set SEKI_BIN=/path/to/seki)
 *   2. Symlink or copy this file into ~/.pi/agent/extensions/ or .pi/extensions/
 */

import { execFile } from "node:child_process";
import { promisify } from "node:util";
import type {
	ExtensionAPI,
	ExtensionContext,
	ProjectedSessionEntry,
	SessionBoundaryDraft,
} from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

const execFileAsync = promisify(execFile);

interface EmitOutput {
	label?: string;
	text: string;
}

interface CompactionDirective {
	id: string;
	from_summary?: string;
	from_turn: number;
	to_turn: number;
	summary: string;
}

interface QueuedCompaction extends CompactionDirective {
	keepLastTurn?: boolean;
	fromAll?: boolean;
}

interface SummaryEntryRecord {
	id: string;
	entryId: string;
	from_summary?: string;
	from_turn: number;
	to_turn: number;
	summary: string;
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
	compactions?: CompactionDirective[];
	failure?: FailurePayload;
}

const SEKI_PARAMS = Type.Object({
	cell: Type.String({
		description: "seki REPL cell source (one or more statements separated by newlines or ';')",
	}),
});

const SEKI_SUMMARY_ENTRY_TYPE = "seki_summary";

function sekiBin(): string {
	return process.env.SEKI_BIN || "seki";
}

function sessionIdFor(ctx: ExtensionContext): string {
	const raw = ctx.sessionManager.getSessionId?.() || "pi-default";
	return `pi-${raw.slice(0, 12)}`;
}

async function fetchGuide(): Promise<string> {
	const [{ stdout: guideOut }, toolsLine] = await Promise.all([
		execFileAsync(sekiBin(), ["guide"], { maxBuffer: 1024 * 1024 }),
		execFileAsync(sekiBin(), ["tools", "--brief"], { maxBuffer: 64 * 1024 })
			.then((r) => r.stdout.trim())
			.catch(() => ""),
	]);
	const guide = guideOut.trim();
	return toolsLine ? `${guide}\n\n${toolsLine}` : guide;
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
	const cleaned = stripCommentsAndStrings(cell);
	return /@irreversible\b/.test(cleaned) || /\.kill\s*\(/.test(cleaned);
}

function formatSummaryBanner(c: CompactionDirective): string {
	const range = c.from_summary
		? `${c.from_summary}..turn ${c.to_turn}`
		: `turns ${c.from_turn}..${c.to_turn}`;
	return `[seki summary ${c.id} (${range})]\n${c.summary}\n(Use l3.search(...) or l3.zoom(${c.from_turn}, ${c.to_turn}) if exact raw details are ever needed.)`;
}

function escapeSekiString(s: string): string {
	return JSON.stringify(s);
}

/**
 * Resolve the active session entries covered by a chapter compaction and emit
 * pi-native `context_edit` drafts plus a persisted `seki_summary` marker.
 *
 * - Default (`from_summary` empty, `!fromAll`): starts strictly after the
 *   latest live summary entry so earlier summaries stay byte-identical for
 *   KV-cache prefix reuse.
 * - `from_summary` set (e.g. `"s2"`): starts AT that summary entry, rolling up
 *   `s2..sN` + subsequent turns into the new summary while leaving `s1` intact.
 * - `fromAll`: starts at the very first active message entry.
 */
function isEditableEntry(e: ProjectedSessionEntry): boolean {
	if (e.messages.length === 0) return false;
	if (e.sourceEntry.type === "custom_message") return true;
	if (e.sourceEntry.type === "message") {
		const role = e.sourceEntry.message.role;
		return role === "user" || role === "assistant" || role === "toolResult";
	}
	return false;
}

function buildCompactionDrafts(
	contextEntries: ProjectedSessionEntry[],
	directive: QueuedCompaction,
	excludeEntryIds: Set<string>,
	summaryEntryIds: Map<string, string>,
	orderedSummaries: string[],
): { drafts: SessionBoundaryDraft[]; summaryEntryId?: string } {
	const candidates = contextEntries.filter(
		(e) => isEditableEntry(e) && !excludeEntryIds.has(e.sourceEntry.id),
	);
	if (candidates.length === 0) {
		return { drafts: [] };
	}

	// Optional tail preservation for user `/seki-compact`: keep the last real user
	// message and its following assistant/toolResult entries intact.
	let endExclusive = candidates.length;
	let droppedCompactPromptId = "";
	if (directive.keepLastTurn) {
		// If triggered via `/seki-compact` prompt, exclude the synthetic compact prompt
		// itself from "last real user turn" calculation and drop it cleanly.
		let searchFrom = candidates.length - 1;
		const lastMsg = candidates[searchFrom]?.messages[0];
		if (
			lastMsg &&
			lastMsg.role === "user" &&
			typeof lastMsg.content === "string" &&
			lastMsg.content.startsWith("[seki-compact]")
		) {
			droppedCompactPromptId = candidates[searchFrom].sourceEntry.id;
			searchFrom--;
		}
		for (let i = searchFrom; i >= 0; i--) {
			const msg = candidates[i].messages[0];
			if (msg && msg.role === "user") {
				endExclusive = i;
				break;
			}
		}
	}
	if (endExclusive <= 0) {
		return { drafts: [] };
	}

	let startIdx = 0;
	if (directive.fromAll || (directive.from_summary === "" && directive.from_turn === 1 && orderedSummaries.length > 0)) {
		startIdx = 0;
	} else if (directive.from_summary) {
		const targetId = summaryEntryIds.get(directive.from_summary.toLowerCase());
		if (targetId) {
			const idx = candidates.findIndex((e) => e.sourceEntry.id === targetId);
			if (idx >= 0) {
				startIdx = idx;
			}
		}
	} else if (orderedSummaries.length > 0) {
		// Default: keep all existing summaries untouched; compact strictly after the latest one.
		for (let i = orderedSummaries.length - 1; i >= 0; i--) {
			const lastId = summaryEntryIds.get(orderedSummaries[i]);
			if (!lastId) continue;
			const idx = candidates.findIndex((e) => e.sourceEntry.id === lastId);
			if (idx >= 0) {
				startIdx = idx + 1;
				break;
			}
		}
	}

	if (startIdx >= endExclusive) {
		return { drafts: [] };
	}

	const slice = candidates.slice(startIdx, endExclusive);
	const firstId = slice[0].sourceEntry.id;
	const drafts: SessionBoundaryDraft[] = [
		{
			type: "context_edit",
			targetId: firstId,
			replacement: { content: formatSummaryBanner(directive) },
		},
	];
	const droppedIds = new Set<string>();
	for (let i = 1; i < slice.length; i++) {
		const dropId = slice[i].sourceEntry.id;
		droppedIds.add(dropId);
		drafts.push({
			type: "context_edit",
			targetId: dropId,
			replacement: null,
		});
	}
	if (droppedCompactPromptId && !droppedIds.has(droppedCompactPromptId) && droppedCompactPromptId !== firstId) {
		drafts.push({
			type: "context_edit",
			targetId: droppedCompactPromptId,
			replacement: null,
		});
	}

	// Update in-memory summary index: drop any summaries superseded inside [startIdx..endExclusive).
	const supersededIds = new Set<string>([firstId, ...droppedIds]);
	for (let i = orderedSummaries.length - 1; i >= 0; i--) {
		const sid = orderedSummaries[i];
		const eid = summaryEntryIds.get(sid);
		if (eid && supersededIds.has(eid)) {
			orderedSummaries.splice(i, 1);
		}
	}
	const normId = directive.id.toLowerCase();
	summaryEntryIds.set(normId, firstId);
	orderedSummaries.push(normId);

	const rec: SummaryEntryRecord = {
		id: directive.id,
		entryId: firstId,
		from_summary: directive.from_summary,
		from_turn: directive.from_turn,
		to_turn: directive.to_turn,
		summary: directive.summary,
	};
	drafts.push({
		type: "custom",
		customType: SEKI_SUMMARY_ENTRY_TYPE,
		data: rec,
	});

	return { drafts, summaryEntryId: firstId };
}

export default function sekiExtension(pi: ExtensionAPI) {
	let cachedGuide = "";
	let pureSekiMode = true;
	let previousTools: string[] = [];
	const summaryEntryIds = new Map<string, string>();
	const orderedSummaries: string[] = [];
	const pendingCompactions: QueuedCompaction[] = [];
	let pendingUserCompactOpts: { keepLastTurn: boolean; fromAll: boolean } | null = null;

	function restoreSummariesFromSession(ctx: ExtensionContext) {
		summaryEntryIds.clear();
		orderedSummaries.length = 0;
		const branch = ctx.sessionManager.getBranch?.() ?? [];
		for (const entry of branch) {
			if (entry.type === "custom" && entry.customType === SEKI_SUMMARY_ENTRY_TYPE && entry.data) {
				const rec = entry.data as Partial<SummaryEntryRecord>;
				if (rec.id && rec.entryId) {
					const norm = rec.id.toLowerCase();
					summaryEntryIds.set(norm, rec.entryId);
					const existingIdx = orderedSummaries.indexOf(norm);
					if (existingIdx >= 0) orderedSummaries.splice(existingIdx, 1);
					orderedSummaries.push(norm);
				}
			}
		}
	}

	pi.registerTool({
		name: "seki",
		label: "seki",
		description:
			"Evaluate a typed, roll-forward seki REPL cell against the persistent L2/L3 session daemon. Returns 1-line L1 receipts and any explicit | emit or | peek projections.",
		promptSnippet:
			"Run commands, file reads/writes, globs, and typed pipelines in the persistent seki REPL (data stays in L2; use | emit or | peek to project into L1).",
		promptGuidelines: [
			"Use `seki` for all shell, file, search, and remote operations (`local` is pre-bound; prefix read-only execs with `@ro`).",
			"Keep raw outputs in L2 handles; use `| peek` or slice with `| where`, `| grep`, `| head`, `| tail`, `| select`, `| count_by` before `| emit`.",
			"On a FailureReceipt, inspect `salvaged_handles` and `effects_committed` and roll forward without re-running completed steps.",
			"At chapter boundaries, call `compact(\"short summary\")` (or `compact(\"merged\", from=\"s2\")` to roll up prior summaries) while keeping raw turns searchable in L3.",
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
				if (resp.compactions && resp.compactions.length > 0) {
					const opts = pendingUserCompactOpts;
					pendingUserCompactOpts = null;
					for (const c of resp.compactions) {
						pendingCompactions.push({
							...c,
							keepLastTurn: opts?.keepLastTurn,
							fromAll: opts?.fromAll,
						});
					}
				}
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
		restoreSummariesFromSession(ctx);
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

	// Apply queued chapter compactions right at turn_end via pi-native
	// `context_edit` boundary drafts so the very next LLM call sees the
	// compacted context and pi's token meter / --resume / --fork stay in sync.
	pi.on("turn_end", (event, ctx) => {
		if (pendingCompactions.length === 0) {
			return;
		}
		const batch = pendingCompactions.splice(0, pendingCompactions.length);
		const excludeIds = new Set<string>([
			event.messageEntryId,
			...(event.toolResultEntryIds ?? []),
		]);
		const allDrafts: SessionBoundaryDraft[] = [];
		const applied: string[] = [];

		for (const directive of batch) {
			const { drafts } = buildCompactionDrafts(
				event.context.contextEntries,
				directive,
				excludeIds,
				summaryEntryIds,
				orderedSummaries,
			);
			if (drafts.length > 0) {
				allDrafts.push(...drafts);
				applied.push(directive.id);
			}
		}

		if (applied.length > 0) {
			ctx.ui.setStatus("seki", `seki: compacted ${applied.join(", ")}`);
			return { entries: allDrafts };
		}
	});

	pi.on("session_shutdown", (_event, ctx) => {
		ctx.ui.setStatus("seki", undefined);
	});

	pi.registerCommand("seki-compact", {
		description:
			"Chapter-compact L1 while preserving L2 & L3. Usage: /seki-compact [all | sN] [-- manual summary]",
		handler: async (args, ctx) => {
			const trimmed = (args || "").trim();
			let border = "";
			let manualSummary = "";
			const sepIdx = trimmed.indexOf("--");
			if (sepIdx >= 0) {
				border = trimmed.slice(0, sepIdx).trim();
				manualSummary = trimmed.slice(sepIdx + 2).trim();
			} else if (trimmed) {
				border = trimmed;
			}

			const fromAll = border.toLowerCase() === "all";
			const fromSummary = !fromAll && /^s\d+$/i.test(border) ? border.toLowerCase() : "";
			if (border && !fromAll && !fromSummary) {
				ctx.ui.notify(
					'Usage: /seki-compact [all | sN] [-- optional manual summary]',
					"warning",
				);
				return;
			}

			// Manual summary mode: record immediately in seki L3 and queue a
			// keep-last-turn context_edit flush on the next turn boundary.
			if (manualSummary) {
				const fromArg = fromSummary
					? `, from=${escapeSekiString(fromSummary)}`
					: fromAll
						? ", from=1"
						: "";
				const cell = `compact(${escapeSekiString(manualSummary)}${fromArg})`;
				const resp = await evalCell(sessionIdFor(ctx), cell, ctx.cwd || process.cwd());
				if (!resp.ok || !resp.compactions?.length) {
					ctx.ui.notify(formatResponse(resp), "error");
					return;
				}
				const c = resp.compactions[0];
				pendingCompactions.push({ ...c, keepLastTurn: true, fromAll });
				ctx.ui.notify(
					`Recorded ${c.id} (turns ${c.from_turn}..${c.to_turn}); L1 context will compact on the next turn while preserving the last turn.`,
					"info",
				);
				return;
			}

			// Model-summarized mode: ask the active model to summarize the chapter
			// and call seki's compact(...) with the requested start border.
			const scopeDesc = fromAll
				? "the entire conversation so far (pass `from=1`)"
				: fromSummary
					? `starting from summary ${fromSummary} through the recent turns (pass \`from="${fromSummary}"\`)`
					: "turns since the last chapter summary (call `compact(\"...\")` with no `from=`)";
			const prompt =
				`[seki-compact] Compact ${scopeDesc} into a concise, high-signal chapter summary by calling \`seki\` with \`compact(...)\`. ` +
				`Preserve key decisions, file paths, bound L2 handle names, and open issues; omit verbose logs (they stay in L3).`;
			pendingUserCompactOpts = { keepLastTurn: true, fromAll };
			pi.sendUserMessage(prompt);
		},
	});

	pi.registerCommand("seki-summaries", {
		description: "List chapter summaries (s1, s2, ...) recorded in seki L3",
		handler: async (_args, ctx) => {
			const resp = await evalCell(sessionIdFor(ctx), "l3.summaries() | emit", ctx.cwd || process.cwd());
			ctx.ui.notify(formatResponse(resp), "info");
		},
	});

	pi.registerCommand("seki-handles", {
		description: "Show bound L2 handles and recipes in the current seki session",
		handler: async (_args, ctx) => {
			const resp = await evalCell(sessionIdFor(ctx), "l2.handles() | emit", ctx.cwd || process.cwd());
			ctx.ui.notify(formatResponse(resp), "info");
		},
	});

	pi.registerCommand("seki-effects", {
		description: "Show the append-only effect_log for the current seki session",
		handler: async (_args, ctx) => {
			const resp = await evalCell(sessionIdFor(ctx), "l2.effects() | emit", ctx.cwd || process.cwd());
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
