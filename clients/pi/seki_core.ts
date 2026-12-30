/**
 * Pure, pi-independent compaction and formatting helpers for the seki pi client.
 * Kept free of @earendil-works/pi-* runtime imports so it can be unit-tested
 * directly with `node --test`.
 */

export interface HandleSnapshot {
	name: string;
	summary: string;
}

export interface CompactionDirective {
	id: string;
	from_summary?: string;
	from_all?: boolean;
	from_turn: number;
	to_turn: number;
	summary: string;
	handles?: HandleSnapshot[];
	total_handles?: number;
}

export interface QueuedCompaction extends CompactionDirective {
	keepLastTurn?: boolean;
	fromAll?: boolean;
}

export interface SummaryEntryRecord {
	id: string;
	entryId: string;
	from_summary?: string;
	from_all?: boolean;
	from_turn: number;
	to_turn: number;
	summary: string;
}

export interface MinimalMessage {
	role: string;
	content?: unknown;
}

export interface MinimalSourceEntry {
	id: string;
	type: string;
	message?: MinimalMessage;
}

export interface MinimalProjectedEntry {
	sourceEntry: MinimalSourceEntry;
	messages: MinimalMessage[];
}

export interface ContextEditDraft {
	type: "context_edit";
	targetId: string;
	replacement: { content: string } | null;
}

export interface CustomEntryDraft {
	type: "custom";
	customType: string;
	data: SummaryEntryRecord;
}

export type CompactionDraft = ContextEditDraft | CustomEntryDraft;

export const SEKI_SUMMARY_ENTRY_TYPE = "seki_summary";

export function formatSummaryBanner(c: CompactionDirective): string {
	const range = c.from_all
		? `all..turn ${c.to_turn}`
		: c.from_summary
			? `${c.from_summary}..turn ${c.to_turn}`
			: `turns ${c.from_turn}..${c.to_turn}`;
	const lines: string[] = [`[seki summary ${c.id} (${range})]`, c.summary];
	const handles = c.handles ?? [];
	const total = c.total_handles ?? handles.length;
	if (handles.length > 0) {
		lines.push("", "Surviving L2 handles (immutable; reuse directly or run `l2.handles() | emit`):");
		for (const h of handles) {
			lines.push(`- ${h.name}: ${h.summary}`);
		}
		if (total > handles.length) {
			lines.push(`- ... (+${total - handles.length} more; run \`l2.handles() | emit\`)`);
		}
	}
	lines.push(
		`(L3 archive: l3.search("...") or l3.zoom(${c.from_turn}, ${c.to_turn}) — includes source, receipts, and emits.)`,
	);
	return lines.join("\n");
}

export function isEditableEntry(e: MinimalProjectedEntry): boolean {
	if (e.messages.length === 0) return false;
	if (e.sourceEntry.type === "custom_message") return true;
	if (e.sourceEntry.type === "message") {
		const role = e.sourceEntry.message?.role;
		return role === "user" || role === "assistant" || role === "toolResult";
	}
	return false;
}

function isSyntheticCompactPrompt(e: MinimalProjectedEntry): boolean {
	const msg = e.messages[0];
	return (
		Boolean(msg) &&
		msg.role === "user" &&
		typeof msg.content === "string" &&
		msg.content.startsWith("[seki-compact]")
	);
}

function isRealUserEntry(e: MinimalProjectedEntry, liveSummaryEntryIds: Set<string>): boolean {
	if (liveSummaryEntryIds.has(e.sourceEntry.id)) return false;
	if (e.sourceEntry.type !== "message" || e.sourceEntry.message?.role !== "user") return false;
	return !isSyntheticCompactPrompt(e);
}

function isAnchorCandidate(e: MinimalProjectedEntry): boolean {
	if (e.sourceEntry.type === "custom_message") return true;
	if (e.sourceEntry.type === "message") {
		const role = e.sourceEntry.message?.role;
		return role === "assistant";
	}
	return false;
}

/**
 * Resolve the active session entries covered by a chapter compaction and emit
 * pi-native `context_edit` drafts plus a persisted `seki_summary` marker.
 *
 * Invariants:
 * - Real `user` messages are NEVER deleted or replaced so original user intent
 *   and mid-session constraints stay verbatim in L1.
 * - Default (`!from_summary && !fromAll`): starts strictly after the latest live
 *   summary entry so earlier summaries stay byte-identical for KV-cache reuse.
 * - `from_summary` (e.g. "s2"): starts AT that summary entry, rolling up
 *   s2..sN + subsequent turns into the new summary while leaving s1 intact.
 * - `fromAll` / `from_all`: starts at index 0, rolling up all prior non-user
 *   entries and summaries while still keeping every real user message verbatim.
 */
export function buildCompactionDrafts(
	contextEntries: MinimalProjectedEntry[],
	directive: QueuedCompaction,
	excludeEntryIds: Set<string>,
	summaryEntryIds: Map<string, string>,
	orderedSummaries: string[],
): { drafts: CompactionDraft[]; summaryEntryId?: string } {
	const candidates = contextEntries.filter(
		(e) => isEditableEntry(e) && !excludeEntryIds.has(e.sourceEntry.id),
	);
	if (candidates.length === 0) {
		return { drafts: [] };
	}

	const liveSummaryEntryIds = new Set<string>();
	for (const sid of orderedSummaries) {
		const eid = summaryEntryIds.get(sid);
		if (eid) liveSummaryEntryIds.add(eid);
	}

	// Optional tail preservation for user `/seki-compact`: keep the last real user
	// message and its following assistant/toolResult entries intact, while dropping
	// the synthetic `[seki-compact]` trigger prompt itself.
	let endExclusive = candidates.length;
	let droppedCompactPromptId = "";
	if (directive.keepLastTurn) {
		let searchFrom = candidates.length - 1;
		if (searchFrom >= 0 && isSyntheticCompactPrompt(candidates[searchFrom])) {
			droppedCompactPromptId = candidates[searchFrom].sourceEntry.id;
			searchFrom--;
		}
		for (let i = searchFrom; i >= 0; i--) {
			if (isRealUserEntry(candidates[i], liveSummaryEntryIds)) {
				endExclusive = i;
				break;
			}
		}
	}
	if (endExclusive <= 0) {
		return { drafts: [] };
	}

	const fromAll = Boolean(directive.fromAll || directive.from_all);
	let startIdx = 0;
	if (fromAll) {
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
	// Never touch real user messages; only compact non-user entries (assistant,
	// toolResult, custom_message, and prior summaries) plus synthetic prompts.
	const compactable = slice.filter((e) => !isRealUserEntry(e, liveSummaryEntryIds));
	if (compactable.length === 0) {
		return { drafts: [] };
	}

	// Pick the last assistant or custom_message entry in the compacted span as
	// the summary anchor so:
	//   1) User messages before it remain in chronological order before the summary.
	//   2) We never leave an orphaned toolResult as the summary carrier.
	let anchor = compactable[compactable.length - 1];
	for (let i = compactable.length - 1; i >= 0; i--) {
		if (isAnchorCandidate(compactable[i])) {
			anchor = compactable[i];
			break;
		}
	}
	const anchorId = anchor.sourceEntry.id;

	const drafts: CompactionDraft[] = [];
	const droppedIds = new Set<string>();
	for (const ent of compactable) {
		const eid = ent.sourceEntry.id;
		if (eid === anchorId) {
			drafts.push({
				type: "context_edit",
				targetId: anchorId,
				replacement: { content: formatSummaryBanner(directive) },
			});
		} else {
			droppedIds.add(eid);
			drafts.push({
				type: "context_edit",
				targetId: eid,
				replacement: null,
			});
		}
	}

	if (
		droppedCompactPromptId &&
		!droppedIds.has(droppedCompactPromptId) &&
		droppedCompactPromptId !== anchorId
	) {
		drafts.push({
			type: "context_edit",
			targetId: droppedCompactPromptId,
			replacement: null,
		});
	}

	const supersededIds = new Set<string>([anchorId, ...droppedIds]);
	for (let i = orderedSummaries.length - 1; i >= 0; i--) {
		const sid = orderedSummaries[i];
		const eid = summaryEntryIds.get(sid);
		if (eid && supersededIds.has(eid)) {
			orderedSummaries.splice(i, 1);
		}
	}
	const normId = directive.id.toLowerCase();
	summaryEntryIds.set(normId, anchorId);
	orderedSummaries.push(normId);

	const rec: SummaryEntryRecord = {
		id: directive.id,
		entryId: anchorId,
		from_summary: directive.from_summary,
		from_all: fromAll || undefined,
		from_turn: directive.from_turn,
		to_turn: directive.to_turn,
		summary: directive.summary,
	};
	drafts.push({
		type: "custom",
		customType: SEKI_SUMMARY_ENTRY_TYPE,
		data: rec,
	});

	return { drafts, summaryEntryId: anchorId };
}

/**
 * Apply drafts in-memory to a MinimalProjectedEntry list so multi-compaction
 * batches in a single turn_end (and unit/property tests) see exact post-edit state.
 */
export function applyCompactionDrafts(
	entries: MinimalProjectedEntry[],
	drafts: CompactionDraft[],
): MinimalProjectedEntry[] {
	const edits = new Map<string, { content: string } | null>();
	for (const d of drafts) {
		if (d.type === "context_edit") {
			edits.set(d.targetId, d.replacement);
		}
	}
	const out: MinimalProjectedEntry[] = [];
	for (const ent of entries) {
		if (!edits.has(ent.sourceEntry.id)) {
			out.push(ent);
			continue;
		}
		const rep = edits.get(ent.sourceEntry.id);
		if (rep === null || rep === undefined) {
			continue;
		}
		const firstMsg = ent.messages[0] ?? { role: "assistant" };
		out.push({
			sourceEntry: { ...ent.sourceEntry },
			messages: [{ ...firstMsg, content: rep.content }],
		});
	}
	return out;
}

export function buildBatchCompactionDrafts(
	contextEntries: MinimalProjectedEntry[],
	batch: QueuedCompaction[],
	excludeEntryIds: Set<string>,
	summaryEntryIds: Map<string, string>,
	orderedSummaries: string[],
): { drafts: CompactionDraft[]; applied: string[] } {
	let working = contextEntries;
	const allDrafts: CompactionDraft[] = [];
	const applied: string[] = [];
	for (const directive of batch) {
		const { drafts } = buildCompactionDrafts(
			working,
			directive,
			excludeEntryIds,
			summaryEntryIds,
			orderedSummaries,
		);
		if (drafts.length > 0) {
			allDrafts.push(...drafts);
			applied.push(directive.id);
			working = applyCompactionDrafts(working, drafts);
		}
	}
	return { drafts: allDrafts, applied };
}
