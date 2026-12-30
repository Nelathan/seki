package store

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Nelathan/seki/internal/lang"
	"github.com/Nelathan/seki/internal/val"
)

// RecipeEntry is an immutable named L2 recipe (`fn name(params) { ... }`).
// Storing Source alongside the parsed AST keeps persistence closure-free.
type RecipeEntry struct {
	Name      string
	Params    []string
	Body      []lang.Stmt
	Source    string
	CreatedAt time.Time
}

// HandleEntry is a single immutable L2 binding.
type HandleEntry struct {
	Name      string
	Value     val.Value
	Exit      *val.ExitVal
	Duration  time.Duration
	Effect    val.EffectClass
	CreatedAt time.Time
}

// EffectEntry is one append-only record in the session's effect_log.
type EffectEntry struct {
	Seq       int
	CellTurn  int
	Step      int
	Class     val.EffectClass
	Action    string
	Undo      string
	Timestamp time.Time
}

// TurnRecord is one immutable entry in L3 cold history.
type TurnRecord struct {
	Turn      int
	Source    string
	Receipts  []string
	Emits     []string
	Error     string
	Timestamp time.Time
}

// HandleSnapshot is a compact deterministic L2 handle/recipe entry captured
// on a CompactionRecord so compacted banners show surviving L2 state without
// requiring the model to transcribe handle names manually.
type HandleSnapshot struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

const MaxCompactionHandles = 32

// CompactionRecord records an explicit chapter-end compaction without
// deleting the raw TurnRecords in L3.
type CompactionRecord struct {
	ID           string           `json:"id"`
	FromSummary  string           `json:"from_summary,omitempty"`
	FromAll      bool             `json:"from_all,omitempty"`
	FromTurn     int              `json:"from_turn"`
	ToTurn       int              `json:"to_turn"`
	Summary      string           `json:"summary"`
	Handles      []HandleSnapshot `json:"handles,omitempty"`
	TotalHandles int              `json:"total_handles,omitempty"`
	Timestamp    time.Time        `json:"timestamp"`
}

// SessionStore holds a single session's immutable L2 handles, append-only
// effect_log, and append-only L3 cold history.
type SessionStore struct {
	mu            sync.RWMutex
	ID            string
	dir           string
	spillBytes    int
	spillRefs     map[string]string
	handles       map[string]*HandleEntry
	handleOrder   []string
	recipes       map[string]*RecipeEntry
	recipeOrder   []string
	nextAutoID    int
	effects       []EffectEntry
	turns         []TurnRecord
	compactions   []CompactionRecord
	IsSubAgent    bool
	ParentSession string
	AgentID       string
	nextAgentID   int
	agents        map[string]*AgentRecord
	agentOrder    []string
	returnPayload *ReturnPayload
	warnings      []string
}

// AddWarning records a non-fatal persistence/recovery warning surfaced on the next cell receipt.
func (s *SessionStore) AddWarning(msg string) {
	if msg == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.warnings = append(s.warnings, msg)
}

// DrainWarnings returns and clears any pending session warnings.
func (s *SessionStore) DrainWarnings() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.warnings) == 0 {
		return nil
	}
	out := append([]string(nil), s.warnings...)
	s.warnings = nil
	return out
}

func NewSessionStore(id string) *SessionStore {
	return &SessionStore{
		ID:        id,
		spillRefs: make(map[string]string),
		handles:   make(map[string]*HandleEntry),
		recipes:   make(map[string]*RecipeEntry),
		agents:    make(map[string]*AgentRecord),
	}
}

// DefineRecipe records an immutable named L2 recipe.
func (s *SessionStore) DefineRecipe(name string, params []string, body []lang.Stmt, source string) (*RecipeEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.handles[name]; exists {
		return nil, fmt.Errorf("name %q is already bound as an L2 handle; choose a different recipe name", name)
	}
	if _, exists := s.recipes[name]; exists {
		return nil, fmt.Errorf("recipe %q is immutable and already defined; define a new name instead", name)
	}
	entry := &RecipeEntry{
		Name:      name,
		Params:    append([]string(nil), params...),
		Body:      body,
		Source:    source,
		CreatedAt: time.Now().UTC(),
	}
	s.recipes[name] = entry
	s.recipeOrder = append(s.recipeOrder, name)
	return entry, nil
}

// GetRecipe returns a bound L2 recipe if present.
func (s *SessionStore) GetRecipe(name string) (*RecipeEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.recipes[name]
	return r, ok
}

// ListRecipes returns all defined L2 recipes in definition order.
func (s *SessionStore) ListRecipes() []*RecipeEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*RecipeEntry, 0, len(s.recipeOrder))
	for _, name := range s.recipeOrder {
		out = append(out, s.recipes[name])
	}
	return out
}

// RecipeArities returns a snapshot of recipe name -> parameter count for preflight.
func (s *SessionStore) RecipeArities() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int, len(s.recipes))
	for k, r := range s.recipes {
		out[k] = len(r.Params)
	}
	return out
}

// RecipeBodies returns a snapshot of recipe name -> AST body statements for
// static analysis (such as AST-level @irreversible detection).
func (s *SessionStore) RecipeBodies() map[string][]lang.Stmt {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]lang.Stmt, len(s.recipes))
	for k, r := range s.recipes {
		out[k] = r.Body
	}
	return out
}

// Has reports whether a handle name is already bound in L2.
func (s *SessionStore) Has(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.handles[name]
	return ok
}

// Get returns a bound handle entry if present.
func (s *SessionStore) Get(name string) (*HandleEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.handles[name]
	return e, ok
}

// MetaSnapshot returns a snapshot of bound handle names -> Kind + projected byte size for preflight.
func (s *SessionStore) MetaSnapshot() map[string]val.HandleMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]val.HandleMeta, len(s.handles))
	for k, e := range s.handles {
		sz := 0
		switch x := e.Value.(type) {
		case *val.LinesVal:
			sz = x.Bytes
		case *val.BlobVal:
			sz = len(x.Data)
		case *val.JsonVal:
			sz = len(x.Raw)
		case *val.StringVal:
			sz = len(x.V)
		default:
			sz = len(e.Value.Project())
		}
		out[k] = val.HandleMeta{Kind: e.Value.Kind(), ByteSize: sz}
	}
	return out
}

// Bind records an immutable L2 handle. Rebinding an existing name fails.
func (s *SessionStore) Bind(name string, v val.Value, exit *val.ExitVal, dur time.Duration, effect val.EffectClass) (*HandleEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == "" {
		s.nextAutoID++
		name = fmt.Sprintf("h%d", s.nextAutoID)
		for {
			if _, exists := s.handles[name]; !exists {
				break
			}
			s.nextAutoID++
			name = fmt.Sprintf("h%d", s.nextAutoID)
		}
	} else if _, exists := s.handles[name]; exists {
		return nil, fmt.Errorf("handle %q is immutable and already bound; bind a new name instead", name)
	}
	entry := &HandleEntry{
		Name:      name,
		Value:     v,
		Exit:      exit,
		Duration:  dur,
		Effect:    effect,
		CreatedAt: time.Now().UTC(),
	}
	s.handles[name] = entry
	s.handleOrder = append(s.handleOrder, name)
	return entry, nil
}

// ListHandles returns all L2 handles in binding order.
func (s *SessionStore) ListHandles() []*HandleEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*HandleEntry, 0, len(s.handleOrder))
	for _, name := range s.handleOrder {
		out = append(out, s.handles[name])
	}
	return out
}

// LogEffect appends a mutating effect entry BEFORE execution per SPEC.md §4.
// For disk-backed sessions, it appends and fsyncs to effects.jsonl immediately
// so the audit entry survives a mid-cell daemon crash before Save() runs.
func (s *SessionStore) LogEffect(cellTurn, step int, class val.EffectClass, action, undo string) (EffectEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := EffectEntry{
		Seq:       len(s.effects) + 1,
		CellTurn:  cellTurn,
		Step:      step,
		Class:     class,
		Action:    action,
		Undo:      undo,
		Timestamp: time.Now().UTC(),
	}
	if s.dir != "" {
		if err := appendEffectLog(s.dir, e); err != nil {
			return EffectEntry{}, fmt.Errorf("persist effect_log before execution: %w", err)
		}
	}
	s.effects = append(s.effects, e)
	return e, nil
}

// ListEffects returns a copy of the session's append-only effect_log.
func (s *SessionStore) ListEffects() []EffectEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make([]EffectEntry, len(s.effects))
	copy(cp, s.effects)
	return cp
}

// NextTurn returns the next 1-based turn number without advancing it.
func (s *SessionStore) NextTurn() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.turns) + 1
}

// AppendTurn records a completed or partially-salvaged cell into L3 cold history.
func (s *SessionStore) AppendTurn(source string, receipts, emits []string, errMsg string) TurnRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := TurnRecord{
		Turn:      len(s.turns) + 1,
		Source:    source,
		Receipts:  append([]string(nil), receipts...),
		Emits:     append([]string(nil), emits...),
		Error:     errMsg,
		Timestamp: time.Now().UTC(),
	}
	s.turns = append(s.turns, rec)
	return rec
}

// RecordCompaction logs an explicit chapter compaction into L3 metadata,
// assigns a sequential summary ID ("s1", "s2", ...), and captures a capped
// deterministic snapshot of surviving L2 handles and recipes.
//
// Range modes:
//   - fromTarget == "": starts strictly after the latest summary (last.ToTurn+1,
//     or 1 if none exist), leaving earlier summaries byte-identical.
//   - fromTarget == "all": rolls up from turn 1.
//   - fromTarget == "sN": starts at summary sN's FromTurn, rolling up sN..latest
//     + subsequent turns while leaving earlier summaries untouched.
func (s *SessionStore) RecordCompaction(fromTarget string, currentTurn int, summary string) (CompactionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var fromSummary string
	var fromAll bool
	var fromTurn int

	if strings.EqualFold(fromTarget, "all") {
		fromAll = true
		fromTurn = 1
	} else if fromTarget != "" {
		found := false
		var ids []string
		for _, prev := range s.compactions {
			ids = append(ids, prev.ID)
			if strings.EqualFold(prev.ID, fromTarget) {
				fromSummary = prev.ID
				fromTurn = prev.FromTurn
				found = true
				break
			}
		}
		if !found {
			if len(ids) == 0 {
				return CompactionRecord{}, fmt.Errorf("unknown summary %q; no summaries exist yet (call compact(\"...\") without from=)", fromTarget)
			}
			return CompactionRecord{}, fmt.Errorf("unknown summary %q; available summaries: %s (or from=\"all\")", fromTarget, strings.Join(ids, ", "))
		}
	}

	if fromTurn <= 0 {
		if len(s.compactions) > 0 {
			fromTurn = s.compactions[len(s.compactions)-1].ToTurn + 1
		} else {
			fromTurn = 1
		}
	}
	toTurn := 1
	if currentTurn > 1 {
		toTurn = currentTurn - 1
	}
	if toTurn < fromTurn {
		toTurn = fromTurn
	}

	totalHandles := len(s.handleOrder) + len(s.recipeOrder)
	var snaps []HandleSnapshot
	if totalHandles > 0 {
		capN := totalHandles
		if capN > MaxCompactionHandles {
			capN = MaxCompactionHandles
		}
		snaps = make([]HandleSnapshot, 0, capN)
		for _, name := range s.handleOrder {
			if len(snaps) >= MaxCompactionHandles {
				break
			}
			h := s.handles[name]
			snaps = append(snaps, HandleSnapshot{
				Name:    h.Name,
				Summary: h.Value.Summary(),
			})
		}
		for _, name := range s.recipeOrder {
			if len(snaps) >= MaxCompactionHandles {
				break
			}
			r := s.recipes[name]
			snaps = append(snaps, HandleSnapshot{
				Name:    r.Name,
				Summary: fmt.Sprintf("fn(%s)", strings.Join(r.Params, ", ")),
			})
		}
	}

	id := fmt.Sprintf("s%d", len(s.compactions)+1)
	c := CompactionRecord{
		ID:           id,
		FromSummary:  fromSummary,
		FromAll:      fromAll,
		FromTurn:     fromTurn,
		ToTurn:       toTurn,
		Summary:      summary,
		Handles:      snaps,
		TotalHandles: totalHandles,
		Timestamp:    time.Now().UTC(),
	}
	s.compactions = append(s.compactions, c)
	return c, nil
}

// ListSummaries returns all recorded chapter summaries in L3 as a TableVal.
func (s *SessionStore) ListSummaries() *val.TableVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cols := []string{"id", "from_summary", "from_turn", "to_turn", "handles", "summary"}
	rows := make([]map[string]val.Value, 0, len(s.compactions))
	for _, c := range s.compactions {
		rows = append(rows, map[string]val.Value{
			"id":           &val.StringVal{V: c.ID},
			"from_summary": &val.StringVal{V: c.FromSummary},
			"from_turn":    &val.IntVal{V: int64(c.FromTurn)},
			"to_turn":      &val.IntVal{V: int64(c.ToTurn)},
			"handles":      &val.IntVal{V: int64(c.TotalHandles)},
			"summary":      &val.StringVal{V: c.Summary},
		})
	}
	return &val.TableVal{Columns: cols, Rows: rows}
}

// ZoomL3 returns raw turns in [fromTurn, toTurn] (1-based inclusive) as a TableVal.
func (s *SessionStore) ZoomL3(fromTurn, toTurn int) *val.TableVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cols := []string{"turn", "source", "receipts", "emits", "error"}
	var rows []map[string]val.Value
	for _, t := range s.turns {
		if t.Turn >= fromTurn && (toTurn <= 0 || t.Turn <= toTurn) {
			rows = append(rows, map[string]val.Value{
				"turn":     &val.IntVal{V: int64(t.Turn)},
				"source":   &val.StringVal{V: t.Source},
				"receipts": &val.StringVal{V: strings.Join(t.Receipts, "; ")},
				"emits":    &val.StringVal{V: strings.Join(t.Emits, "\n---\n")},
				"error":    &val.StringVal{V: t.Error},
			})
		}
	}
	return &val.TableVal{Columns: cols, Rows: rows}
}

// SearchL3 searches L3 cold history (source, receipts, emits, and errors) for
// a case-insensitive substring match.
func (s *SessionStore) SearchL3(pattern string) *val.TableVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	needle := strings.ToLower(pattern)
	cols := []string{"turn", "source", "receipts", "emits", "error"}
	var rows []map[string]val.Value
	for _, t := range s.turns {
		joined := strings.ToLower(
			t.Source + "\n" +
				strings.Join(t.Receipts, "\n") + "\n" +
				strings.Join(t.Emits, "\n") + "\n" +
				t.Error,
		)
		if strings.Contains(joined, needle) {
			rows = append(rows, map[string]val.Value{
				"turn":     &val.IntVal{V: int64(t.Turn)},
				"source":   &val.StringVal{V: t.Source},
				"receipts": &val.StringVal{V: strings.Join(t.Receipts, "; ")},
				"emits":    &val.StringVal{V: strings.Join(t.Emits, "\n---\n")},
				"error":    &val.StringVal{V: t.Error},
			})
		}
	}
	return &val.TableVal{Columns: cols, Rows: rows}
}
