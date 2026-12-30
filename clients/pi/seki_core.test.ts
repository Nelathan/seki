import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
	applyCompactionDrafts,
	buildBatchCompactionDrafts,
	buildCompactionDrafts,
	formatSummaryBanner,
	type MinimalProjectedEntry,
	type QueuedCompaction,
} from "./seki_core.ts";

function userEntry(id: string, text: string): MinimalProjectedEntry {
	return {
		sourceEntry: { id, type: "message", message: { role: "user", content: text } },
		messages: [{ role: "user", content: text }],
	};
}

function assistantEntry(id: string, text: string): MinimalProjectedEntry {
	return {
		sourceEntry: { id, type: "message", message: { role: "assistant", content: text } },
		messages: [{ role: "assistant", content: text }],
	};
}

function toolResultEntry(id: string, text: string): MinimalProjectedEntry {
	return {
		sourceEntry: { id, type: "message", message: { role: "toolResult", content: text } },
		messages: [{ role: "toolResult", content: text }],
	};
}

describe("seki compaction core", () => {
	it("preserves original and mid-chapter user messages verbatim on model compaction", () => {
		const entries: MinimalProjectedEntry[] = [
			userEntry("u1", "TASK: migrate the DB. NEVER touch prod."),
			assistantEntry("a1", "call 1"),
			toolResultEntry("r1", "res 1"),
			userEntry("u2", "Also keep backups in /tmp/bak."),
			assistantEntry("a2", "call 2"),
			toolResultEntry("r2", "res 2"),
			assistantEntry("a3", "call compact"),
			toolResultEntry("r3", "compact ok"),
		];
		const exclude = new Set(["a3", "r3"]);
		const summaryIds = new Map<string, string>();
		const ordered: string[] = [];

		const directive: QueuedCompaction = {
			id: "s1",
			from_turn: 1,
			to_turn: 2,
			summary: "checked schema",
			handles: [{ name: "schema", summary: "Lines(40 lines, 1 KB)" }],
			total_handles: 1,
		};

		const { drafts } = buildCompactionDrafts(entries, directive, exclude, summaryIds, ordered);
		const after = applyCompactionDrafts(entries, drafts);

		// Every real user message must survive verbatim in order.
		const users = after.filter((e) => e.messages[0]?.role === "user").map((e) => e.messages[0]?.content);
		assert.deepEqual(users, [
			"TASK: migrate the DB. NEVER touch prod.",
			"Also keep backups in /tmp/bak.",
		]);

		// Intermediate assistant/toolResult entries are collapsed to one summary on an assistant slot.
		assert.equal(after.length, 5); // u1, u2, s1(at a2), a3, r3
		assert.equal(after[2].sourceEntry.id, "a2");
		assert.equal(after[2].messages[0].role, "assistant");
		const banner = String(after[2].messages[0].content);
		assert.match(banner, /\[seki summary s1 \(turns 1\.\.2\)\]/);
		assert.match(banner, /checked schema/);
		assert.match(banner, /schema: Lines\(40 lines, 1 KB\)/);
		assert.match(banner, /l3\.zoom\(1, 2\)/);
	});

	it("keeps earlier summary byte-identical on s2 and rolls up from s2 on s3", () => {
		let entries: MinimalProjectedEntry[] = [
			userEntry("u1", "Original task"),
			assistantEntry("a1", "step 1"),
			toolResultEntry("r1", "ok 1"),
			assistantEntry("a2", "compact s1"),
			toolResultEntry("r2", "s1 ok"),
		];
		const summaryIds = new Map<string, string>();
		const ordered: string[] = [];

		const d1 = buildCompactionDrafts(
			entries,
			{ id: "s1", from_turn: 1, to_turn: 1, summary: "ch1" },
			new Set(["a2", "r2"]),
			summaryIds,
			ordered,
		);
		entries = applyCompactionDrafts(entries, d1.drafts);
		const s1EntryBefore = entries.find((e) => e.sourceEntry.id === d1.summaryEntryId);
		assert.ok(s1EntryBefore);
		const s1Banner = String(s1EntryBefore.messages[0].content);

		// Add chapter 2 turns and compact s2.
		entries = [
			...entries,
			userEntry("u2", "Followup 2"),
			assistantEntry("a3", "step 2"),
			toolResultEntry("r3", "ok 2"),
			assistantEntry("a4", "compact s2"),
			toolResultEntry("r4", "s2 ok"),
		];
		const d2 = buildCompactionDrafts(
			entries,
			{ id: "s2", from_turn: 2, to_turn: 3, summary: "ch2" },
			new Set(["a4", "r4"]),
			summaryIds,
			ordered,
		);
		entries = applyCompactionDrafts(entries, d2.drafts);

		// s1 must be untouched and byte-identical for KV-cache prefix hits.
		const s1EntryAfter = entries.find((e) => e.sourceEntry.id === d1.summaryEntryId);
		assert.equal(String(s1EntryAfter?.messages[0].content), s1Banner);
		assert.deepEqual(ordered, ["s1", "s2"]);

		// Add chapter 3 and roll up from s2 -> s3; s1 stays untouched, u1 & u2 & u3 stay verbatim.
		entries = [
			...entries,
			userEntry("u3", "Followup 3"),
			assistantEntry("a5", "step 3"),
			toolResultEntry("r5", "ok 3"),
			assistantEntry("a6", "compact s3"),
			toolResultEntry("r6", "s3 ok"),
		];
		const d3 = buildCompactionDrafts(
			entries,
			{ id: "s3", from_summary: "s2", from_turn: 2, to_turn: 5, summary: "ch2+3" },
			new Set(["a6", "r6"]),
			summaryIds,
			ordered,
		);
		entries = applyCompactionDrafts(entries, d3.drafts);

		assert.equal(String(entries.find((e) => e.sourceEntry.id === d1.summaryEntryId)?.messages[0].content), s1Banner);
		assert.deepEqual(ordered, ["s1", "s3"]);
		const users = entries.filter((e) => e.messages[0]?.role === "user").map((e) => e.messages[0]?.content);
		assert.deepEqual(users, ["Original task", "Followup 2", "Followup 3"]);
	});

	it("preserves U1 and last turn on /seki-compact while dropping synthetic prompt", () => {
		const entries: MinimalProjectedEntry[] = [
			userEntry("u1", "Original task"),
			assistantEntry("a1", "work 1"),
			toolResultEntry("r1", "res 1"),
			userEntry("u2", "Latest user turn"),
			assistantEntry("a2", "work 2"),
			toolResultEntry("r2", "res 2"),
			userEntry("uc", "[seki-compact] Compact turns..."),
			assistantEntry("ac", "compact call"),
			toolResultEntry("rc", "compact res"),
		];
		const summaryIds = new Map<string, string>();
		const ordered: string[] = [];

		const { drafts } = buildCompactionDrafts(
			entries,
			{ id: "s1", from_turn: 1, to_turn: 2, summary: "ch1", keepLastTurn: true },
			new Set(["ac", "rc"]),
			summaryIds,
			ordered,
		);
		const after = applyCompactionDrafts(entries, drafts);
		const ids = after.map((e) => e.sourceEntry.id);
		assert.deepEqual(ids, ["u1", "a1", "u2", "a2", "r2", "ac", "rc"]);
		assert.equal(after[0].messages[0].content, "Original task");
		assert.match(String(after[1].messages[0].content), /\[seki summary s1/);
	});

	it("handles multi-compaction batches in one turn_end cleanly", () => {
		const entries: MinimalProjectedEntry[] = [
			userEntry("u1", "Task 1"),
			assistantEntry("a1", "work 1"),
			toolResultEntry("r1", "res 1"),
			userEntry("u2", "Task 2"),
			assistantEntry("a2", "work 2"),
			toolResultEntry("r2", "res 2"),
			assistantEntry("a3", "final"),
			toolResultEntry("r3", "final res"),
		];
		const summaryIds = new Map<string, string>();
		const ordered: string[] = [];
		const { drafts, applied } = buildBatchCompactionDrafts(
			entries,
			[
				{ id: "s1", from_turn: 1, to_turn: 1, summary: "first" },
				{ id: "s2", from_all: true, from_turn: 1, to_turn: 2, summary: "all" },
			],
			new Set(["a3", "r3"]),
			summaryIds,
			ordered,
		);
		assert.deepEqual(applied, ["s1", "s2"]);
		const after = applyCompactionDrafts(entries, drafts);
		const users = after.filter((e) => e.messages[0]?.role === "user").map((e) => e.messages[0]?.content);
		assert.deepEqual(users, ["Task 1", "Task 2"]);
		assert.deepEqual(ordered, ["s2"]);
	});

	it("property: arbitrary compaction sequences never lose any real user message", () => {
		let entries: MinimalProjectedEntry[] = [];
		const expectedUsers: string[] = [];
		const summaryIds = new Map<string, string>();
		const ordered: string[] = [];
		let step = 0;
		let sumNum = 0;

		for (let chapter = 1; chapter <= 8; chapter++) {
			const uText = `User instruction #${chapter}`;
			expectedUsers.push(uText);
			entries.push(userEntry(`u${chapter}`, uText));
			for (let k = 0; k < 2; k++) {
				step++;
				entries.push(assistantEntry(`a${step}`, `work ${step}`));
				entries.push(toolResultEntry(`r${step}`, `res ${step}`));
			}
			const curA = `ca${chapter}`;
			const curR = `cr${chapter}`;
			entries.push(assistantEntry(curA, "compact"));
			entries.push(toolResultEntry(curR, "ok"));

			sumNum++;
			const directive: QueuedCompaction = {
				id: `s${sumNum}`,
				from_turn: 1,
				to_turn: step,
				summary: `summary ${sumNum}`,
				from_summary: chapter === 5 && ordered.length >= 2 ? ordered[1] : undefined,
				from_all: chapter === 7,
			};
			const { drafts } = buildCompactionDrafts(
				entries,
				directive,
				new Set([curA, curR]),
				summaryIds,
				ordered,
			);
			entries = applyCompactionDrafts(entries, drafts);

			const actualUsers = entries
				.filter((e) => e.sourceEntry.type === "message" && e.messages[0]?.role === "user")
				.map((e) => e.messages[0]?.content);
			assert.deepEqual(actualUsers, expectedUsers);
			// No orphaned toolResult without preceding assistant in compacted entries.
			for (let i = 0; i < entries.length; i++) {
				if (entries[i].messages[0]?.role === "toolResult") {
					assert.ok(i > 0, "toolResult cannot be first entry");
					const prevRole = entries[i - 1].messages[0]?.role;
					assert.ok(prevRole === "assistant" || prevRole === "toolResult");
				}
			}
		}
	});

	it("formats banner overflow count when total_handles exceeds listed handles", () => {
		const banner = formatSummaryBanner({
			id: "s1",
			from_turn: 1,
			to_turn: 4,
			summary: "done",
			handles: [{ name: "h1", summary: "Lines(10 lines, 100 B)" }],
			total_handles: 35,
		});
		assert.match(banner, /\+34 more/);
		assert.match(banner, /h1: Lines\(10 lines, 100 B\)/);
	});
});
