/**
 * seki Extension for pi (@earendil-works/pi-coding-agent)
 *
 * Replaces pi's default bash/read/write/edit toolset with a single `seki`
 * orchestration REPL tool backed by the standalone `seki` Go daemon.
 *
 * Supports:
 *   - bili-style chapter range compaction via pi-native `context_edit` drafts
 *     (`compact("summary")`, `compact("merged", from="s2")`, `/seki-compact`)
 *   - Async sub-agent branches (`fork`, `creature`, `recall`, `return_parent`,
 *     `bail`, `preview`) with persisted child JSONL transcripts, L2 handle
 *     pass-by-reference, warm-prefix trunk/branch toolResult splitting, and
 *     immediate steering/wake delivery on return.
 *
 * Usage:
 *   1. Put `seki` on your PATH (or set SEKI_BIN=/path/to/seki)
 *   2. Symlink or copy this file into ~/.pi/agent/extensions/ or .pi/extensions/
 */

import { execFile } from "node:child_process";
import * as crypto from "node:crypto";
import * as fs from "node:fs";
import * as net from "node:net";
import * as os from "node:os";
import * as path from "node:path";
import { promisify } from "node:util";
import type { ThinkingLevel } from "@earendil-works/pi-agent-core";
import type { Model } from "@earendil-works/pi-ai";
import {
	createAgentSession,
	CURRENT_SESSION_VERSION,
	DefaultResourceLoader,
	type ExtensionAPI,
	type ExtensionContext,
	type ExtensionUIContext,
	type FileEntry,
	getAgentDir,
	type ModelRegistry,
	ModelRuntime,
	type ProjectedSessionEntry,
	type SessionBoundaryDraft,
	type SessionEntry,
	SessionManager,
	type ToolDefinition,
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

interface SpawnRequest {
	agent_id: string;
	kind: "fork" | "creature" | "recall";
	origin_kind?: "fork" | "creature";
	child_session: string;
	parent_agent?: string;
	source_transcript?: string;
	transcript_path: string;
	goal: string;
	model?: string;
	prompt?: string;
	timeout_ms: number;
	max_tokens?: number;
	input_summary?: Record<string, string>;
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
	spawns?: SpawnRequest[];
	returned?: boolean;
	return_status?: string;
	notification?: string;
	already_notified?: boolean;
	failure?: FailurePayload;
}

interface DaemonRequest {
	method: "ping" | "eval" | "agent_complete" | "agent_reconcile" | "sessions" | "shutdown";
	session?: string;
	cell?: string;
	cwd?: string;
	stream_spawns?: boolean;
	agent_complete?: {
		agent_id: string;
		status: string;
		last_text?: string;
		transcript?: string;
		tokens?: number;
		error?: string;
		delivered?: boolean;
	};
}

interface ParentSnapshot {
	parentSessionId: string;
	cwd: string;
	toolCallId: string;
	systemPrompt: string;
	branchEntries: SessionEntry[];
	parentSessionFile?: string;
	model?: Model<any>;
	thinkingLevel?: ThinkingLevel;
	modelRegistry: ModelRegistry;
	hasUI: boolean;
	ui: ExtensionUIContext;
}

const SEKI_PARAMS = Type.Object({
	cell: Type.String({
		description: "seki REPL cell source (one or more statements separated by newlines or ';')",
	}),
});

const SEKI_TOOL_DESCRIPTION =
	"Evaluate a typed, roll-forward seki REPL cell against the persistent L2/L3 session daemon. Returns 1-line L1 receipts and any explicit | emit or | peek projections.";

const SEKI_PROMPT_SNIPPET =
	"Run commands, file reads/writes, globs, and typed pipelines in the persistent seki REPL (data stays in L2; use | emit or | peek to project into L1).";

const SEKI_PROMPT_GUIDELINES = [
	"Use `seki` for all shell, file, search, and remote operations (`local` is pre-bound; prefix read-only execs with `@ro`).",
	"Keep raw outputs in L2 handles; use `| peek` or slice with `| where`, `| grep`, `| head`, `| tail`, `| select`, `| count_by` before `| emit`.",
	"On a FailureReceipt, inspect `salvaged_handles` and `effects_committed` and roll forward without re-running completed steps.",
	"At chapter boundaries, call `compact(\"short summary\")` (or `compact(\"merged\", from=\"s2\")` to roll up prior summaries) while keeping raw turns searchable in L3.",
	"Use async `fork(...)`, `creature(..., inputs={...})`, and `recall(agent, msg, inputs={...})` to delegate work; returns arrive as steering notifications with L2 handles in `agent.export` / `agent.salvage`.",
];

const SEKI_SUMMARY_ENTRY_TYPE = "seki_summary";
const DEFAULT_CHILD_TIMEOUT_MS = 5 * 60 * 1000;
const CHILD_TURN_SOFT_LIMIT = 58;
const CHILD_TURN_HARD_LIMIT = 60;

function sekiBin(): string {
	return process.env.SEKI_BIN || "seki";
}

function defaultStateDir(): string {
	return process.env.SEKI_STATE_DIR || path.join(os.homedir(), ".seki");
}

function defaultSockPath(): string {
	return process.env.SEKI_SOCK || path.join(defaultStateDir(), "daemon.sock");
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

function sendSocketRpc(
	sockPath: string,
	req: DaemonRequest,
	signal?: AbortSignal,
	onSpawn?: (spawn: SpawnRequest) => void,
): Promise<SekiResponse> {
	return new Promise((resolve, reject) => {
		if (signal?.aborted) {
			reject(new Error("aborted"));
			return;
		}
		const conn = net.createConnection(sockPath);
		let buf = "";
		let settled = false;

		const cleanup = () => {
			if (signal) {
				signal.removeEventListener("abort", onAbort);
			}
		};
		const finishOk = (resp: SekiResponse) => {
			if (settled) return;
			settled = true;
			cleanup();
			conn.end();
			resolve(resp);
		};
		const finishErr = (err: Error) => {
			if (settled) return;
			settled = true;
			cleanup();
			conn.destroy();
			reject(err);
		};
		const onAbort = () => finishErr(new Error("aborted"));
		if (signal) {
			signal.addEventListener("abort", onAbort, { once: true });
		}

		conn.on("connect", () => {
			conn.write(`${JSON.stringify(req)}\n`);
		});
		conn.on("data", (chunk: Buffer) => {
			buf += chunk.toString("utf8");
			let nl = buf.indexOf("\n");
			while (nl >= 0 && !settled) {
				const line = buf.slice(0, nl).trim();
				buf = buf.slice(nl + 1);
				if (line) {
					try {
						const parsed = JSON.parse(line) as any;
						if (parsed && parsed.event === "spawn" && parsed.spawn) {
							onSpawn?.(parsed.spawn as SpawnRequest);
						} else {
							finishOk(parsed as SekiResponse);
							return;
						}
					} catch (err) {
						finishErr(err instanceof Error ? err : new Error(String(err)));
						return;
					}
				}
				nl = buf.indexOf("\n");
			}
		});
		conn.on("error", (err) => finishErr(err));
		conn.on("close", () => {
			if (!settled) {
				const trimmed = buf.trim();
				if (trimmed) {
					try {
						const parsed = JSON.parse(trimmed) as any;
						if (!(parsed && parsed.event === "spawn")) {
							finishOk(parsed as SekiResponse);
							return;
						}
					} catch {
						// fall through
					}
				}
				finishErr(new Error("seki daemon closed connection without response"));
			}
		});
	});
}

async function daemonRpc(
	req: DaemonRequest,
	signal?: AbortSignal,
	onSpawn?: (spawn: SpawnRequest) => void,
): Promise<SekiResponse> {
	const sock = defaultSockPath();
	try {
		return await sendSocketRpc(sock, req, signal, onSpawn);
	} catch (err: any) {
		const code = err?.code;
		if (code === "ENOENT" || code === "ECONNREFUSED") {
			await execFileAsync(sekiBin(), ["ping", "--sock", sock], { maxBuffer: 64 * 1024 });
			return await sendSocketRpc(sock, req, signal, onSpawn);
		}
		throw err;
	}
}

async function evalCell(
	sessionId: string,
	cell: string,
	cwd: string,
	signal?: AbortSignal,
	onSpawn?: (spawn: SpawnRequest) => void,
): Promise<SekiResponse> {
	return daemonRpc(
		{
			method: "eval",
			session: sessionId,
			cell,
			cwd,
			stream_spawns: Boolean(onSpawn),
		},
		signal,
		onSpawn,
	);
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

function newEntryId(): string {
	return crypto.randomBytes(4).toString("hex");
}

function formatInputList(inputs?: Record<string, string>): string {
	if (!inputs) return "";
	const keys = Object.keys(inputs).sort();
	if (keys.length === 0) return "";
	return keys.map((k) => `  - ${k}: ${inputs[k]}`).join("\n");
}

function buildForkHandoffText(spawn: SpawnRequest): string {
	const lines = [
		`[forked branch ${spawn.agent_id} from trunk]`,
		"You are running in an isolated child branch meant to merge findings back to trunk.",
		"Your L2 starts as a read-only snapshot of trunk's handles/recipes; new bindings stay isolated in this branch.",
		`Goal: ${spawn.goal}`,
	];
	const extra = formatInputList(spawn.input_summary);
	if (extra) {
		lines.push("Additional L2 inputs bound for this branch:\n" + extra);
	}
	lines.push(
		"",
		"When finished, call `return_parent(narrative=\"...\", export={...})` (put bulky handles in `export`, keep `narrative` concise).",
		"If the task is impossible, blocked, or needs clarification from trunk, call `bail(\"reason or questions\", export={...})` — trunk can inspect your L2 salvage and `recall` you with answers.",
		"Do not spawn nested sub-agents.",
	);
	return lines.join("\n");
}

function buildCreatureSystemAddendum(spawn: SpawnRequest): string {
	const lines = [
		`You are sub-agent ${spawn.agent_id} (${spawn.kind}) spawned by trunk inside seki.`,
		"Operate via the `seki` tool. You can call `compact(\"...\")` if your own context grows large.",
		"When finished, call `return_parent(narrative=\"...\", export={...})` to return concise findings and pass bulky L2 handles by reference.",
		"If blocked, impossible, or needing clarification, call `bail(\"reason or questions\", export={...})` — stopping early is expected and trunk can `recall` you with answers.",
		"Do not spawn nested sub-agents.",
	];
	if (spawn.prompt) {
		lines.push("", spawn.prompt);
	}
	return lines.join("\n");
}

function buildCreatureInitialPrompt(spawn: SpawnRequest): string {
	const lines = [`[sub-agent ${spawn.agent_id} task]`, `Goal: ${spawn.goal}`];
	const inputs = formatInputList(spawn.input_summary);
	if (inputs) {
		lines.push("", "Pre-bound L2 inputs (already in your L2 scope):", inputs);
	}
	lines.push(
		"",
		"Use `seki` to complete this goal, then call `return_parent(narrative=\"...\", export={...})` or `bail(\"reason\", export={...})`.",
	);
	return lines.join("\n");
}

function buildRecallPrompt(spawn: SpawnRequest): string {
	const lines = [
		`[recalled from trunk as ${spawn.agent_id} (continuing ${spawn.parent_agent || "previous branch"})]`,
		spawn.goal,
	];
	const inputs = formatInputList(spawn.input_summary);
	if (inputs) {
		lines.push("", "Newly bound L2 inputs (in addition to your prior L2 handles):", inputs);
	}
	lines.push(
		"",
		"Your previous L2 handles and conversation history are intact. Finish with `return_parent(...)` or `bail(...)`.",
	);
	return lines.join("\n");
}

function findUnresolvedToolCalls(entries: SessionEntry[]): { leafId: string; calls: Array<{ id: string; name: string }> } | null {
	if (entries.length === 0) return null;
	const last = entries[entries.length - 1];
	if (last.type !== "message" || last.message.role !== "assistant") return null;
	const content = (last.message as any).content;
	if (!Array.isArray(content)) return null;
	const calls: Array<{ id: string; name: string }> = [];
	for (const part of content) {
		if (part && part.type === "toolCall" && typeof part.id === "string" && typeof part.name === "string") {
			calls.push({ id: part.id, name: part.name });
		}
	}
	return calls.length > 0 ? { leafId: last.id, calls } : null;
}

function prepareChildSessionFile(spawn: SpawnRequest, snapshot: ParentSnapshot): string {
	const filePath = spawn.transcript_path;
	fs.mkdirSync(path.dirname(filePath), { recursive: true });

	const timestamp = new Date().toISOString();
	const parentSession =
		spawn.kind === "recall"
			? spawn.source_transcript || snapshot.parentSessionFile
			: snapshot.parentSessionFile;

	const header: FileEntry = {
		type: "session",
		version: CURRENT_SESSION_VERSION,
		id: spawn.child_session,
		timestamp,
		cwd: snapshot.cwd,
		...(parentSession ? { parentSession } : {}),
	};

	const lines: string[] = [JSON.stringify(header)];

	if (spawn.kind === "fork") {
		const entries = snapshot.branchEntries;
		for (const ent of entries) {
			lines.push(JSON.stringify(ent));
		}
		const unresolved = findUnresolvedToolCalls(entries);
		if (unresolved) {
			let prevId = unresolved.leafId;
			for (const tc of unresolved.calls) {
				const text =
					tc.id === snapshot.toolCallId
						? buildForkHandoffText(spawn)
						: `[skipped in forked branch ${spawn.agent_id}]`;
				const trId = newEntryId();
				const trEntry: SessionEntry = {
					type: "message",
					id: trId,
					parentId: prevId,
					timestamp: new Date().toISOString(),
					message: {
						role: "toolResult",
						toolCallId: tc.id,
						toolName: tc.name,
						content: [{ type: "text", text }],
						isError: false,
						timestamp: Date.now(),
					} as any,
				};
				lines.push(JSON.stringify(trEntry));
				prevId = trId;
			}
		}
	} else if (spawn.kind === "recall" && spawn.source_transcript && fs.existsSync(spawn.source_transcript)) {
		const raw = fs.readFileSync(spawn.source_transcript, "utf8");
		const priorEntries: SessionEntry[] = [];
		for (const line of raw.split("\n")) {
			const trimmed = line.trim();
			if (!trimmed) continue;
			try {
				const parsed = JSON.parse(trimmed) as FileEntry;
				if (parsed.type !== "session") {
					priorEntries.push(parsed as SessionEntry);
					lines.push(trimmed);
				}
			} catch {
				// skip malformed line
			}
		}
		// Close any dangling toolCall if the recalled branch aborted mid-tool.
		const unresolved = findUnresolvedToolCalls(priorEntries);
		if (unresolved) {
			let prevId = unresolved.leafId;
			for (const tc of unresolved.calls) {
				const trId = newEntryId();
				const trEntry: SessionEntry = {
					type: "message",
					id: trId,
					parentId: prevId,
					timestamp: new Date().toISOString(),
					message: {
						role: "toolResult",
						toolCallId: tc.id,
						toolName: tc.name,
						content: [{ type: "text", text: "[previous branch ended before this tool returned]" }],
						isError: true,
						timestamp: Date.now(),
					} as any,
				};
				lines.push(JSON.stringify(trEntry));
				prevId = trId;
			}
		}
	}

	fs.writeFileSync(filePath, `${lines.join("\n")}\n`, { mode: 0o600 });
	return filePath;
}

function resolveChildModel(
	requested: string | undefined,
	snapshot: ParentSnapshot,
): { model?: Model<any>; error?: string } {
	if (!requested || !requested.trim()) {
		return { model: snapshot.model };
	}
	const q = requested.trim();
	const slash = q.indexOf("/");
	if (slash > 0) {
		const prov = q.slice(0, slash);
		const id = q.slice(slash + 1);
		const exact = snapshot.modelRegistry.find(prov, id);
		if (exact) return { model: exact };
	}
	const available = snapshot.modelRegistry.getAvailable();
	const exactId = available.find((m) => m.id === q || `${m.provider}/${m.id}` === q);
	if (exactId) return { model: exactId };
	const lower = q.toLowerCase();
	const partial = available.find(
		(m) =>
			m.id.toLowerCase().includes(lower) ||
			`${m.provider}/${m.id}`.toLowerCase().includes(lower) ||
			(m.name && m.name.toLowerCase().includes(lower)),
	);
	if (partial) return { model: partial };
	const sample = available
		.slice(0, 8)
		.map((m) => `${m.provider}/${m.id}`)
		.join(", ");
	return {
		error: `unknown model ${JSON.stringify(q)}; available models include: ${sample || "(none)"}`,
	};
}

function extractLastAssistantError(messages: readonly any[]): string {
	for (let i = messages.length - 1; i >= 0; i--) {
		const msg = messages[i];
		if (msg && msg.role === "assistant") {
			if (msg.stopReason === "error") {
				return typeof msg.errorMessage === "string" && msg.errorMessage.trim()
					? msg.errorMessage.trim().slice(0, 1000)
					: "provider returned stopReason=error";
			}
			return "";
		}
	}
	return "";
}

function extractLastAssistantText(messages: readonly any[]): string {
	for (let i = messages.length - 1; i >= 0; i--) {
		const msg = messages[i];
		if (msg && msg.role === "assistant" && Array.isArray(msg.content)) {
			const texts: string[] = [];
			for (const part of msg.content) {
				if (part && part.type === "text" && typeof part.text === "string" && part.text.trim()) {
					texts.push(part.text.trim());
				}
			}
			if (texts.length > 0) {
				return texts.join("\n").slice(0, 2000);
			}
		}
	}
	return "";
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
	let lastTurn = 0;
	let shuttingDown = false;
	let sharedModelRuntimePromise: Promise<ModelRuntime> | null = null;

	const summaryEntryIds = new Map<string, string>();
	const orderedSummaries: string[] = [];
	const pendingCompactions: QueuedCompaction[] = [];
	let pendingUserCompactOpts: { keepLastTurn: boolean; fromAll: boolean } | null = null;
	const activeChildren = new Map<string, AbortController>();
	const activeChildPromises = new Set<Promise<void>>();

	function updateStatus(ui?: ExtensionUIContext) {
		if (!ui) return;
		const branchCount = activeChildren.size;
		const turnPart = lastTurn > 0 ? `turn ${lastTurn}` : "ready";
		const branchPart = branchCount > 0 ? ` | ${branchCount} branch${branchCount > 1 ? "es" : ""}` : "";
		ui.setStatus("seki", `seki: ${turnPart}${branchPart}`);
	}

	function getSharedModelRuntime(): Promise<ModelRuntime> {
		if (!sharedModelRuntimePromise) {
			sharedModelRuntimePromise = ModelRuntime.create();
		}
		return sharedModelRuntimePromise;
	}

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

	async function runChildAgent(spawn: SpawnRequest, snapshot: ParentSnapshot): Promise<void> {
		const abortCtrl = new AbortController();
		activeChildren.set(spawn.agent_id, abortCtrl);
		updateStatus(snapshot.ui);

		let session: Awaited<ReturnType<typeof createAgentSession>>["session"] | undefined;
		let baseTokens = 0;
		let returned = false;
		let returnStatus = "";
		let timedOut = false;
		let abortedByParent = false;
		let runError = "";
		let timer: ReturnType<typeof setTimeout> | undefined;

		const childSummaries = new Map<string, string>();
		const childOrderedSummaries: string[] = [];
		const childPendingCompactions: QueuedCompaction[] = [];

		try {
			const resolved = resolveChildModel(spawn.model, snapshot);
			if (resolved.error) {
				runError = resolved.error;
				return;
			}

			const transcriptFile = prepareChildSessionFile(spawn, snapshot);
			const sessionManager = SessionManager.open(
				transcriptFile,
				path.dirname(transcriptFile),
				snapshot.cwd,
			);

			const childSekiTool: ToolDefinition = {
				name: "seki",
				label: "seki",
				description: SEKI_TOOL_DESCRIPTION,
				promptSnippet: SEKI_PROMPT_SNIPPET,
				promptGuidelines: SEKI_PROMPT_GUIDELINES,
				parameters: SEKI_PARAMS,
				async execute(_childToolCallId, params: any, signal) {
					if (hasIrreversibleIntent(params.cell)) {
						if (snapshot.hasUI) {
							const ok = await snapshot.ui.confirm(
								`Approve @irreversible in branch ${spawn.agent_id}?`,
								String(params.cell).slice(0, 600),
							);
							if (!ok) {
								return {
									content: [{ type: "text", text: "Blocked by user approval gate (@irreversible). Call bail(...) if trunk approval is required." }],
									details: { blocked: true },
									isError: true,
								};
							}
						} else {
							return {
								content: [{ type: "text", text: "Blocked: @irreversible requires interactive approval; call bail(...) to ask trunk." }],
								details: { blocked: true },
								isError: true,
							};
						}
					}

					try {
						const resp = await evalCell(spawn.child_session, params.cell, snapshot.cwd, signal);
						const text = formatResponse(resp);
						if (resp.compactions && resp.compactions.length > 0) {
							for (const c of resp.compactions) {
								childPendingCompactions.push({ ...c });
							}
						}
						if (resp.returned) {
							returned = true;
							returnStatus = resp.return_status || "completed";
							// Stop the child loop right after this toolResult commits so it
							// doesn't burn an extra assistant turn after return_parent/bail.
							setTimeout(() => {
								void session?.abort();
							}, 0);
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
			};

			const resourceLoader = new DefaultResourceLoader({
				cwd: snapshot.cwd,
				agentDir: getAgentDir(),
				noExtensions: true,
				noSkills: true,
				noPromptTemplates: true,
				noThemes: true,
				noContextFiles: true,
				extensionFactories: [
					(childPi) => {
						childPi.on("before_agent_start", (event) => {
							const isForkOrigin = spawn.kind === "fork" || spawn.origin_kind === "fork";
							if (isForkOrigin) {
								event.systemPromptOptions.forceSystemPrompt = snapshot.systemPrompt;
							} else {
								if (cachedGuide) {
									event.systemPromptOptions.sections.seki_guide = cachedGuide;
								}
								event.systemPromptOptions.sections.seki_branch = buildCreatureSystemAddendum(spawn);
							}
						});
						childPi.on("turn_end", (event) => {
							if (childPendingCompactions.length === 0) return;
							const batch = childPendingCompactions.splice(0, childPendingCompactions.length);
							const excludeIds = new Set<string>([
								event.messageEntryId,
								...(event.toolResultEntryIds ?? []),
							]);
							const allDrafts: SessionBoundaryDraft[] = [];
							for (const directive of batch) {
								const { drafts } = buildCompactionDrafts(
									event.context.contextEntries,
									directive,
									excludeIds,
									childSummaries,
									childOrderedSummaries,
								);
								if (drafts.length > 0) allDrafts.push(...drafts);
							}
							if (allDrafts.length > 0) {
								return { entries: allDrafts };
							}
						});
					},
				],
			});
			await resourceLoader.reload();

			const modelRuntime = await getSharedModelRuntime();
			const created = await createAgentSession({
				cwd: snapshot.cwd,
				model: resolved.model,
				thinkingLevel: spawn.kind === "fork" ? snapshot.thinkingLevel : undefined,
				modelRuntime,
				noTools: "all",
				tools: ["seki"],
				customTools: [childSekiTool],
				resourceLoader,
				sessionManager,
			});
			session = created.session;
			// Snapshot inherited transcript tokens so max_tokens and reported token
			// counts reflect only this branch's incremental usage (crucial for fork/recall).
			baseTokens = session.getSessionStats().tokens.total ?? 0;

			let childTurns = 0;
			let budgetNudged = false;
			session.subscribe((ev) => {
				if (ev.type !== "turn_end" || returned) return;
				childTurns++;
				const totalTok = session?.getSessionStats().tokens.total ?? baseTokens;
				const deltaTok = Math.max(0, totalTok - baseTokens);
				const overTokens = (spawn.max_tokens ?? 0) > 0 && deltaTok >= (spawn.max_tokens ?? 0);
				if (overTokens || childTurns >= CHILD_TURN_SOFT_LIMIT) {
					if (!budgetNudged && childTurns < CHILD_TURN_HARD_LIMIT) {
						budgetNudged = true;
						const reason = overTokens ? "Token budget reached" : "Turn limit nearly reached";
						void session?.steer(
							`${reason}. Call return_parent(narrative="...", export={...}) or bail("...", export={...}) now with what you have.`,
						);
					} else {
						timedOut = true;
						void session?.abort();
					}
				}
			});

			abortCtrl.signal.addEventListener(
				"abort",
				() => {
					abortedByParent = true;
					void session?.abort();
				},
				{ once: true },
			);

			const timeoutMs = spawn.timeout_ms > 0 ? spawn.timeout_ms : DEFAULT_CHILD_TIMEOUT_MS;
			timer = setTimeout(() => {
				timedOut = true;
				void session?.abort();
			}, timeoutMs);

			if (spawn.kind === "fork") {
				await session.sendCustomMessage(
					{
						customType: "seki_branch_start",
						content: `[branch ${spawn.agent_id} active] Continue from the forked tool result above. Finish with return_parent(...) or bail(...).`,
						display: false,
					},
					{ triggerTurn: true },
				);
			} else if (spawn.kind === "recall") {
				await session.sendCustomMessage(
					{
						customType: "seki_recall",
						content: buildRecallPrompt(spawn),
						display: true,
					},
					{ triggerTurn: true },
				);
			} else {
				await session.sendCustomMessage(
					{
						customType: "seki_creature_task",
						content: buildCreatureInitialPrompt(spawn),
						display: true,
					},
					{ triggerTurn: true },
				);
			}
		} catch (err) {
			if (!returned && !timedOut && !abortedByParent) {
				runError = err instanceof Error ? err.message : String(err);
			}
		} finally {
			if (timer) clearTimeout(timer);
			const totalTok = session?.getSessionStats().tokens.total ?? baseTokens;
			const tokens = Math.max(0, totalTok - baseTokens);
			const lastText = session ? extractLastAssistantText(session.messages) : "";
			if (!returned && !timedOut && !abortedByParent && !runError && session) {
				runError = extractLastAssistantError(session.messages);
			}
			try {
				session?.dispose();
			} catch {
				// best-effort cleanup
			}
			activeChildren.delete(spawn.agent_id);
			updateStatus(snapshot.ui);

			const finalStatus = returned
				? returnStatus
				: timedOut
					? "timed_out"
					: abortedByParent
						? "aborted"
						: runError
							? "failed"
							: "stopped";

			const willDeliver = !shuttingDown && !abortedByParent;
			try {
				const completeResp = await daemonRpc({
					method: "agent_complete",
					session: snapshot.parentSessionId,
					agent_complete: {
						agent_id: spawn.agent_id,
						status: finalStatus,
						last_text: lastText,
						transcript: spawn.transcript_path,
						tokens,
						error: runError || undefined,
						delivered: willDeliver,
					},
				});

				if (willDeliver && !completeResp.already_notified) {
					pi.sendMessage(
						{
							customType: "seki_agent_return",
							content:
								completeResp.notification ||
								`[seki agent ${spawn.agent_id} (${spawn.kind} | ${finalStatus})]\n${lastText || runError || "(no output)"}`,
							display: true,
							details: {
								agentId: spawn.agent_id,
								kind: spawn.kind,
								status: finalStatus,
								transcript: spawn.transcript_path,
								tokens,
							},
						},
						{ triggerTurn: true, deliverAs: "steer" },
					);
				}
			} catch (notifyErr) {
				if (willDeliver) {
					const msg = notifyErr instanceof Error ? notifyErr.message : String(notifyErr);
					snapshot.ui?.notify(`seki agent ${spawn.agent_id} completion failed: ${msg}`, "error");
				}
			}
		}
	}

	pi.registerTool({
		name: "seki",
		label: "seki",
		description: SEKI_TOOL_DESCRIPTION,
		promptSnippet: SEKI_PROMPT_SNIPPET,
		promptGuidelines: SEKI_PROMPT_GUIDELINES,
		parameters: SEKI_PARAMS,
		async execute(toolCallId, params, signal, _onUpdate, ctx) {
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
			let cachedSnapshot: ParentSnapshot | null = null;
			const dispatchedSpawns = new Set<string>();
			const launchSpawn = (spawn: SpawnRequest) => {
				if (dispatchedSpawns.has(spawn.agent_id)) return;
				dispatchedSpawns.add(spawn.agent_id);
				if (!cachedSnapshot) {
					cachedSnapshot = {
						parentSessionId: sid,
						cwd,
						toolCallId,
						systemPrompt: ctx.getSystemPrompt(),
						branchEntries: ctx.sessionManager.getBranch(),
						parentSessionFile: ctx.sessionManager.getSessionFile(),
						model: ctx.model,
						thinkingLevel: ctx.thinkingLevel,
						modelRegistry: ctx.modelRegistry,
						hasUI: ctx.hasUI,
						ui: ctx.ui,
					};
				}
				const p = runChildAgent(spawn, cachedSnapshot);
				activeChildPromises.add(p);
				void p.finally(() => activeChildPromises.delete(p));
			};

			try {
				const resp = await evalCell(sid, params.cell, cwd, signal, launchSpawn);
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
				if (resp.spawns && resp.spawns.length > 0) {
					for (const spawn of resp.spawns) {
						launchSpawn(spawn);
					}
				}
				if (resp.turn) {
					lastTurn = resp.turn;
					updateStatus(ctx.ui);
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
		shuttingDown = false;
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
		updateStatus(ctx.ui);

		// Reconcile any orphaned or undelivered aborted sub-agents from a prior
		// session exit (e.g. `pi --resume`) and queue them for the next turn
		// without triggering an unprompted LLM call.
		const sid = sessionIdFor(ctx);
		const safeSid = sid.replace(/[^a-zA-Z0-9._-]+/g, "_");
		const persistedSessionFile = path.join(defaultStateDir(), "sessions", safeSid, "session.json");
		if (fs.existsSync(defaultSockPath()) || fs.existsSync(persistedSessionFile)) {
			try {
				const rec = await daemonRpc({ method: "agent_reconcile", session: sid });
				if (rec.ok && rec.notification) {
					pi.sendMessage(
						{
							customType: "seki_agent_return",
							content: rec.notification,
							display: true,
							details: { reconciled: true },
						},
						{ deliverAs: "nextTurn", triggerTurn: false },
					);
					ctx.ui.notify("seki: reconciled interrupted sub-agent(s) from previous session (queued for next turn)", "info");
				}
			} catch {
				// best-effort; do not block startup if daemon is unreachable
			}
		}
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

	pi.on("session_shutdown", async (_event, ctx) => {
		shuttingDown = true;
		for (const ctrl of activeChildren.values()) {
			ctrl.abort();
		}
		if (activeChildPromises.size > 0) {
			await Promise.race([
				Promise.allSettled([...activeChildPromises]),
				new Promise((resolve) => setTimeout(resolve, 600)),
			]);
		}
		activeChildren.clear();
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
					"Usage: /seki-compact [all | sN] [-- optional manual summary]",
					"warning",
				);
				return;
			}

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
