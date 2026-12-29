package store

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Nelathan/seki/internal/val"
)

// ReturnPayload is recorded inside a child session when it commits
// `return_parent(...)` or `bail(...)`.
type ReturnPayload struct {
	Status    string // "completed", "bailed", "blocked", "needs_input"
	Narrative string
	Rendered  string
	Export    *val.RecordVal
	At        time.Time
}

// SpawnRequest is emitted by the daemon in an eval Response so the host client
// (e.g. pi) launches the asynchronous sub-agent LLM session.
type SpawnRequest struct {
	AgentID          string            `json:"agent_id"`
	Kind             string            `json:"kind"`        // "fork", "creature", "recall"
	OriginKind       string            `json:"origin_kind"` // "fork" or "creature" (preserved across recall chains)
	ChildSession     string            `json:"child_session"`
	ParentAgent      string            `json:"parent_agent,omitempty"`
	SourceTranscript string            `json:"source_transcript,omitempty"`
	TranscriptPath   string            `json:"transcript_path"`
	Goal             string            `json:"goal"`
	Model            string            `json:"model,omitempty"`
	Prompt           string            `json:"prompt,omitempty"`
	TimeoutMs        int64             `json:"timeout_ms"`
	MaxTokens        int64             `json:"max_tokens,omitempty"`
	InputSummary     map[string]string `json:"input_summary,omitempty"`
}

// AgentRecord tracks the lifecycle and immutable return artifacts of a single
// sub-agent run owned by a parent SessionStore.
type AgentRecord struct {
	ID               string
	HandleName       string // bound L2 handle name in trunk (e.g. "a_creature"); falls back to ID
	Kind             string // "fork", "creature", "recall"
	OriginKind       string // "fork" or "creature"
	ChildSession     string
	ParentAgent      string
	Goal             string
	Model            string
	Prompt           string
	TimeoutMs        int64
	MaxTokens        int64
	Status           string // "running", "completed", "bailed", "blocked", "needs_input", "stopped", "timed_out", "failed", "aborted"
	Narrative        string
	Rendered         string
	Export           *val.RecordVal
	Salvage          *val.RecordVal
	EffectsCommitted []EffectEntry
	Transcript       string
	Tokens           int64
	Error            string
	Notified         bool
	StartedAt        time.Time
	FinishedAt       time.Time
	done             chan struct{}
	waitAllCount     int
}

func (a *AgentRecord) IsTerminal() bool {
	return a.Status != "" && a.Status != "running"
}

func (a *AgentRecord) DoneChan() <-chan struct{} {
	return a.done
}

func (a *AgentRecord) Duration() time.Duration {
	if a.FinishedAt.IsZero() {
		if a.StartedAt.IsZero() {
			return 0
		}
		return time.Since(a.StartedAt)
	}
	return a.FinishedAt.Sub(a.StartedAt)
}

// ChildrenDir returns the directory under this session where child L1 JSONL
// transcripts are persisted for inspectability and recall continuity.
func (s *SessionStore) ChildrenDir() string {
	s.mu.RLock()
	dir := s.dir
	id := s.ID
	s.mu.RUnlock()
	if dir != "" {
		return filepath.Join(dir, "children")
	}
	return filepath.Join(SafeSessionDirName(id), "children")
}

// SetSubAgentMetadata marks this SessionStore as an isolated child session
// (enforcing no nested sub-agents and enabling return_parent / bail).
func (s *SessionStore) SetSubAgentMetadata(parentSession, agentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.IsSubAgent = true
	s.ParentSession = parentSession
	s.AgentID = agentID
}

// SubAgentInfo reports whether this store belongs to a sub-agent.
func (s *SessionStore) SubAgentInfo() (isSub bool, parentSession, agentID string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.IsSubAgent, s.ParentSession, s.AgentID
}

// SetReturn records the validated return_parent / bail payload on a child session.
func (s *SessionStore) SetReturn(p *ReturnPayload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.returnPayload = p
}

// GetReturn returns the committed ReturnPayload on a child session, if any.
func (s *SessionStore) GetReturn() *ReturnPayload {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.returnPayload
}

// SnapshotHandlesAsRecord returns all L2 handles in this session as an immutable
// RecordVal (used for PartialReturn / stopped salvage and L2 inspection).
func (s *SessionStore) SnapshotHandlesAsRecord() *val.RecordVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	order := make([]string, 0, len(s.handleOrder))
	fields := make(map[string]val.Value, len(s.handleOrder))
	for _, name := range s.handleOrder {
		h := s.handles[name]
		order = append(order, name)
		fields[name] = h.Value
	}
	return val.NewRecord(order, fields)
}

// CopyHandlesAndRecipesFrom copies immutable L2 handles and recipes from src
// into this (child) store without sharing mutable maps.
func (s *SessionStore) CopyHandlesAndRecipesFrom(src *SessionStore) {
	src.mu.RLock()
	handles := make([]*HandleEntry, 0, len(src.handleOrder))
	for _, name := range src.handleOrder {
		h := src.handles[name]
		cp := *h
		handles = append(handles, &cp)
	}
	recipes := make([]*RecipeEntry, 0, len(src.recipeOrder))
	for _, name := range src.recipeOrder {
		r := src.recipes[name]
		cp := *r
		recipes = append(recipes, &cp)
	}
	src.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range handles {
		if _, exists := s.handles[h.Name]; exists {
			continue
		}
		s.handles[h.Name] = h
		s.handleOrder = append(s.handleOrder, h.Name)
	}
	for _, r := range recipes {
		if _, exists := s.recipes[r.Name]; exists {
			continue
		}
		s.recipes[r.Name] = r
		s.recipeOrder = append(s.recipeOrder, r.Name)
	}
}

// RegisterAgent allocates a sequential agent ID ("a1", "a2", ...), creates its
// AgentRecord in the parent session, and returns the record and SpawnRequest.
func (s *SessionStore) RegisterAgent(kind, originKind, parentAgent, sourceTranscript, goal, model, prompt string, timeoutMs, maxTokens int64, inputSummary map[string]string) (*AgentRecord, SpawnRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if originKind == "" {
		originKind = kind
	}
	s.nextAgentID++
	id := fmt.Sprintf("a%d", s.nextAgentID)
	for {
		if _, exists := s.agents[id]; !exists {
			break
		}
		s.nextAgentID++
		id = fmt.Sprintf("a%d", s.nextAgentID)
	}
	childSess := fmt.Sprintf("%s__sub_%s", s.ID, id)
	var transcriptPath string
	if s.dir != "" {
		transcriptPath = filepath.Join(s.dir, "children", id+".jsonl")
	} else {
		transcriptPath = filepath.Join(SafeSessionDirName(s.ID), "children", id+".jsonl")
	}

	rec := &AgentRecord{
		ID:           id,
		Kind:         kind,
		OriginKind:   originKind,
		ChildSession: childSess,
		ParentAgent:  parentAgent,
		Goal:         goal,
		Model:        model,
		Prompt:       prompt,
		TimeoutMs:    timeoutMs,
		MaxTokens:    maxTokens,
		Status:       "running",
		Transcript:   transcriptPath,
		StartedAt:    time.Now().UTC(),
		done:         make(chan struct{}),
	}
	s.agents[id] = rec
	s.agentOrder = append(s.agentOrder, id)

	req := SpawnRequest{
		AgentID:          id,
		Kind:             kind,
		OriginKind:       originKind,
		ChildSession:     childSess,
		ParentAgent:      parentAgent,
		SourceTranscript: sourceTranscript,
		TranscriptPath:   transcriptPath,
		Goal:             goal,
		Model:            model,
		Prompt:           prompt,
		TimeoutMs:        timeoutMs,
		MaxTokens:        maxTokens,
		InputSummary:     inputSummary,
	}
	return rec, req
}

// GetAgent returns a copy-safe snapshot of an AgentRecord by ID (preserving
// the concurrency-safe done channel reference) so readers never race with
// concurrent CompleteAgent or MarkAgentNotified mutations.
func (s *SessionStore) GetAgent(id string) (*AgentRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.agents[id]
	if !ok {
		return nil, false
	}
	cp := *rec
	if rec.EffectsCommitted != nil {
		cp.EffectsCommitted = append([]EffectEntry(nil), rec.EffectsCommitted...)
	}
	return &cp, true
}

// SetAgentHandleName records the trunk L2 variable name bound to an agent
// (e.g. `a_creature = creature(...)`) so notifications reference the handle
// name the agent actually bound.
func (s *SessionStore) SetAgentHandleName(id, handleName string) {
	if handleName == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.agents[id]; ok && rec.HandleName == "" {
		rec.HandleName = handleName
	}
}

// AddAgentWaiter / RemoveAgentWaiter track active wait()/wait_all() callers
// guaranteed to consume this agent's terminal state on completion so the host
// does not double-deliver an async steering message right after wait* returns.
func (s *SessionStore) AddAgentWaiter(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.agents[id]; ok {
		rec.waitAllCount++
	}
}

func (s *SessionStore) RemoveAgentWaiter(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.agents[id]; ok && rec.waitAllCount > 0 {
		rec.waitAllCount--
	}
}

// SnapshotAgent returns a value snapshot of an AgentRecord under lock.
func (s *SessionStore) SnapshotAgent(id string) (AgentRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.agents[id]
	if !ok {
		return AgentRecord{}, false
	}
	cp := *rec
	if rec.EffectsCommitted != nil {
		cp.EffectsCommitted = append([]EffectEntry(nil), rec.EffectsCommitted...)
	}
	return cp, true
}

// ListAgents returns value snapshots of all AgentRecords in creation order.
func (s *SessionStore) ListAgents() []AgentRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AgentRecord, 0, len(s.agentOrder))
	for _, id := range s.agentOrder {
		rec := s.agents[id]
		cp := *rec
		if rec.EffectsCommitted != nil {
			cp.EffectsCommitted = append([]EffectEntry(nil), rec.EffectsCommitted...)
		}
		out = append(out, cp)
	}
	return out
}

// MarkAgentNotified marks a terminal agent as delivered to trunk's L1 context
// so subsequent resumes do not re-emit the same notification.
func (s *SessionStore) MarkAgentNotified(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.agents[id]; ok {
		rec.Notified = true
	}
}

// CompleteAgent finalizes a running AgentRecord with its committed ReturnPayload
// (or PartialReturn salvage) and closes its done channel so waiters wake up.
// Returns (snapshot, alreadyNotified, error) where alreadyNotified is true if
// trunk already observed or is actively waiting to consume this agent via wait*.
func (s *SessionStore) CompleteAgent(
	id string,
	status string,
	narrative string,
	rendered string,
	export *val.RecordVal,
	salvage *val.RecordVal,
	effects []EffectEntry,
	transcript string,
	tokens int64,
	errMsg string,
	notified bool,
) (AgentRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.agents[id]
	if !ok {
		return AgentRecord{}, false, fmt.Errorf("unknown agent %q", id)
	}
	if rec.IsTerminal() {
		already := rec.Notified || rec.waitAllCount > 0
		if notified || already {
			rec.Notified = true
		}
		cp := *rec
		if rec.EffectsCommitted != nil {
			cp.EffectsCommitted = append([]EffectEntry(nil), rec.EffectsCommitted...)
		}
		return cp, already, nil
	}
	if status == "" {
		status = "stopped"
	}
	rec.Status = status
	rec.Narrative = narrative
	rec.Rendered = rendered
	rec.Export = export
	// Clean completed runs expose explicit `export`; omit noisy inherited trunk
	// handles from `salvage` unless the branch stopped/bailed/failed/timed_out.
	if status == "completed" {
		rec.Salvage = nil
	} else {
		rec.Salvage = salvage
	}
	rec.EffectsCommitted = append([]EffectEntry(nil), effects...)
	if transcript != "" {
		rec.Transcript = transcript
	}
	rec.Tokens = tokens
	rec.Error = errMsg
	already := rec.Notified || rec.waitAllCount > 0
	rec.Notified = notified || already
	rec.FinishedAt = time.Now().UTC()
	if rec.done != nil {
		close(rec.done)
	}
	cp := *rec
	if rec.EffectsCommitted != nil {
		cp.EffectsCommitted = append([]EffectEntry(nil), rec.EffectsCommitted...)
	}
	return cp, already, nil
}

// FormatAgentNotification renders the compact L1 steering message delivered to
// trunk when a sub-agent returns, bails, stops, or times out.
func FormatAgentNotification(rec AgentRecord) string {
	var sb strings.Builder
	ref := rec.ID
	headerName := rec.ID
	meta := make([]string, 0, 5)
	if rec.HandleName != "" && rec.HandleName != rec.ID {
		ref = rec.HandleName
		headerName = rec.HandleName
		meta = append(meta, rec.ID)
	}
	meta = append(meta, rec.Kind, rec.Status)
	if d := rec.Duration(); d > 0 {
		meta = append(meta, val.FormatDuration(d))
	}
	if rec.Tokens > 0 {
		meta = append(meta, fmt.Sprintf("%d tok", rec.Tokens))
	}
	sb.WriteString(fmt.Sprintf("[seki agent %s (%s)]\n", headerName, strings.Join(meta, " | ")))

	if rec.Narrative != "" {
		sb.WriteString(rec.Narrative)
		sb.WriteByte('\n')
	} else if rec.Error != "" {
		sb.WriteString("error: " + rec.Error + "\n")
	}
	if rec.Rendered != "" {
		sb.WriteString("--- rendered ---\n")
		sb.WriteString(rec.Rendered)
		if !strings.HasSuffix(rec.Rendered, "\n") {
			sb.WriteByte('\n')
		}
	}

	if rec.Export != nil && len(rec.Export.Order) > 0 {
		sb.WriteString("export (" + ref + ".export): " + formatRecordFieldsInline(rec.Export) + "\n")
	}
	if rec.Salvage != nil && len(rec.Salvage.Order) > 0 && rec.Status != "completed" {
		sb.WriteString("salvage (" + ref + ".salvage): " + formatRecordFieldsInline(rec.Salvage) + "\n")
	}
	if len(rec.EffectsCommitted) > 0 {
		sb.WriteString(fmt.Sprintf("effects_committed (%s.effects): %d mutating step(s)\n", ref, len(rec.EffectsCommitted)))
	}
	if rec.Transcript != "" {
		sb.WriteString("transcript: " + rec.Transcript + "\n")
	}
	if rec.Status != "completed" {
		sb.WriteString(fmt.Sprintf("(Inspect %s.salvage / %s.transcript or continue with recall(%s, \"...\", inputs={...}).)\n", ref, ref, ref))
	}
	return strings.TrimRight(sb.String(), "\n")
}

func formatRecordFieldsInline(r *val.RecordVal) string {
	if r == nil || len(r.Order) == 0 {
		return "{}"
	}
	parts := make([]string, 0, len(r.Order))
	keys := r.Order
	const maxKeys = 10
	extra := 0
	if len(keys) > maxKeys {
		extra = len(keys) - maxKeys
		keys = keys[:maxKeys]
	}
	for _, k := range keys {
		v := r.Fields[k]
		if v == nil {
			parts = append(parts, k+": null")
		} else {
			parts = append(parts, k+": "+v.Summary())
		}
	}
	if extra > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", extra))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// AgentEffectsTable converts EffectEntry slice into a seki TableVal.
func AgentEffectsTable(effects []EffectEntry) *val.TableVal {
	cols := []string{"seq", "turn", "step", "class", "action", "undo"}
	rows := make([]map[string]val.Value, 0, len(effects))
	for _, e := range effects {
		rows = append(rows, map[string]val.Value{
			"seq":    &val.IntVal{V: int64(e.Seq)},
			"turn":   &val.IntVal{V: int64(e.CellTurn)},
			"step":   &val.IntVal{V: int64(e.Step)},
			"class":  &val.StringVal{V: string(e.Class)},
			"action": &val.StringVal{V: e.Action},
			"undo":   &val.StringVal{V: e.Undo},
		})
	}
	return &val.TableVal{Columns: cols, Rows: rows}
}

// SummarizeInputRecord builds a map of handle name -> 1-line summary for a child prompt.
func SummarizeInputRecord(r *val.RecordVal) map[string]string {
	if r == nil || len(r.Order) == 0 {
		return nil
	}
	out := make(map[string]string, len(r.Order))
	keys := append([]string(nil), r.Order...)
	sort.Strings(keys)
	for _, k := range keys {
		if v := r.Fields[k]; v != nil {
			out[k] = v.Summary()
		} else {
			out[k] = "null"
		}
	}
	return out
}
