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

// CompactionRecord records an explicit chapter-end compaction without
// deleting the raw TurnRecords in L3.
type CompactionRecord struct {
	FromTurn  int
	ToTurn    int
	Summary   string
	Timestamp time.Time
}

// SessionStore holds a single session's immutable L2 handles, append-only
// effect_log, and append-only L3 cold history.
type SessionStore struct {
	mu          sync.RWMutex
	ID          string
	dir         string
	spillBytes  int
	spillRefs   map[string]string
	handles     map[string]*HandleEntry
	handleOrder []string
	recipes     map[string]*RecipeEntry
	recipeOrder []string
	nextAutoID  int
	effects     []EffectEntry
	turns       []TurnRecord
	compactions []CompactionRecord
}

func NewSessionStore(id string) *SessionStore {
	return &SessionStore{
		ID:        id,
		spillRefs: make(map[string]string),
		handles:   make(map[string]*HandleEntry),
		recipes:   make(map[string]*RecipeEntry),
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
func (s *SessionStore) LogEffect(cellTurn, step int, class val.EffectClass, action, undo string) EffectEntry {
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
	s.effects = append(s.effects, e)
	return e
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

// RecordCompaction logs an explicit range compaction into L3 metadata.
func (s *SessionStore) RecordCompaction(fromTurn, toTurn int, summary string) CompactionRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := CompactionRecord{
		FromTurn:  fromTurn,
		ToTurn:    toTurn,
		Summary:   summary,
		Timestamp: time.Now().UTC(),
	}
	s.compactions = append(s.compactions, c)
	return c
}

// ZoomL3 returns raw turns in [fromTurn, toTurn] (1-based inclusive) as a TableVal.
func (s *SessionStore) ZoomL3(fromTurn, toTurn int) *val.TableVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cols := []string{"turn", "source", "receipts", "error"}
	var rows []map[string]val.Value
	for _, t := range s.turns {
		if t.Turn >= fromTurn && (toTurn <= 0 || t.Turn <= toTurn) {
			rows = append(rows, map[string]val.Value{
				"turn":     &val.IntVal{V: int64(t.Turn)},
				"source":   &val.StringVal{V: t.Source},
				"receipts": &val.StringVal{V: strings.Join(t.Receipts, "; ")},
				"error":    &val.StringVal{V: t.Error},
			})
		}
	}
	return &val.TableVal{Columns: cols, Rows: rows}
}

// SearchL3 searches L3 cold history for a case-insensitive substring match.
func (s *SessionStore) SearchL3(pattern string) *val.TableVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	needle := strings.ToLower(pattern)
	cols := []string{"turn", "source", "receipts", "error"}
	var rows []map[string]val.Value
	for _, t := range s.turns {
		joined := strings.ToLower(t.Source + "\n" + strings.Join(t.Receipts, "\n") + "\n" + t.Error)
		if strings.Contains(joined, needle) {
			rows = append(rows, map[string]val.Value{
				"turn":     &val.IntVal{V: int64(t.Turn)},
				"source":   &val.StringVal{V: t.Source},
				"receipts": &val.StringVal{V: strings.Join(t.Receipts, "; ")},
				"error":    &val.StringVal{V: t.Error},
			})
		}
	}
	return &val.TableVal{Columns: cols, Rows: rows}
}
