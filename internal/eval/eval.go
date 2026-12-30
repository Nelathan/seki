package eval

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Nelathan/seki/internal/exec"
	"github.com/Nelathan/seki/internal/lang"
	"github.com/Nelathan/seki/internal/preflight"
	"github.com/Nelathan/seki/internal/store"
	"github.com/Nelathan/seki/internal/val"
)

// FailureReceipt is emitted when statement k fails or is interrupted; handles
// from statements 1..k-1 remain intact in L2 (roll-forward salvage).
type FailureReceipt struct {
	Step             int
	Error            string
	SalvagedHandles  map[string]string
	EffectsCommitted []store.EffectEntry
}

func (f *FailureReceipt) Format() string {
	var sb strings.Builder
	sb.WriteString("FailureReceipt {\n")
	sb.WriteString(fmt.Sprintf("  step: %d,\n", f.Step))
	sb.WriteString(fmt.Sprintf("  error: %q,\n", f.Error))

	keys := make([]string, 0, len(f.SalvagedHandles))
	for k := range f.SalvagedHandles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sb.WriteString("  salvaged_handles: {")
	for i, k := range keys {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(fmt.Sprintf(" %s: %s", k, f.SalvagedHandles[k]))
	}
	if len(keys) > 0 {
		sb.WriteString(" ")
	}
	sb.WriteString("},\n")

	sb.WriteString("  effects_committed: [")
	for i, e := range f.EffectsCommitted {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(fmt.Sprintf(" { step: %d, class: %q, action: %q, undo: %q }", e.Step, e.Class, e.Action, e.Undo))
	}
	if len(f.EffectsCommitted) > 0 {
		sb.WriteString(" ")
	}
	sb.WriteString("]\n")
	sb.WriteString("}")
	return sb.String()
}

// EmitOutput is a single explicit L1 projection from emit(...).
type EmitOutput struct {
	Label string `json:"label,omitempty"`
	Text  string `json:"text"`
}

// CellResult is the L1 output returned to the model after evaluating a cell.
type CellResult struct {
	Turn         int
	Receipts     []string
	Emits        []EmitOutput
	Compactions  []store.CompactionRecord
	Spawns       []store.SpawnRequest
	Returned     bool
	ReturnStatus string
	Failure      *FailureReceipt
}

// SessionProvider allows the evaluator to create and persist isolated child
// L2 SessionStores for fork/creature/recall without depending on daemon.
type SessionProvider interface {
	GetOrCreateChildStore(childSessionID string) *store.SessionStore
	GetExistingStore(sessionID string) (*store.SessionStore, bool)
	SaveStore(st *store.SessionStore) error
}

// Evaluator executes parsed cells against a SessionStore and Runner.
type Evaluator struct {
	Store            *store.SessionStore
	Runner           *exec.Runner
	Sessions         SessionProvider
	OnSpawn          func(store.SpawnRequest)       // optional hook for streaming mid-cell spawns to host
	localChildren    map[string]*store.SessionStore // fallback when Sessions is nil (unit tests)
	currentCwd       string
	currentEnv       []string
	currentBindName  string
	env              []map[string]val.Value
	whereRow         map[string]val.Value // active row fields during shorthand `where`
	recipeDepth      int
	cellComp         []store.CompactionRecord
	cellSpawns       []store.SpawnRequest
	cellReturned     bool
	cellReturnStatus string
}

const maxRecipeDepth = 32

func New(st *store.SessionStore, r *exec.Runner) *Evaluator {
	return &Evaluator{Store: st, Runner: r}
}

func (ev *Evaluator) pushEnv(frame map[string]val.Value) {
	ev.env = append(ev.env, frame)
}

func (ev *Evaluator) popEnv() {
	if len(ev.env) > 0 {
		ev.env = ev.env[:len(ev.env)-1]
	}
}

func (ev *Evaluator) lookupIdent(name string) (val.Value, bool) {
	if name == "local" {
		return val.LocalTargetAt(ev.currentCwd), true
	}
	for i := len(ev.env) - 1; i >= 0; i-- {
		if v, ok := ev.env[i][name]; ok {
			return v, true
		}
	}
	if ev.whereRow != nil {
		if v, ok := ev.whereRow[name]; ok {
			if v == nil {
				return &val.NullVal{}, true
			}
			return v, true
		}
		// Inside shorthand `where`, missing table columns evaluate to null
		// unless bound as an outer L2 handle.
		if entry, ok := ev.Store.Get(name); ok {
			return entry.Value, true
		}
		return &val.NullVal{}, true
	}
	if entry, ok := ev.Store.Get(name); ok {
		return entry.Value, true
	}
	return nil, false
}

// EvalCell parses, preflight-checks, and runs a cell with roll-forward salvage.
func (ev *Evaluator) EvalCell(ctx context.Context, src string) *CellResult {
	return ev.EvalCellWithCwd(ctx, src, "")
}

// EvalCellWithCwd evaluates a cell with an explicit caller working directory so
// a shared persistent daemon resolves relative paths and local() targets in the
// caller's directory.
func (ev *Evaluator) EvalCellWithCwd(ctx context.Context, src, cwd string) *CellResult {
	return ev.EvalCellWithOptions(ctx, src, cwd, nil)
}

// EvalCellWithOptions evaluates a cell with explicit caller working directory
// and environment variables (forwarded per request so commands and local shell
// preflight see the caller's PATH/virtualenv/credentials).
func (ev *Evaluator) EvalCellWithOptions(ctx context.Context, src, cwd string, env []string) *CellResult {
	ev.currentCwd = cwd
	ev.currentEnv = env
	if len(env) > 0 {
		ctx = exec.WithEnv(ctx, env)
	}
	ev.cellComp = nil
	ev.cellSpawns = nil
	ev.cellReturned = false
	ev.cellReturnStatus = ""
	turn := ev.Store.NextTurn()
	res := &CellResult{Turn: turn}

	cell, err := lang.ParseCell(src)
	if err != nil {
		res.Failure = &FailureReceipt{Step: 1, Error: err.Error(), SalvagedHandles: map[string]string{}}
		ev.Store.AppendTurn(src, nil, nil, err.Error())
		return res
	}

	localShells := exec.AvailableLocalShells(env)
	if err := preflight.CheckWithOptions(cell, ev.Store.MetaSnapshot(), ev.Store.RecipeArities(), localShells); err != nil {
		step := 1
		if d, ok := err.(*preflight.Diagnostic); ok {
			step = d.Step
		}
		res.Failure = &FailureReceipt{Step: step, Error: err.Error(), SalvagedHandles: map[string]string{}}
		ev.Store.AppendTurn(src, nil, nil, err.Error())
		return res
	}

	salvaged := make(map[string]string)
	var committedEffects []store.EffectEntry

	finalize := func(errMsg string) *CellResult {
		// Always propagate committed compactions and spawns even when a later
		// statement in the same cell fails or is interrupted so host L1 stays
		// in sync with daemon L2/L3.
		res.Compactions = append([]store.CompactionRecord(nil), ev.cellComp...)
		res.Spawns = append([]store.SpawnRequest(nil), ev.cellSpawns...)
		res.Returned = ev.cellReturned
		res.ReturnStatus = ev.cellReturnStatus
		ev.Store.AppendTurn(src, res.Receipts, emitTexts(res.Emits), errMsg)
		return res
	}

	for idx, stmt := range cell.Stmts {
		step := idx + 1
		if ctx.Err() != nil {
			res.Failure = &FailureReceipt{
				Step:             step,
				Error:            "interrupted (SIGINT); prior handles salvaged",
				SalvagedHandles:  salvaged,
				EffectsCommitted: committedEffects,
			}
			return finalize(res.Failure.Error)
		}

		start := time.Now()
		if fnStmt, ok := stmt.(*lang.FnStmt); ok {
			rec, err := ev.Store.DefineRecipe(fnStmt.Name, fnStmt.Params, fnStmt.Body, fnStmt.Source)
			if err != nil {
				res.Failure = &FailureReceipt{
					Step:             step,
					Error:            err.Error(),
					SalvagedHandles:  salvaged,
					EffectsCommitted: committedEffects,
				}
				return finalize(err.Error())
			}
			sig := fmt.Sprintf("fn(%s)", strings.Join(rec.Params, ", "))
			salvaged[rec.Name] = sig
			res.Receipts = append(res.Receipts, fmt.Sprintf("%s: %s | exit=0 | %s | %s", rec.Name, sig, val.FormatDuration(time.Since(start)), val.EffectReadonly))
			continue
		}

		var bindName string
		var expr lang.Expr
		switch s := stmt.(type) {
		case *lang.AssignStmt:
			bindName = s.Name
			expr = s.Expr
		case *lang.ExprStmt:
			expr = s.Expr
		}

		ev.currentBindName = bindName
		v, exitVal, effect, emitted, stepEffects, err := ev.evalExpr(ctx, turn, step, expr)
		ev.currentBindName = ""
		committedEffects = append(committedEffects, stepEffects...)
		if err != nil {
			errMsg := err.Error()
			// Preserve captured output handle on non-zero exit / kill timeout so the
			// agent can inspect or slice it without re-running the command.
			if isNonNilValue(v) {
				dur := time.Since(start)
				if entry, bindErr := ev.Store.Bind(bindName, v, exitVal, dur, effect); bindErr == nil {
					salvaged[entry.Name] = entry.Value.Summary()
					res.Receipts = append(res.Receipts, val.FormatReceipt(entry.Name, entry.Value, entry.Exit, entry.Duration, entry.Effect))
					if preview := tailPreview(v, 10, 512); preview != "" {
						errMsg = fmt.Sprintf("%s (saved as %s; tail: %s)", errMsg, entry.Name, preview)
					} else {
						errMsg = fmt.Sprintf("%s (saved as %s)", errMsg, entry.Name)
					}
				}
			}
			res.Failure = &FailureReceipt{
				Step:             step,
				Error:            errMsg,
				SalvagedHandles:  salvaged,
				EffectsCommitted: committedEffects,
			}
			return finalize(errMsg)
		}

		if len(emitted) > 0 {
			res.Emits = append(res.Emits, emitted...)
			// Bare `expr | emit` projects to L1 without binding a throwaway auto-handle;
			// named `x = expr | emit` and `expr | peek` still bind in L2.
			if bindName == "" && endsWithEmit(expr) {
				continue
			}
		}

		if ev.cellReturned {
			res.Receipts = append(res.Receipts, fmt.Sprintf("return_parent: %s | exit=0 | %s | %s", ev.cellReturnStatus, val.FormatDuration(time.Since(start)), val.EffectReadonly))
			break
		}

		dur := time.Since(start)
		entry, err := ev.Store.Bind(bindName, v, exitVal, dur, effect)
		if err != nil {
			res.Failure = &FailureReceipt{
				Step:             step,
				Error:            err.Error(),
				SalvagedHandles:  salvaged,
				EffectsCommitted: committedEffects,
			}
			return finalize(err.Error())
		}
		if av, ok := v.(*val.AgentVal); ok && entry.Name != "" {
			ev.Store.SetAgentHandleName(av.ID, entry.Name)
		}
		salvaged[entry.Name] = entry.Value.Summary()
		res.Receipts = append(res.Receipts, val.FormatReceipt(entry.Name, entry.Value, entry.Exit, entry.Duration, entry.Effect))
	}

	return finalize("")
}

func emitTexts(emits []EmitOutput) []string {
	out := make([]string, len(emits))
	for i, e := range emits {
		out[i] = e.Text
	}
	return out
}

func endsWithEmit(expr lang.Expr) bool {
	p, ok := expr.(*lang.PipeExpr)
	return ok && len(p.Stages) > 0 && p.Stages[len(p.Stages)-1].Verb == "emit"
}

func isNonNilValue(v val.Value) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case *val.LinesVal:
		return x != nil
	case *val.TableVal:
		return x != nil
	case *val.BlobVal:
		return x != nil
	case *val.RecordVal:
		return x != nil
	case *val.JsonVal:
		return x != nil
	case *val.ExitVal:
		return x != nil
	case *val.RunningHandleVal:
		return x != nil
	case *val.TargetVal:
		return x != nil
	case *val.StringVal:
		return x != nil
	case *val.IntVal:
		return x != nil
	case *val.FloatVal:
		return x != nil
	case *val.BoolVal:
		return x != nil
	case *val.DurationVal:
		return x != nil
	case *val.ListVal:
		return x != nil
	case *val.NullVal:
		return x != nil
	default:
		return true
	}
}

func tailPreview(v val.Value, maxLines, maxBytes int) string {
	var text string
	switch x := v.(type) {
	case *val.LinesVal:
		if len(x.Lines) == 0 {
			return ""
		}
		lines := x.Lines
		if len(lines) > maxLines {
			lines = lines[len(lines)-maxLines:]
		}
		text = strings.Join(lines, " | ")
	default:
		text = strings.TrimSpace(string(v.Project()))
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " | "))
	if len(text) > maxBytes {
		text = "..." + text[len(text)-maxBytes:]
	}
	return text
}

func extractJobIDs(fnName string, pos []val.Value) ([]string, error) {
	if len(pos) == 0 {
		return nil, fmt.Errorf("%s() requires a List of RunningHandles or variadic job arguments", fnName)
	}
	var ids []string
	if len(pos) == 1 {
		if lv, ok := pos[0].(*val.ListVal); ok {
			for i, it := range lv.Items {
				rh, ok := it.(*val.RunningHandleVal)
				if !ok {
					return nil, fmt.Errorf("%s() list item %d must be RunningHandle, got %s", fnName, i, it.Kind())
				}
				if rh.Status == "lost_on_restart" {
					return nil, fmt.Errorf("job %s was lost when the seki daemon restarted; start a new job instead", rh.ID)
				}
				ids = append(ids, rh.ID)
			}
			return ids, nil
		}
	}
	for i, p := range pos {
		rh, ok := p.(*val.RunningHandleVal)
		if !ok {
			return nil, fmt.Errorf("%s() arg %d must be RunningHandle (or pass a List of RunningHandles), got %s", fnName, i+1, p.Kind())
		}
		if rh.Status == "lost_on_restart" {
			return nil, fmt.Errorf("job %s was lost when the seki daemon restarted; start a new job instead", rh.ID)
		}
		ids = append(ids, rh.ID)
	}
	return ids, nil
}

func formatPeek(v val.Value, n, maxBytes int) string {
	if n <= 0 {
		n = 5
	}
	var out string
	switch x := v.(type) {
	case *val.LinesVal:
		total := len(x.Lines)
		if total <= 2*n {
			out = strings.Join(x.Lines, "\n")
		} else {
			var sb strings.Builder
			for i := 0; i < n; i++ {
				sb.WriteString(x.Lines[i])
				sb.WriteByte('\n')
			}
			sb.WriteString(fmt.Sprintf("... (%d lines omitted; %d total) ...\n", total-2*n, total))
			for i := total - n; i < total; i++ {
				if i > total-n {
					sb.WriteByte('\n')
				}
				sb.WriteString(x.Lines[i])
			}
			out = sb.String()
		}
	case *val.TableVal:
		total := len(x.Rows)
		if total <= n {
			out = string(x.Project())
		} else {
			sub := &val.TableVal{Columns: x.Columns, Rows: x.Rows[:n]}
			out = string(sub.Project()) + fmt.Sprintf("\n... (%d more rows; %d total)", total-n, total)
		}
	case *val.ListVal:
		total := len(x.Items)
		if total <= n {
			out = string(x.Project())
		} else {
			parts := make([]string, n)
			for i := 0; i < n; i++ {
				parts[i] = val.ScalarString(x.Items[i])
			}
			out = "[" + strings.Join(parts, ", ") + fmt.Sprintf(", ... (%d more items)]", total-n)
		}
	case *val.RecordVal:
		limit := n * 2
		if len(x.Order) <= limit {
			out = string(x.Project())
		} else {
			var sb strings.Builder
			sb.WriteString("{ ")
			for i := 0; i < limit; i++ {
				if i > 0 {
					sb.WriteString(", ")
				}
				k := x.Order[i]
				sb.WriteString(k + ": " + val.ScalarString(x.Fields[k]))
			}
			sb.WriteString(fmt.Sprintf(", ... (+%d more fields) }", len(x.Order)-limit))
			out = sb.String()
		}
	default:
		out = string(v.Project())
	}
	if len(out) > maxBytes {
		out = out[:maxBytes] + fmt.Sprintf("\n... (truncated at %s; slice in L2 for more)", val.FormatBytes(maxBytes))
	}
	return out
}

func exprLabel(e lang.Expr) string {
	switch x := e.(type) {
	case *lang.IdentExpr:
		return x.Name
	case *lang.IntLit:
		return strconv.FormatInt(x.Value, 10)
	case *lang.StringLit:
		return strconv.Quote(x.Value)
	case *lang.FieldExpr:
		return exprLabel(x.Object) + "." + x.Field
	case *lang.IndexExpr:
		return exprLabel(x.Object) + "[" + exprLabel(x.Index) + "]"
	case *lang.SliceExpr:
		s, en := "", ""
		if x.Start != nil {
			s = exprLabel(x.Start)
		}
		if x.End != nil {
			en = exprLabel(x.End)
		}
		return exprLabel(x.Object) + "[" + s + ":" + en + "]"
	case *lang.PipeExpr:
		lbl := exprLabel(x.Input)
		for _, st := range x.Stages {
			lbl += " | " + st.Verb
			for _, a := range st.Args {
				if al := exprLabel(a.Value); al != "" {
					if a.Name != "" {
						lbl += " " + a.Name + "=" + al
					} else {
						lbl += " " + al
					}
				}
			}
		}
		return lbl
	case *lang.CallExpr:
		return exprLabel(x.Callee) + "(...)"
	case *lang.EffectExpr:
		return x.Effect + " " + exprLabel(x.Expr)
	default:
		return ""
	}
}

func parseDurationVal(v val.Value) (time.Duration, error) {
	if dv, ok := v.(*val.DurationVal); ok {
		return dv.V, nil
	}
	return time.ParseDuration(val.ScalarString(v))
}

func (ev *Evaluator) evalExpr(ctx context.Context, turn, step int, expr lang.Expr) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	return ev.evalExprWithEffect(ctx, turn, step, expr, "")
}

func (ev *Evaluator) evalExprWithEffect(ctx context.Context, turn, step int, expr lang.Expr, effectOverride val.EffectClass) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	switch e := expr.(type) {
	case *lang.StringLit:
		return &val.StringVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.IntLit:
		return &val.IntVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.FloatLit:
		return &val.FloatVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.BoolLit:
		return &val.BoolVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.NullLit:
		return &val.NullVal{}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.DurationLit:
		return &val.DurationVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.ListLit:
		items := make([]val.Value, len(e.Items))
		var effs []store.EffectEntry
		for i, it := range e.Items {
			v, _, _, _, ef, err := ev.evalExpr(ctx, turn, step, it)
			effs = append(effs, ef...)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			items[i] = v
		}
		return &val.ListVal{Items: items}, nil, val.EffectReadonly, nil, effs, nil
	case *lang.RecordLit:
		fields := make(map[string]val.Value, len(e.Entries))
		order := make([]string, 0, len(e.Entries))
		var effs []store.EffectEntry
		for _, ent := range e.Entries {
			v, _, _, _, ef, err := ev.evalExpr(ctx, turn, step, ent.Value)
			effs = append(effs, ef...)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			order = append(order, ent.Key)
			fields[ent.Key] = v
		}
		return val.NewRecord(order, fields), nil, val.EffectReadonly, nil, effs, nil
	case *lang.IdentExpr:
		v, ok := ev.lookupIdent(e.Name)
		if !ok {
			return nil, nil, val.EffectReadonly, nil, nil, fmt.Errorf("unbound handle %q", e.Name)
		}
		return v, nil, val.EffectReadonly, nil, nil, nil
	case *lang.FieldExpr:
		obj, _, _, _, effs, err := ev.evalExpr(ctx, turn, step, e.Object)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}
		if lv, ok := obj.(*val.LinesVal); ok {
			if e.Field == "stdout" || e.Field == "stderr" {
				if !lv.HasStreams {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("cannot access .%s on non-exec Lines handle (only exec/run outputs separate stdout and stderr)", e.Field)
				}
				if e.Field == "stdout" {
					return val.NewLinesFromSlice(lv.Stdout), nil, val.EffectReadonly, nil, effs, nil
				}
				return val.NewLinesFromSlice(lv.Stderr), nil, val.EffectReadonly, nil, effs, nil
			}
		}
		if av, ok := obj.(*val.AgentVal); ok {
			v, err := ev.evalAgentField(av, e.Field)
			return v, nil, val.EffectReadonly, nil, effs, err
		}
		if rec, ok := obj.(*val.RecordVal); ok {
			v, exists := rec.Fields[e.Field]
			if !exists {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("field %q not found on Record (available: %s)", e.Field, strings.Join(rec.Order, ", "))
			}
			return v, nil, val.EffectReadonly, nil, effs, nil
		}
		if jv, ok := obj.(*val.JsonVal); ok {
			if m, ok := jv.Parsed.(map[string]any); ok {
				if rawVal, exists := m[e.Field]; exists {
					return val.FromJSONValue(rawVal), nil, val.EffectReadonly, nil, effs, nil
				}
			}
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("field %q not found on Json object", e.Field)
		}
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("cannot access field %q on %s", e.Field, obj.Kind())
	case *lang.IndexExpr:
		obj, _, _, _, effs, err := ev.evalExpr(ctx, turn, step, e.Object)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}
		idxVal, _, _, _, eff2, err := ev.evalExpr(ctx, turn, step, e.Index)
		effs = append(effs, eff2...)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}
		if i, ok := idxVal.(*val.IntVal); ok {
			switch x := obj.(type) {
			case *val.LinesVal:
				idx := int(i.V)
				if idx < 0 {
					idx = len(x.Lines) + idx
				}
				if idx < 0 || idx >= len(x.Lines) {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("line index %d out of range (0..%d)", i.V, len(x.Lines)-1)
				}
				return &val.StringVal{V: x.Lines[idx]}, nil, val.EffectReadonly, nil, effs, nil
			case *val.ListVal:
				idx := int(i.V)
				if idx < 0 {
					idx = len(x.Items) + idx
				}
				if idx < 0 || idx >= len(x.Items) {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("list index %d out of range (0..%d)", i.V, len(x.Items)-1)
				}
				return x.Items[idx], nil, val.EffectReadonly, nil, effs, nil
			case *val.TableVal:
				idx := int(i.V)
				if idx < 0 {
					idx = len(x.Rows) + idx
				}
				if idx < 0 || idx >= len(x.Rows) {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("row index %d out of range (0..%d)", i.V, len(x.Rows)-1)
				}
				return val.NewRecord(x.Columns, x.Rows[idx]), nil, val.EffectReadonly, nil, effs, nil
			}
		}
		if s, ok := idxVal.(*val.StringVal); ok {
			if rec, ok := obj.(*val.RecordVal); ok {
				if fv, exists := rec.Fields[s.V]; exists {
					return fv, nil, val.EffectReadonly, nil, effs, nil
				}
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("key %q not found in Record", s.V)
			}
		}
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("cannot index %s with %s", obj.Kind(), idxVal.Kind())
	case *lang.SliceExpr:
		obj, _, _, _, effs, err := ev.evalExpr(ctx, turn, step, e.Object)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}
		var startPtr, endPtr *int
		if e.Start != nil {
			sv, _, _, _, ef2, err := ev.evalExpr(ctx, turn, step, e.Start)
			effs = append(effs, ef2...)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			iv, ok := sv.(*val.IntVal)
			if !ok {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("slice start must be Int, got %s", sv.Kind())
			}
			s := int(iv.V)
			startPtr = &s
		}
		if e.End != nil {
			evv, _, _, _, ef3, err := ev.evalExpr(ctx, turn, step, e.End)
			effs = append(effs, ef3...)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			iv, ok := evv.(*val.IntVal)
			if !ok {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("slice end must be Int, got %s", evv.Kind())
			}
			en := int(iv.V)
			endPtr = &en
		}
		sliced, err := sliceValue(obj, startPtr, endPtr)
		return sliced, nil, val.EffectReadonly, nil, effs, err
	case *lang.BinaryExpr:
		return ev.evalBinary(ctx, turn, step, e)
	case *lang.UnaryExpr:
		v, _, efClass, _, effs, err := ev.evalExpr(ctx, turn, step, e.Expr)
		if err != nil {
			return nil, nil, efClass, nil, effs, err
		}
		switch e.Op {
		case "!":
			return &val.BoolVal{V: !isTruthy(v)}, nil, efClass, nil, effs, nil
		case "-":
			switch x := v.(type) {
			case *val.IntVal:
				return &val.IntVal{V: -x.V}, nil, efClass, nil, effs, nil
			case *val.FloatVal:
				return &val.FloatVal{V: -x.V}, nil, efClass, nil, effs, nil
			default:
				return nil, nil, efClass, nil, effs, fmt.Errorf("cannot negate %s", v.Kind())
			}
		default:
			return nil, nil, efClass, nil, effs, fmt.Errorf("unsupported unary operator %q", e.Op)
		}
	case *lang.EffectExpr:
		return ev.evalExprWithEffect(ctx, turn, step, e.Expr, val.EffectClass(e.Effect))
	case *lang.FallbackExpr:
		v, ex, efClass, em, effs, err := ev.evalExprWithEffect(ctx, turn, step, e.Left, effectOverride)
		if err == nil {
			return v, ex, efClass, em, effs, nil
		}
		v2, ex2, efClass2, em2, effs2, err2 := ev.evalExprWithEffect(ctx, turn, step, e.Right, effectOverride)
		return v2, ex2, efClass2, append(em, em2...), append(effs, effs2...), err2
	case *lang.CallExpr:
		return ev.evalCall(ctx, turn, step, e, effectOverride)
	case *lang.PipeExpr:
		return ev.evalPipe(ctx, turn, step, e)
	default:
		return nil, nil, val.EffectReadonly, nil, nil, fmt.Errorf("unsupported expression type %T", expr)
	}
}

func (ev *Evaluator) evalArgs(ctx context.Context, turn, step int, args []lang.Arg) ([]val.Value, map[string]val.Value, []store.EffectEntry, error) {
	var pos []val.Value
	kw := make(map[string]val.Value)
	var effs []store.EffectEntry
	for _, a := range args {
		v, _, _, _, ef, err := ev.evalExpr(ctx, turn, step, a.Value)
		effs = append(effs, ef...)
		if err != nil {
			return nil, nil, effs, err
		}
		if a.Name == "" {
			pos = append(pos, v)
		} else {
			kw[a.Name] = v
		}
	}
	return pos, kw, effs, nil
}

func (ev *Evaluator) evalCall(ctx context.Context, turn, step int, call *lang.CallExpr, effectOverride val.EffectClass) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	// Builtin function call
	if id, ok := call.Callee.(*lang.IdentExpr); ok {
		if isDecoderFunc(id.Name) {
			if len(call.Args) != 1 || call.Args[0].Name != "" {
				return nil, nil, val.EffectReadonly, nil, nil, fmt.Errorf("%s() requires a single Lines, String, or Blob argument", id.Name)
			}
			v, ex, efClass, em, effs, err := ev.evalExprWithEffect(ctx, turn, step, call.Args[0].Value, effectOverride)
			if err != nil {
				return nil, ex, efClass, em, effs, err
			}
			parsed, err := decodeStructured(id.Name, v)
			if err != nil {
				return nil, ex, efClass, em, effs, err
			}
			return parsed, ex, efClass, em, effs, nil
		}
		pos, kw, effs, err := ev.evalArgs(ctx, turn, step, call.Args)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}
		switch id.Name {
		case "ssh":
			if len(pos) < 1 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("ssh(host) requires a host string")
			}
			host, ok := pos[0].(*val.StringVal)
			if !ok {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("ssh(host) expects String, got %s", pos[0].Kind())
			}
			return &val.TargetVal{Hops: []val.TargetHop{{Kind: "ssh", Arg: host.V}}}, nil, val.EffectReadonly, nil, effs, nil
		case "fail":
			msg := "explicit fail()"
			if len(pos) > 0 {
				msg = val.ScalarString(pos[0])
			}
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("%s", msg)
		case "compact":
			// Supported forms:
			//   compact("summary")                            -> after last summary .. before current turn
			//   compact("merged summary", from="s2")          -> from summary s2 .. before current turn
			//   compact("full summary", from="all")           -> from turn 1 .. before current turn
			if len(pos) > 1 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("explicit turn ranges are not supported; use compact(\"summary\") or compact(\"merged\", from=\"s2\"|\"all\")")
			}
			if _, hasTo := kw["to"]; hasTo {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("compact to= is not supported (breaks KV-cache prefix); use compact(\"summary\") or compact(\"merged\", from=\"s2\"|\"all\")")
			}
			var fromTarget string
			var summary string

			if len(pos) == 1 {
				sumS, ok := pos[0].(*val.StringVal)
				if !ok {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("compact(\"summary\", [from=\"s2\"|\"all\"]) expects summary String first")
				}
				summary = sumS.V
			} else if sv, ok := kw["summary"]; ok {
				summary = val.ScalarString(sv)
			} else {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("compact(\"summary\", [from=\"s2\"|\"all\"]) requires a summary string")
			}

			if fv, ok := kw["from"]; ok {
				sv, ok := fv.(*val.StringVal)
				if !ok {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("compact from= must be a summary ID String (e.g. \"s2\") or \"all\", got %s", fv.Kind())
				}
				fromTarget = sv.V
			}

			rec, err := ev.Store.RecordCompaction(fromTarget, turn, summary)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			ev.cellComp = append(ev.cellComp, rec)
			hOrder := make([]string, 0, len(rec.Handles))
			hFields := make(map[string]val.Value, len(rec.Handles))
			for _, h := range rec.Handles {
				hOrder = append(hOrder, h.Name)
				hFields[h.Name] = &val.StringVal{V: h.Summary}
			}
			out := val.NewRecord(
				[]string{"id", "from_summary", "from_turn", "to_turn", "summary", "handles", "l3"},
				map[string]val.Value{
					"id":           &val.StringVal{V: rec.ID},
					"from_summary": &val.StringVal{V: rec.FromSummary},
					"from_turn":    &val.IntVal{V: int64(rec.FromTurn)},
					"to_turn":      &val.IntVal{V: int64(rec.ToTurn)},
					"summary":      &val.StringVal{V: rec.Summary},
					"handles":      val.NewRecord(hOrder, hFields),
					"l3":           &val.StringVal{V: fmt.Sprintf("l3.zoom(%d, %d) / l3.search(\"...\")", rec.FromTurn, rec.ToTurn)},
				},
			)
			return out, nil, val.EffectReadonly, nil, effs, nil
		case "wait_all":
			if isAgentWaitArgs(pos) {
				ids, err := extractAgentIDs("wait_all", pos)
				if err != nil {
					return nil, nil, val.EffectReadonly, nil, effs, err
				}
				timeout := 5 * time.Minute
				if tv, ok := kw["timeout"]; ok {
					d, err := parseDurationVal(tv)
					if err != nil {
						return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_all timeout %q", val.ScalarString(tv))
					}
					timeout = d
				}
				tbl, err := ev.waitAgentsAll(ctx, ids, timeout)
				return tbl, nil, val.EffectReadonly, nil, effs, err
			}
			ids, err := extractJobIDs("wait_all", pos)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			timeout := 60 * time.Second
			if tv, ok := kw["timeout"]; ok {
				d, err := parseDurationVal(tv)
				if err != nil {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_all timeout %q", val.ScalarString(tv))
				}
				timeout = d
			}
			tbl, err := ev.Runner.JobWaitAll(ctx, ids, timeout)
			return tbl, nil, val.EffectReadonly, nil, effs, err
		case "wait_any":
			if isAgentWaitArgs(pos) {
				ids, err := extractAgentIDs("wait_any", pos)
				if err != nil {
					return nil, nil, val.EffectReadonly, nil, effs, err
				}
				timeout := 5 * time.Minute
				if tv, ok := kw["timeout"]; ok {
					d, err := parseDurationVal(tv)
					if err != nil {
						return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_any timeout %q", val.ScalarString(tv))
					}
					timeout = d
				}
				rec, err := ev.waitAgentsAny(ctx, ids, timeout)
				return rec, nil, val.EffectReadonly, nil, effs, err
			}
			ids, err := extractJobIDs("wait_any", pos)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			pattern := ""
			if pv, ok := kw["pattern"]; ok {
				pattern = val.ScalarString(pv)
			}
			timeout := 60 * time.Second
			if tv, ok := kw["timeout"]; ok {
				d, err := parseDurationVal(tv)
				if err != nil {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_any timeout %q", val.ScalarString(tv))
				}
				timeout = d
			}
			rec, err := ev.Runner.JobWaitAny(ctx, ids, pattern, timeout)
			return rec, nil, val.EffectReadonly, nil, effs, err
		case "fork":
			v, err := ev.evalFork(pos, kw)
			return v, nil, val.EffectReadonly, nil, effs, err
		case "creature":
			v, err := ev.evalCreature(pos, kw)
			return v, nil, val.EffectReadonly, nil, effs, err
		case "recall":
			v, err := ev.evalRecall(pos, kw)
			return v, nil, val.EffectReadonly, nil, effs, err
		case "return_parent":
			v, err := ev.evalReturnParent(pos, kw, "")
			return v, nil, val.EffectReadonly, nil, effs, err
		case "bail":
			v, err := ev.evalBail(pos, kw)
			return v, nil, val.EffectReadonly, nil, effs, err
		case "preview":
			v, err := ev.evalPreview(pos, kw)
			return v, nil, val.EffectReadonly, nil, effs, err
		case "merge":
			ids, err := extractJobIDs("merge", pos)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, err
			}
			tailN := 50
			if tv, ok := kw["tail"]; ok {
				if iv, ok := tv.(*val.IntVal); ok {
					tailN = int(iv.V)
				}
			}
			stream := "all"
			if sv, ok := kw["stream"]; ok {
				stream = val.ScalarString(sv)
			}
			lines, err := ev.Runner.JobMerge(ids, tailN, stream)
			return lines, nil, val.EffectReadonly, nil, effs, err
		default:
			if recipe, ok := ev.Store.GetRecipe(id.Name); ok {
				if len(kw) > 0 {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("recipe %q takes positional arguments only", id.Name)
				}
				if len(pos) != len(recipe.Params) {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("recipe %q expects %d argument(s), got %d", id.Name, len(recipe.Params), len(pos))
				}
				return ev.evalRecipe(ctx, turn, step, recipe, pos, effs)
			}
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown function %q", id.Name)
		}
	}

	// Method call on namespace or object
	if fe, ok := call.Callee.(*lang.FieldExpr); ok {
		pos, kw, effs, err := ev.evalArgs(ctx, turn, step, call.Args)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}

		// l2 namespace
		if id, ok := fe.Object.(*lang.IdentExpr); ok && id.Name == "l2" {
			switch fe.Field {
			case "handles":
				list := ev.Store.ListHandles()
				recipes := ev.Store.ListRecipes()
				cols := []string{"name", "summary", "effect"}
				rows := make([]map[string]val.Value, 0, len(list)+len(recipes))
				for _, h := range list {
					rows = append(rows, map[string]val.Value{
						"name":    &val.StringVal{V: h.Name},
						"summary": &val.StringVal{V: h.Value.Summary()},
						"effect":  &val.StringVal{V: string(h.Effect)},
					})
				}
				for _, r := range recipes {
					rows = append(rows, map[string]val.Value{
						"name":    &val.StringVal{V: r.Name},
						"summary": &val.StringVal{V: fmt.Sprintf("fn(%s)", strings.Join(r.Params, ", "))},
						"effect":  &val.StringVal{V: string(val.EffectReadonly)},
					})
				}
				return &val.TableVal{Columns: cols, Rows: rows}, nil, val.EffectReadonly, nil, effs, nil
			case "effects":
				list := ev.Store.ListEffects()
				cols := []string{"seq", "turn", "step", "class", "action", "undo"}
				rows := make([]map[string]val.Value, 0, len(list))
				for _, e := range list {
					rows = append(rows, map[string]val.Value{
						"seq":    &val.IntVal{V: int64(e.Seq)},
						"turn":   &val.IntVal{V: int64(e.CellTurn)},
						"step":   &val.IntVal{V: int64(e.Step)},
						"class":  &val.StringVal{V: string(e.Class)},
						"action": &val.StringVal{V: e.Action},
						"undo":   &val.StringVal{V: e.Undo},
					})
				}
				return &val.TableVal{Columns: cols, Rows: rows}, nil, val.EffectReadonly, nil, effs, nil
			default:
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown l2 method %q", fe.Field)
			}
		}

		// l3 namespace
		if id, ok := fe.Object.(*lang.IdentExpr); ok && id.Name == "l3" {
			switch fe.Field {
			case "zoom":
				fromT, toT := 1, 0
				if len(pos) >= 1 {
					if iv, ok := pos[0].(*val.IntVal); ok {
						fromT = int(iv.V)
					}
				}
				if len(pos) >= 2 {
					if iv, ok := pos[1].(*val.IntVal); ok {
						toT = int(iv.V)
					}
				}
				return ev.Store.ZoomL3(fromT, toT), nil, val.EffectReadonly, nil, effs, nil
			case "search":
				if len(pos) < 1 {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("l3.search(pattern) requires a pattern string")
				}
				return ev.Store.SearchL3(val.ScalarString(pos[0])), nil, val.EffectReadonly, nil, effs, nil
			case "summaries":
				return ev.Store.ListSummaries(), nil, val.EffectReadonly, nil, effs, nil
			default:
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown l3 method %q", fe.Field)
			}
		}

		obj, _, _, _, objEffs, err := ev.evalExpr(ctx, turn, step, fe.Object)
		effs = append(objEffs, effs...)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}

		switch recv := obj.(type) {
		case *val.TargetVal:
			return ev.evalTargetMethod(ctx, turn, step, recv, fe.Field, pos, kw, effs, effectOverride)
		case *val.RunningHandleVal:
			return ev.evalJobMethod(ctx, turn, step, recv, fe.Field, pos, kw, effs)
		case *val.AgentVal:
			return ev.evalAgentMethod(ctx, recv, fe.Field, pos, kw, effs)
		default:
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("%s has no method %q", recv.Kind(), fe.Field)
		}
	}

	return nil, nil, val.EffectReadonly, nil, nil, fmt.Errorf("expression is not callable")
}

func (ev *Evaluator) evalRecipe(ctx context.Context, turn, step int, recipe *store.RecipeEntry, args []val.Value, effs []store.EffectEntry) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	if ev.recipeDepth >= maxRecipeDepth {
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("recipe %q exceeded max call depth (%d)", recipe.Name, maxRecipeDepth)
	}
	frame := make(map[string]val.Value, len(recipe.Params)+len(recipe.Body))
	for i, p := range recipe.Params {
		frame[p] = args[i]
	}
	ev.recipeDepth++
	ev.pushEnv(frame)
	defer func() {
		ev.popEnv()
		ev.recipeDepth--
	}()

	var lastVal val.Value = &val.NullVal{}
	var lastExit *val.ExitVal
	var emits []EmitOutput
	efClass := val.EffectReadonly

	for _, bs := range recipe.Body {
		var bindName string
		var expr lang.Expr
		switch s := bs.(type) {
		case *lang.AssignStmt:
			bindName = s.Name
			expr = s.Expr
		case *lang.ExprStmt:
			expr = s.Expr
		}
		v, ex, ec, em, stepEffs, err := ev.evalExpr(ctx, turn, step, expr)
		effs = append(effs, stepEffs...)
		emits = append(emits, em...)
		efClass = maxEffect(efClass, ec)
		if err != nil {
			return v, ex, efClass, emits, effs, err
		}
		if bindName != "" {
			if _, exists := frame[bindName]; exists {
				return nil, nil, efClass, emits, effs, fmt.Errorf("local %q in fn %s is immutable and already bound", bindName, recipe.Name)
			}
			frame[bindName] = v
		}
		lastVal = v
		lastExit = ex
	}
	return lastVal, lastExit, efClass, emits, effs, nil
}

func (ev *Evaluator) evalTargetMethod(ctx context.Context, turn, step int, target *val.TargetVal, method string, pos []val.Value, kw map[string]val.Value, effs []store.EffectEntry, effectOverride val.EffectClass) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	switch method {
	case "cd":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.cd(dir) requires a directory path")
		}
		return target.WithDir(val.ScalarString(pos[0])), nil, val.EffectReadonly, nil, effs, nil
	case "ct":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.ct(id) requires a container ID")
		}
		return target.WithHop("ct", val.ScalarString(pos[0])), nil, val.EffectReadonly, nil, effs, nil
	case "docker":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.docker(name) requires a container name")
		}
		return target.WithHop("docker", val.ScalarString(pos[0])), nil, val.EffectReadonly, nil, effs, nil
	case "read":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.read(path) requires a file path")
		}
		lines, ex, err := ev.Runner.Read(ctx, target, val.ScalarString(pos[0]))
		return lines, ex, val.EffectReadonly, nil, effs, err
	case "ls":
		p := "."
		if len(pos) >= 1 {
			p = val.ScalarString(pos[0])
		}
		tbl, ex, err := ev.Runner.Ls(ctx, target, p)
		return tbl, ex, val.EffectReadonly, nil, effs, err
	case "glob":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.glob(pattern) requires a glob pattern string")
		}
		tbl, ex, err := ev.Runner.Glob(ctx, target, val.ScalarString(pos[0]))
		return tbl, ex, val.EffectReadonly, nil, effs, err
	case "grep":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.grep(pattern, path=\".\", glob=\"\", context=0) requires a regex pattern")
		}
		pat := val.ScalarString(pos[0])
		searchPath := "."
		if len(pos) >= 2 {
			searchPath = val.ScalarString(pos[1])
		}
		if pv, ok := kw["path"]; ok {
			searchPath = val.ScalarString(pv)
		}
		globPat := ""
		if gv, ok := kw["glob"]; ok {
			globPat = val.ScalarString(gv)
		}
		before, after := 0, 0
		if cv, ok := kw["context"]; ok {
			if iv, ok := cv.(*val.IntVal); ok {
				before = int(iv.V)
				after = int(iv.V)
			}
		}
		if bv, ok := kw["before"]; ok {
			if iv, ok := bv.(*val.IntVal); ok {
				before = int(iv.V)
			}
		}
		if av, ok := kw["after"]; ok {
			if iv, ok := av.(*val.IntVal); ok {
				after = int(iv.V)
			}
		}
		tbl, ex, err := ev.Runner.Grep(ctx, target, pat, searchPath, globPat, before, after)
		return tbl, ex, val.EffectReadonly, nil, effs, err
	case "tools":
		tbl, ex, err := ev.Runner.Tools(ctx, target)
		return tbl, ex, val.EffectReadonly, nil, effs, err
	case "edit":
		if len(pos) < 1 {
			return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("target.edit(path, old, new) requires path and edit hunks")
		}
		path := val.ScalarString(pos[0])
		replaceAll := false
		if av, ok := kw["all"]; ok {
			if bv, ok := av.(*val.BoolVal); ok {
				replaceAll = bv.V
			}
		}
		dryRun := false
		if dr, ok := kw["dry_run"]; ok {
			if bv, ok := dr.(*val.BoolVal); ok {
				dryRun = bv.V
			}
		}
		var edits []exec.EditSpec
		parseListEdits := func(lv *val.ListVal) error {
			for i, item := range lv.Items {
				rec, ok := item.(*val.RecordVal)
				if !ok {
					return fmt.Errorf("edit item %d must be a Record {old: ..., new: ...}", i+1)
				}
				oldV, ok1 := rec.Fields["old"]
				newV, ok2 := rec.Fields["new"]
				if !ok1 || !ok2 {
					return fmt.Errorf("edit item %d must have both 'old' and 'new' fields", i+1)
				}
				edits = append(edits, exec.EditSpec{
					Old: string(oldV.Project()),
					New: string(newV.Project()),
				})
			}
			return nil
		}
		if evList, ok := kw["edits"]; ok {
			lv, ok := evList.(*val.ListVal)
			if !ok {
				return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("edit edits= must be a List of {old: ..., new: ...}")
			}
			if err := parseListEdits(lv); err != nil {
				return nil, nil, val.EffectCompensable, nil, effs, err
			}
		} else if len(pos) == 2 {
			lv, ok := pos[1].(*val.ListVal)
			if !ok {
				return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("target.edit(path, old, new) requires old and new strings, or a list of {old, new} records")
			}
			if err := parseListEdits(lv); err != nil {
				return nil, nil, val.EffectCompensable, nil, effs, err
			}
		} else if len(pos) >= 3 {
			edits = []exec.EditSpec{{Old: string(pos[1].Project()), New: string(pos[2].Project())}}
		} else if oldV, ok1 := kw["old"]; ok1 {
			newV, ok2 := kw["new"]
			if !ok2 {
				return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("target.edit requires both old= and new=")
			}
			edits = []exec.EditSpec{{Old: string(oldV.Project()), New: string(newV.Project())}}
		} else {
			return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("target.edit(path, old, new) requires old and new strings")
		}
		cls := val.EffectCompensable
		if dryRun {
			cls = val.EffectReadonly
		} else if effectOverride == val.EffectIrreversible {
			cls = val.EffectIrreversible
		}
		if !dryRun {
			ef, err := ev.Store.LogEffect(turn, step, cls, fmt.Sprintf("edit %s on %s (%d hunk(s))", path, target.Describe(), len(edits)), fmt.Sprintf("git checkout -- %s", path))
			if err != nil {
				return nil, nil, cls, nil, effs, err
			}
			effs = append(effs, ef)
		}
		diffLines, ex, err := ev.Runner.Edit(ctx, target, path, edits, replaceAll, dryRun)
		if ex != nil {
			ex.Effect = cls
		}
		return diffLines, ex, cls, nil, effs, err
	case "write":
		if len(pos) < 2 {
			return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("target.write(path, content) requires path and content")
		}
		path := val.ScalarString(pos[0])
		var content string
		if lv, ok := pos[1].(*val.LinesVal); ok {
			content = string(lv.RawBytes())
		} else {
			content = string(pos[1].Project())
		}
		dryRun := false
		if dr, ok := kw["dry_run"]; ok {
			if bv, ok := dr.(*val.BoolVal); ok {
				dryRun = bv.V
			}
		}
		cls := val.EffectCompensable
		if dryRun {
			cls = val.EffectReadonly
		} else if effectOverride == val.EffectIrreversible {
			cls = val.EffectIrreversible
		}
		if !dryRun {
			ef, err := ev.Store.LogEffect(turn, step, cls, fmt.Sprintf("write %s on %s (%d B)", path, target.Describe(), len(content)), fmt.Sprintf("restore/rm %s", path))
			if err != nil {
				return nil, nil, cls, nil, effs, err
			}
			effs = append(effs, ef)
		}
		ex, _, err := ev.Runner.Write(ctx, target, path, content, dryRun)
		if ex != nil {
			ex.Effect = cls
		}
		return ex, ex, cls, nil, effs, err
	case "sh", "bash", "zsh", "run":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.%s(cmd) requires a command string", method)
		}
		cmdStr := val.ScalarString(pos[0])
		shell := method
		if method == "run" {
			shell = "sh"
			if sv, ok := kw["shell"]; ok {
				s := val.ScalarString(sv)
				if s != "sh" && s != "bash" && s != "zsh" {
					return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid run shell=%q; use \"sh\", \"bash\", or \"zsh\"", s)
				}
				shell = s
			}
		}
		timeout := 30 * time.Second
		if method == "run" {
			timeout = 0 // detach immediately unless timeout specified
		}
		if tv, ok := kw["timeout"]; ok {
			d, err := parseDurationVal(tv)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid timeout %q; use a duration like 30s or 500ms", val.ScalarString(tv))
			}
			timeout = d
		}
		onTimeout := "kill"
		if ot, ok := kw["on_timeout"]; ok {
			onTimeout = val.ScalarString(ot)
		}
		effect := val.EffectCompensable
		if effectOverride != "" {
			effect = effectOverride
		}
		allowFail := false
		if af, ok := kw["allow_fail"]; ok {
			if bv, ok := af.(*val.BoolVal); ok {
				allowFail = bv.V
			}
		}
		if effect != val.EffectReadonly {
			undo := ""
			if uv, ok := kw["undo"]; ok {
				undo = val.ScalarString(uv)
			}
			ef, err := ev.Store.LogEffect(turn, step, effect, fmt.Sprintf("%s on %s: %s", method, target.Describe(), cmdStr), undo)
			if err != nil {
				return nil, nil, effect, nil, effs, err
			}
			effs = append(effs, ef)
		}
		var v val.Value
		var ex *val.ExitVal
		var err error
		if method == "run" {
			v, ex, err = ev.Runner.RunShell(ctx, target, shell, cmdStr, timeout, onTimeout, effect, allowFail)
		} else {
			v, ex, err = ev.Runner.ExecShell(ctx, target, shell, cmdStr, timeout, onTimeout, effect, allowFail)
		}
		return v, ex, effect, nil, effs, err
	default:
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown Target method %q", method)
	}
}

func (ev *Evaluator) evalJobMethod(ctx context.Context, turn, step int, job *val.RunningHandleVal, method string, pos []val.Value, kw map[string]val.Value, effs []store.EffectEntry) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	if job.Status == "lost_on_restart" {
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("job %s was lost when the seki daemon restarted; start a new job instead", job.ID)
	}
	switch method {
	case "status":
		rec, err := ev.Runner.JobStatus(job.ID)
		return rec, nil, val.EffectReadonly, nil, effs, err
	case "inspect":
		rec, err := ev.Runner.JobInspect(job.ID)
		return rec, nil, val.EffectReadonly, nil, effs, err
	case "tail":
		n := 50
		if len(pos) >= 1 {
			if iv, ok := pos[0].(*val.IntVal); ok {
				n = int(iv.V)
			}
		}
		stream := "all"
		if sv, ok := kw["stream"]; ok {
			stream = val.ScalarString(sv)
		}
		lines, err := ev.Runner.JobTail(job.ID, n, stream)
		return lines, nil, val.EffectReadonly, nil, effs, err
	case "wait":
		var timeout time.Duration
		if len(pos) >= 1 {
			d, err := parseDurationVal(pos[0])
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait duration %q", val.ScalarString(pos[0]))
			}
			timeout = d
		}
		ex, err := ev.Runner.JobWait(ctx, job.ID, timeout)
		return ex, ex, val.EffectReadonly, nil, effs, err
	case "wait_for":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("job.wait_for(pattern, timeout=60s) requires a regex pattern")
		}
		timeout := 60 * time.Second
		if len(pos) >= 2 {
			d, err := parseDurationVal(pos[1])
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_for timeout %q", val.ScalarString(pos[1]))
			}
			timeout = d
		}
		if tv, ok := kw["timeout"]; ok {
			d, err := parseDurationVal(tv)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_for timeout %q", val.ScalarString(tv))
			}
			timeout = d
		}
		rec, err := ev.Runner.JobWaitFor(ctx, job.ID, val.ScalarString(pos[0]), timeout)
		return rec, nil, val.EffectReadonly, nil, effs, err
	case "kill":
		ef, err := ev.Store.LogEffect(turn, step, val.EffectIrreversible, fmt.Sprintf("kill job %s (%s)", job.ID, job.Cmd), "")
		if err != nil {
			return nil, nil, val.EffectIrreversible, nil, effs, err
		}
		effs = append(effs, ef)
		ex, err := ev.Runner.JobKill(job.ID)
		return ex, ex, val.EffectIrreversible, nil, effs, err
	default:
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown RunningHandle method %q", method)
	}
}

func (ev *Evaluator) evalBinary(ctx context.Context, turn, step int, e *lang.BinaryExpr) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	if e.Op == "&&" || e.Op == "||" {
		lv, _, lClass, _, effs, err := ev.evalExpr(ctx, turn, step, e.Left)
		if err != nil {
			return nil, nil, lClass, nil, effs, err
		}
		lt := isTruthy(lv)
		if e.Op == "&&" && !lt {
			return &val.BoolVal{V: false}, nil, lClass, nil, effs, nil
		}
		if e.Op == "||" && lt {
			return &val.BoolVal{V: true}, nil, lClass, nil, effs, nil
		}
		rv, _, rClass, _, eff2, err := ev.evalExpr(ctx, turn, step, e.Right)
		effs = append(effs, eff2...)
		ef := maxEffect(lClass, rClass)
		if err != nil {
			return nil, nil, ef, nil, effs, err
		}
		return &val.BoolVal{V: isTruthy(rv)}, nil, ef, nil, effs, nil
	}

	lv, _, lClass, _, effs, err := ev.evalExpr(ctx, turn, step, e.Left)
	if err != nil {
		return nil, nil, lClass, nil, effs, err
	}
	rv, _, rClass, _, eff2, err := ev.evalExpr(ctx, turn, step, e.Right)
	effs = append(effs, eff2...)
	ef := maxEffect(lClass, rClass)
	if err != nil {
		return nil, nil, ef, nil, effs, err
	}

	switch e.Op {
	case "+":
		if _, isStrL := lv.(*val.StringVal); isStrL {
			if !isScalarValue(rv) {
				return nil, nil, ef, nil, effs, fmt.Errorf("cannot concatenate String with %s using '+' (would join receipt text); index lines (e.g. x[0]), pipe with `| map`, or use local.edit", rv.Kind())
			}
			return &val.StringVal{V: val.ScalarString(lv) + val.ScalarString(rv)}, nil, ef, nil, effs, nil
		}
		if _, isStrR := rv.(*val.StringVal); isStrR {
			if !isScalarValue(lv) {
				return nil, nil, ef, nil, effs, fmt.Errorf("cannot concatenate %s with String using '+' (would join receipt text); index lines (e.g. x[0]), pipe with `| map`, or use local.edit", lv.Kind())
			}
			return &val.StringVal{V: val.ScalarString(lv) + val.ScalarString(rv)}, nil, ef, nil, effs, nil
		}
		if li, ok1 := lv.(*val.IntVal); ok1 {
			if ri, ok2 := rv.(*val.IntVal); ok2 {
				return &val.IntVal{V: li.V + ri.V}, nil, ef, nil, effs, nil
			}
		}
		lf, ok1 := toFloat(lv)
		rf, ok2 := toFloat(rv)
		if ok1 && ok2 {
			return &val.FloatVal{V: lf + rf}, nil, ef, nil, effs, nil
		}
		return nil, nil, ef, nil, effs, fmt.Errorf("cannot add %s and %s", lv.Kind(), rv.Kind())
	case "-", "*", "/":
		if li, ok1 := lv.(*val.IntVal); ok1 {
			if ri, ok2 := rv.(*val.IntVal); ok2 {
				switch e.Op {
				case "-":
					return &val.IntVal{V: li.V - ri.V}, nil, ef, nil, effs, nil
				case "*":
					return &val.IntVal{V: li.V * ri.V}, nil, ef, nil, effs, nil
				case "/":
					if ri.V == 0 {
						return nil, nil, ef, nil, effs, fmt.Errorf("division by zero")
					}
					return &val.IntVal{V: li.V / ri.V}, nil, ef, nil, effs, nil
				}
			}
		}
		lf, ok1 := toFloat(lv)
		rf, ok2 := toFloat(rv)
		if !ok1 || !ok2 {
			return nil, nil, ef, nil, effs, fmt.Errorf("cannot apply %q to %s and %s", e.Op, lv.Kind(), rv.Kind())
		}
		switch e.Op {
		case "-":
			return &val.FloatVal{V: lf - rf}, nil, ef, nil, effs, nil
		case "*":
			return &val.FloatVal{V: lf * rf}, nil, ef, nil, effs, nil
		case "/":
			if rf == 0 {
				return nil, nil, ef, nil, effs, fmt.Errorf("division by zero")
			}
			return &val.FloatVal{V: lf / rf}, nil, ef, nil, effs, nil
		}
	default:
		ok, err := matchPredicate(lv, e.Op, rv)
		if err != nil {
			return nil, nil, ef, nil, effs, err
		}
		return &val.BoolVal{V: ok}, nil, ef, nil, effs, nil
	}
	return nil, nil, ef, nil, effs, fmt.Errorf("unsupported binary operator %q", e.Op)
}

func isScalarValue(v val.Value) bool {
	switch v.(type) {
	case *val.StringVal, *val.IntVal, *val.FloatVal, *val.BoolVal, *val.DurationVal, *val.NullVal:
		return true
	default:
		return false
	}
}

func isTruthy(v val.Value) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case *val.BoolVal:
		return x.V
	case *val.NullVal:
		return false
	case *val.IntVal:
		return x.V != 0
	case *val.FloatVal:
		return x.V != 0
	case *val.StringVal:
		return x.V != ""
	case *val.LinesVal:
		return len(x.Lines) > 0
	case *val.TableVal:
		return len(x.Rows) > 0
	case *val.ListVal:
		return len(x.Items) > 0
	default:
		return true
	}
}

func maxEffect(a, b val.EffectClass) val.EffectClass {
	rank := func(c val.EffectClass) int {
		switch c {
		case val.EffectIrreversible:
			return 3
		case val.EffectCompensable:
			return 2
		default:
			return 1
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	if a == "" {
		return val.EffectReadonly
	}
	return a
}

func (ev *Evaluator) evalPipe(ctx context.Context, turn, step int, pipe *lang.PipeExpr) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	cur, ex, efClass, emits, effs, err := ev.evalExpr(ctx, turn, step, pipe.Input)
	if err != nil {
		return cur, ex, efClass, emits, effs, err
	}

	for stIdx, st := range pipe.Stages {
		switch st.Verb {
		case "emit":
			maxBytes := preflight.DefaultEmitMaxBytes
			for _, a := range st.Args {
				av, _, _, _, aEffs, err := ev.evalExpr(ctx, turn, step, a.Value)
				effs = append(effs, aEffs...)
				if err != nil {
					return nil, ex, efClass, emits, effs, err
				}
				if a.Name == "" || a.Name == "max_bytes" {
					if iv, ok := av.(*val.IntVal); ok {
						if iv.V <= 0 || iv.V > preflight.HardEmitMaxBytes {
							return nil, ex, efClass, emits, effs, fmt.Errorf("emit max_bytes=%d out of range (1..%d)", iv.V, preflight.HardEmitMaxBytes)
						}
						maxBytes = int(iv.V)
					}
				}
			}
			proj := cur.Project()
			if len(proj) > maxBytes {
				// Return cur alongside the error so EvalCellWithCwd salvages it
				// under bindName (or auto-handle) and the agent does not have to
				// re-run the LHS command just to slice it.
				return cur, ex, efClass, emits, effs, fmt.Errorf(
					"emit projection is %s B (exceeds max_bytes=%s B); slice with `| tail N` or `| head N` or pass `| emit %d`",
					val.FormatComma(len(proj)), val.FormatComma(maxBytes), min(len(proj), preflight.HardEmitMaxBytes),
				)
			}
			lbl := pipePrefixLabel(pipe, stIdx)
			emits = append(emits, EmitOutput{Label: lbl, Text: string(proj)})
			// Pass cur, ex, efClass through unchanged so `x = expr | emit` binds cleanly.
			continue
		case "peek":
			n := 5
			for _, a := range st.Args {
				av, _, _, _, aEffs, err := ev.evalExpr(ctx, turn, step, a.Value)
				effs = append(effs, aEffs...)
				if err != nil {
					return nil, ex, efClass, emits, effs, err
				}
				if a.Name == "" || a.Name == "n" {
					if iv, ok := av.(*val.IntVal); ok && iv.V > 0 {
						n = int(iv.V)
					}
				}
			}
			lbl := pipePrefixLabel(pipe, stIdx)
			if lbl != "" {
				lbl = "peek: " + lbl
			} else {
				lbl = "peek"
			}
			emits = append(emits, EmitOutput{Label: lbl, Text: formatPeek(cur, n, preflight.DefaultEmitMaxBytes)})
			// Pass cur, ex, efClass through unchanged so `x = expr | peek 5` binds full value in L2.
			continue
		}

		var stageEffClass val.EffectClass
		var stageEffs []store.EffectEntry
		var stageErr error
		cur, stageEffClass, stageEffs, stageErr = ev.applyPipeStage(ctx, turn, step, cur, st)
		effs = append(effs, stageEffs...)
		efClass = maxEffect(efClass, stageEffClass)
		if stageErr != nil {
			return nil, ex, efClass, emits, effs, stageErr
		}
	}
	return cur, ex, efClass, emits, effs, nil
}

func pipePrefixLabel(pipe *lang.PipeExpr, stageIdx int) string {
	lbl := exprLabel(pipe.Input)
	for i := 0; i < stageIdx; i++ {
		st := pipe.Stages[i]
		lbl += " | " + st.Verb
		for _, a := range st.Args {
			if al := exprLabel(a.Value); al != "" {
				if a.Name != "" {
					lbl += " " + a.Name + "=" + al
				} else {
					lbl += " " + al
				}
			}
		}
	}
	return lbl
}

func (ev *Evaluator) applyPipeStage(ctx context.Context, turn, step int, input val.Value, st lang.PipeStage) (val.Value, val.EffectClass, []store.EffectEntry, error) {
	switch st.Verb {
	case "tail":
		n := 10
		if len(st.Args) == 1 {
			v, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
			if err != nil {
				return nil, val.EffectReadonly, nil, err
			}
			iv, ok := v.(*val.IntVal)
			if !ok {
				return nil, val.EffectReadonly, nil, fmt.Errorf("tail expects Int, got %s", v.Kind())
			}
			n = int(iv.V)
		}
		switch x := input.(type) {
		case *val.LinesVal:
			if n >= len(x.Lines) {
				return x, val.EffectReadonly, nil, nil
			}
			offset := len(x.Lines) - n
			return val.NewLinesFromSliceAt(x.Lines[offset:], x.BaseLine()+offset), val.EffectReadonly, nil, nil
		case *val.TableVal:
			if n >= len(x.Rows) {
				return x, val.EffectReadonly, nil, nil
			}
			return &val.TableVal{Columns: x.Columns, Rows: x.Rows[len(x.Rows)-n:]}, val.EffectReadonly, nil, nil
		case *val.ListVal:
			if n >= len(x.Items) {
				return x, val.EffectReadonly, nil, nil
			}
			return &val.ListVal{Items: x.Items[len(x.Items)-n:]}, val.EffectReadonly, nil, nil
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("tail expects Lines, Table, or List, got %s", input.Kind())
		}

	case "head":
		n := 10
		if len(st.Args) == 1 {
			v, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
			if err != nil {
				return nil, val.EffectReadonly, nil, err
			}
			iv, ok := v.(*val.IntVal)
			if !ok {
				return nil, val.EffectReadonly, nil, fmt.Errorf("head expects Int, got %s", v.Kind())
			}
			n = int(iv.V)
		}
		switch x := input.(type) {
		case *val.LinesVal:
			if n >= len(x.Lines) {
				return x, val.EffectReadonly, nil, nil
			}
			return val.NewLinesFromSliceAt(x.Lines[:n], x.BaseLine()), val.EffectReadonly, nil, nil
		case *val.TableVal:
			if n >= len(x.Rows) {
				return x, val.EffectReadonly, nil, nil
			}
			return &val.TableVal{Columns: x.Columns, Rows: x.Rows[:n]}, val.EffectReadonly, nil, nil
		case *val.ListVal:
			if n >= len(x.Items) {
				return x, val.EffectReadonly, nil, nil
			}
			return &val.ListVal{Items: x.Items[:n]}, val.EffectReadonly, nil, nil
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("head expects Lines, Table, or List, got %s", input.Kind())
		}

	case "count":
		switch x := input.(type) {
		case *val.LinesVal:
			return &val.IntVal{V: int64(len(x.Lines))}, val.EffectReadonly, nil, nil
		case *val.TableVal:
			return &val.IntVal{V: int64(len(x.Rows))}, val.EffectReadonly, nil, nil
		case *val.ListVal:
			return &val.IntVal{V: int64(len(x.Items))}, val.EffectReadonly, nil, nil
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("count expects Lines, Table, or List, got %s", input.Kind())
		}

	case "count_by":
		counts := make(map[string]int64)
		keyCol := "value"
		switch x := input.(type) {
		case *val.TableVal:
			if len(st.Args) != 1 {
				return nil, val.EffectReadonly, nil, fmt.Errorf("count_by on Table requires a column name, e.g. `| count_by status`")
			}
			switch a := st.Args[0].Value.(type) {
			case *lang.IdentExpr:
				keyCol = a.Name
			case *lang.StringLit:
				keyCol = a.Value
			default:
				return nil, val.EffectReadonly, nil, fmt.Errorf("count_by expects a column name")
			}
			for _, r := range x.Rows {
				counts[val.ScalarString(r[keyCol])]++
			}
		case *val.LinesVal:
			keyCol = "line"
			for _, l := range x.Lines {
				counts[l]++
			}
		case *val.ListVal:
			keyCol = "value"
			for _, it := range x.Items {
				counts[val.ScalarString(it)]++
			}
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("count_by expects Table, Lines, or List, got %s", input.Kind())
		}
		type kv struct {
			k string
			n int64
		}
		pairs := make([]kv, 0, len(counts))
		for k, n := range counts {
			pairs = append(pairs, kv{k: k, n: n})
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].n != pairs[j].n {
				return pairs[i].n > pairs[j].n
			}
			return pairs[i].k < pairs[j].k
		})
		rows := make([]map[string]val.Value, len(pairs))
		for i, p := range pairs {
			rows[i] = map[string]val.Value{
				keyCol:  &val.StringVal{V: p.k},
				"count": &val.IntVal{V: p.n},
			}
		}
		return &val.TableVal{Columns: []string{keyCol, "count"}, Rows: rows}, val.EffectReadonly, nil, nil

	case "grep":
		v, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
		if err != nil {
			return nil, val.EffectReadonly, nil, err
		}
		numbered := false
		before, after := 0, 0
		for _, a := range st.Args[1:] {
			av, _, _, _, _, err := ev.evalExpr(ctx, turn, step, a.Value)
			if err != nil {
				return nil, val.EffectReadonly, nil, err
			}
			switch a.Name {
			case "numbered":
				if b, ok := av.(*val.BoolVal); ok {
					numbered = b.V
				}
			case "context":
				if iv, ok := av.(*val.IntVal); ok {
					before = int(iv.V)
					after = int(iv.V)
				}
			case "before":
				if iv, ok := av.(*val.IntVal); ok {
					before = int(iv.V)
				}
			case "after":
				if iv, ok := av.(*val.IntVal); ok {
					after = int(iv.V)
				}
			}
		}
		pat := val.ScalarString(v)
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, val.EffectReadonly, nil, fmt.Errorf("grep invalid regex %q: %v", pat, err)
		}
		lines, ok := input.(*val.LinesVal)
		if !ok {
			lines = val.NewLines(string(input.Project()))
		}
		var out []string
		base := lines.BaseLine()
		if before <= 0 && after <= 0 {
			for idx, l := range lines.Lines {
				if re.MatchString(l) {
					if numbered {
						out = append(out, fmt.Sprintf("%d: %s", base+idx, l))
					} else {
						out = append(out, l)
					}
				}
			}
			return val.NewLinesFromSlice(out), val.EffectReadonly, nil, nil
		}
		// Context-aware grep: merge overlapping [m-before, m+after] ranges.
		type span struct{ lo, hi int }
		var spans []span
		for idx, l := range lines.Lines {
			if !re.MatchString(l) {
				continue
			}
			lo := idx - before
			if lo < 0 {
				lo = 0
			}
			hi := idx + after
			if hi >= len(lines.Lines) {
				hi = len(lines.Lines) - 1
			}
			if len(spans) > 0 && lo <= spans[len(spans)-1].hi+1 {
				if hi > spans[len(spans)-1].hi {
					spans[len(spans)-1].hi = hi
				}
			} else {
				spans = append(spans, span{lo: lo, hi: hi})
			}
		}
		for sIdx, sp := range spans {
			if sIdx > 0 {
				out = append(out, "--")
			}
			for i := sp.lo; i <= sp.hi; i++ {
				if numbered {
					out = append(out, fmt.Sprintf("%d: %s", base+i, lines.Lines[i]))
				} else {
					out = append(out, lines.Lines[i])
				}
			}
		}
		return val.NewLinesFromSlice(out), val.EffectReadonly, nil, nil

	case "slice":
		sv, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
		if err != nil {
			return nil, val.EffectReadonly, nil, err
		}
		siv, ok := sv.(*val.IntVal)
		if !ok {
			return nil, val.EffectReadonly, nil, fmt.Errorf("slice start expects Int, got %s", sv.Kind())
		}
		s := int(siv.V)
		var endPtr *int
		if len(st.Args) >= 2 {
			evv, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[1].Value)
			if err != nil {
				return nil, val.EffectReadonly, nil, err
			}
			eiv, ok := evv.(*val.IntVal)
			if !ok {
				return nil, val.EffectReadonly, nil, fmt.Errorf("slice end expects Int, got %s", evv.Kind())
			}
			en := int(eiv.V)
			endPtr = &en
		}
		v, err := sliceValue(input, &s, endPtr)
		return v, val.EffectReadonly, nil, err

	case "nl":
		lines, ok := input.(*val.LinesVal)
		if !ok {
			lines = val.NewLines(string(input.Project()))
		}
		base := lines.BaseLine()
		out := make([]string, len(lines.Lines))
		for i, l := range lines.Lines {
			out[i] = fmt.Sprintf("%d: %s", base+i, l)
		}
		return val.NewLinesFromSliceAt(out, base), val.EffectReadonly, nil, nil

	case "where":
		if lam, ok := st.Args[0].Value.(*lang.LambdaExpr); ok {
			return ev.applyWhereLambda(ctx, turn, step, input, lam)
		}
		return ev.applyWhereShorthand(ctx, turn, step, input, st.Args[0].Value)

	case "map", "each":
		switch arg := st.Args[0].Value.(type) {
		case *lang.LambdaExpr:
			return ev.applyMapEach(ctx, turn, step, input, arg)
		case *lang.IdentExpr:
			return ev.applyMapEachCallable(ctx, turn, step, input, arg.Name)
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("%s expects a lambda `x => expr` or unary callable (`json`, `jsonl`, `csv`, `tsv`, or 1-arg `fn`)", st.Verb)
		}

	case "select":
		tbl, ok := input.(*val.TableVal)
		if !ok {
			return nil, val.EffectReadonly, nil, fmt.Errorf("select expects Table, got %s", input.Kind())
		}
		cols := make([]string, 0, len(st.Args))
		for _, a := range st.Args {
			switch x := a.Value.(type) {
			case *lang.IdentExpr:
				cols = append(cols, x.Name)
			case *lang.StringLit:
				cols = append(cols, x.Value)
			default:
				return nil, val.EffectReadonly, nil, fmt.Errorf("select expects column names")
			}
		}
		rows := make([]map[string]val.Value, 0, len(tbl.Rows))
		for _, r := range tbl.Rows {
			nr := make(map[string]val.Value, len(cols))
			for _, c := range cols {
				nr[c] = r[c]
			}
			rows = append(rows, nr)
		}
		return &val.TableVal{Columns: cols, Rows: rows}, val.EffectReadonly, nil, nil

	case "sort":
		desc := false
		col := ""
		for _, a := range st.Args {
			if id, ok := a.Value.(*lang.IdentExpr); ok {
				if id.Name == "desc" {
					desc = true
				} else if id.Name == "asc" {
					desc = false
				} else if col == "" {
					col = id.Name
				} else {
					return nil, val.EffectReadonly, nil, fmt.Errorf("unexpected extra sort argument %q; use `| sort [col] [desc]`", id.Name)
				}
			} else if s, ok := a.Value.(*lang.StringLit); ok && col == "" {
				col = s.Value
			}
		}
		switch x := input.(type) {
		case *val.LinesVal:
			if col != "" {
				return nil, val.EffectReadonly, nil, fmt.Errorf("sort on Lines does not take column %q; use `| sort` or `| sort desc`", col)
			}
			cp := append([]string(nil), x.Lines...)
			sort.Slice(cp, func(i, j int) bool {
				if desc {
					return cp[i] > cp[j]
				}
				return cp[i] < cp[j]
			})
			return val.NewLinesFromSlice(cp), val.EffectReadonly, nil, nil
		case *val.TableVal:
			if col == "" && len(x.Columns) > 0 {
				col = x.Columns[0]
			} else if col != "" {
				found := false
				for _, c := range x.Columns {
					if c == col {
						found = true
						break
					}
				}
				if !found {
					return nil, val.EffectReadonly, nil, fmt.Errorf("unknown sort column %q; available columns: %s", col, strings.Join(x.Columns, ", "))
				}
			}
			cp := append([]map[string]val.Value(nil), x.Rows...)
			sort.SliceStable(cp, func(i, j int) bool {
				cmp := compareValues(cp[i][col], cp[j][col])
				if desc {
					return cmp > 0
				}
				return cmp < 0
			})
			return &val.TableVal{Columns: x.Columns, Rows: cp}, val.EffectReadonly, nil, nil
		case *val.ListVal:
			if col != "" {
				return nil, val.EffectReadonly, nil, fmt.Errorf("sort on List does not take column %q; use `| sort` or `| sort desc`", col)
			}
			cp := append([]val.Value(nil), x.Items...)
			sort.SliceStable(cp, func(i, j int) bool {
				cmp := compareValues(cp[i], cp[j])
				if desc {
					return cmp > 0
				}
				return cmp < 0
			})
			return &val.ListVal{Items: cp}, val.EffectReadonly, nil, nil
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("sort expects Lines, Table, or List, got %s", input.Kind())
		}

	case "lines":
		if lv, ok := input.(*val.ListVal); ok {
			out := make([]string, len(lv.Items))
			for i, it := range lv.Items {
				out[i] = val.ScalarString(it)
			}
			return val.NewLinesFromSlice(out), val.EffectReadonly, nil, nil
		}
		return val.NewLines(string(input.Project())), val.EffectReadonly, nil, nil

	case "unique":
		switch x := input.(type) {
		case *val.LinesVal:
			seen := make(map[string]struct{}, len(x.Lines))
			var out []string
			for _, l := range x.Lines {
				if _, ok := seen[l]; !ok {
					seen[l] = struct{}{}
					out = append(out, l)
				}
			}
			return val.NewLinesFromSlice(out), val.EffectReadonly, nil, nil
		case *val.ListVal:
			seen := make(map[string]struct{}, len(x.Items))
			var out []val.Value
			for _, it := range x.Items {
				k := val.ScalarString(it)
				if _, ok := seen[k]; !ok {
					seen[k] = struct{}{}
					out = append(out, it)
				}
			}
			return &val.ListVal{Items: out}, val.EffectReadonly, nil, nil
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("unique expects Lines or List, got %s", input.Kind())
		}

	case "reverse":
		switch x := input.(type) {
		case *val.LinesVal:
			cp := make([]string, len(x.Lines))
			for i := range x.Lines {
				cp[i] = x.Lines[len(x.Lines)-1-i]
			}
			return val.NewLinesFromSlice(cp), val.EffectReadonly, nil, nil
		case *val.TableVal:
			cp := make([]map[string]val.Value, len(x.Rows))
			for i := range x.Rows {
				cp[i] = x.Rows[len(x.Rows)-1-i]
			}
			return &val.TableVal{Columns: x.Columns, Rows: cp}, val.EffectReadonly, nil, nil
		case *val.ListVal:
			cp := make([]val.Value, len(x.Items))
			for i := range x.Items {
				cp[i] = x.Items[len(x.Items)-1-i]
			}
			return &val.ListVal{Items: cp}, val.EffectReadonly, nil, nil
		default:
			return nil, val.EffectReadonly, nil, fmt.Errorf("reverse expects Lines, Table, or List, got %s", input.Kind())
		}

	default:
		return nil, val.EffectReadonly, nil, fmt.Errorf("unknown pipeline verb %q", st.Verb)
	}
}

func parseDelimitedTable(raw string, comma rune) (*val.TableVal, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return &val.TableVal{}, nil
	}
	r := csv.NewReader(strings.NewReader(trimmed))
	r.Comma = comma
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	records, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return &val.TableVal{}, nil
	}
	cols := make([]string, len(records[0]))
	for i, c := range records[0] {
		cols[i] = strings.TrimSpace(c)
	}
	rows := make([]map[string]val.Value, 0, len(records)-1)
	for _, rec := range records[1:] {
		row := make(map[string]val.Value, len(cols))
		for i, col := range cols {
			cell := ""
			if i < len(rec) {
				cell = rec[i]
			}
			row[col] = parseCSVCell(cell)
		}
		rows = append(rows, row)
	}
	return &val.TableVal{Columns: cols, Rows: rows}, nil
}

func parseCSVCell(s string) val.Value {
	t := strings.TrimSpace(s)
	if t == "" {
		return &val.StringVal{V: ""}
	}
	// Preserve leading-zero identifiers (e.g. "007", "0123") as strings.
	digits := t
	if digits[0] == '-' && len(digits) > 1 {
		digits = digits[1:]
	}
	if len(digits) > 1 && digits[0] == '0' && digits[1] != '.' {
		return &val.StringVal{V: s}
	}
	if iv, err := strconv.ParseInt(t, 10, 64); err == nil {
		return &val.IntVal{V: iv}
	}
	if strings.ContainsAny(t, ".eE") {
		if fv, err := strconv.ParseFloat(t, 64); err == nil {
			return &val.FloatVal{V: fv}
		}
	}
	return &val.StringVal{V: s}
}

func (ev *Evaluator) applyWhereShorthand(ctx context.Context, turn, step int, input val.Value, pred lang.Expr) (val.Value, val.EffectClass, []store.EffectEntry, error) {
	prevRow := ev.whereRow
	defer func() { ev.whereRow = prevRow }()

	var effs []store.EffectEntry
	efClass := val.EffectReadonly
	switch x := input.(type) {
	case *val.LinesVal:
		var out []string
		for _, l := range x.Lines {
			ev.whereRow = map[string]val.Value{"line": &val.StringVal{V: l}}
			v, _, ec, _, ef, err := ev.evalExpr(ctx, turn, step, pred)
			effs = append(effs, ef...)
			efClass = maxEffect(efClass, ec)
			if err != nil {
				return nil, efClass, effs, err
			}
			if isTruthy(v) {
				out = append(out, l)
			}
		}
		return val.NewLinesFromSlice(out), efClass, effs, nil
	case *val.TableVal:
		var rows []map[string]val.Value
		for _, row := range x.Rows {
			ev.whereRow = row
			v, _, ec, _, ef, err := ev.evalExpr(ctx, turn, step, pred)
			effs = append(effs, ef...)
			efClass = maxEffect(efClass, ec)
			if err != nil {
				return nil, efClass, effs, err
			}
			if isTruthy(v) {
				rows = append(rows, row)
			}
		}
		return &val.TableVal{Columns: x.Columns, Rows: rows}, efClass, effs, nil
	default:
		return nil, val.EffectReadonly, nil, fmt.Errorf("where shorthand expects Lines or Table (for List use `| where x => ...`), got %s", input.Kind())
	}
}

func (ev *Evaluator) applyWhereLambda(ctx context.Context, turn, step int, input val.Value, lam *lang.LambdaExpr) (val.Value, val.EffectClass, []store.EffectEntry, error) {
	var effs []store.EffectEntry
	efClass := val.EffectReadonly
	evalItem := func(item val.Value) (bool, error) {
		ev.pushEnv(map[string]val.Value{lam.Param: item})
		v, _, ec, _, ef, err := ev.evalExpr(ctx, turn, step, lam.Body)
		ev.popEnv()
		effs = append(effs, ef...)
		efClass = maxEffect(efClass, ec)
		if err != nil {
			return false, err
		}
		return isTruthy(v), nil
	}

	switch x := input.(type) {
	case *val.LinesVal:
		var out []string
		for _, l := range x.Lines {
			ok, err := evalItem(&val.StringVal{V: l})
			if err != nil {
				return nil, efClass, effs, err
			}
			if ok {
				out = append(out, l)
			}
		}
		return val.NewLinesFromSlice(out), efClass, effs, nil
	case *val.TableVal:
		var rows []map[string]val.Value
		for _, row := range x.Rows {
			ok, err := evalItem(val.NewRecord(x.Columns, row))
			if err != nil {
				return nil, efClass, effs, err
			}
			if ok {
				rows = append(rows, row)
			}
		}
		return &val.TableVal{Columns: x.Columns, Rows: rows}, efClass, effs, nil
	case *val.ListVal:
		var items []val.Value
		for _, it := range x.Items {
			ok, err := evalItem(it)
			if err != nil {
				return nil, efClass, effs, err
			}
			if ok {
				items = append(items, it)
			}
		}
		return &val.ListVal{Items: items}, efClass, effs, nil
	default:
		return nil, val.EffectReadonly, nil, fmt.Errorf("where expects Lines, Table, or List, got %s", input.Kind())
	}
}

func isDecoderFunc(name string) bool {
	switch name {
	case "json", "jsonl", "csv", "tsv":
		return true
	default:
		return false
	}
}

func decodeStructured(kind string, input val.Value) (val.Value, error) {
	var raw []byte
	var linesVal *val.LinesVal
	switch x := input.(type) {
	case *val.LinesVal:
		linesVal = x
		raw = x.Project()
	case *val.StringVal:
		raw = []byte(x.V)
	case *val.BlobVal:
		raw = x.Data
	case *val.ListVal:
		return nil, fmt.Errorf("%s() expects Lines, String, or Blob, got List; use `| map %s` to parse each item", kind, kind)
	default:
		return nil, fmt.Errorf("%s() expects Lines, String, or Blob, got %s", kind, input.Kind())
	}

	switch kind {
	case "json":
		jv, err := val.NewJson(raw)
		if err != nil {
			return nil, fmt.Errorf("json parse failed: %v", err)
		}
		return val.FromJSONValue(jv.Parsed), nil
	case "jsonl":
		if linesVal == nil {
			linesVal = val.NewLines(string(raw))
		}
		var parsed []any
		for i, l := range linesVal.Lines {
			trimmed := strings.TrimSpace(l)
			if trimmed == "" {
				continue
			}
			var item any
			if err := json.Unmarshal([]byte(trimmed), &item); err != nil {
				if sanitized, changed := val.SanitizeNonStandardJSON([]byte(trimmed)); changed {
					if err2 := json.Unmarshal(sanitized, &item); err2 == nil {
						parsed = append(parsed, item)
						continue
					}
				}
				return nil, fmt.Errorf("jsonl parse failed at line %d: %v", i+1, err)
			}
			parsed = append(parsed, item)
		}
		return val.FromJSONValue(parsed), nil
	case "csv":
		tbl, err := parseDelimitedTable(string(raw), ',')
		if err != nil {
			return nil, fmt.Errorf("csv parse failed: %v", err)
		}
		return tbl, nil
	case "tsv":
		tbl, err := parseDelimitedTable(string(raw), '\t')
		if err != nil {
			return nil, fmt.Errorf("tsv parse failed: %v", err)
		}
		return tbl, nil
	default:
		return nil, fmt.Errorf("unknown decoder %q", kind)
	}
}

func (ev *Evaluator) applyMapEachItems(input val.Value, fn func(it val.Value) (val.Value, val.EffectClass, []store.EffectEntry, error)) (val.Value, val.EffectClass, []store.EffectEntry, error) {
	var items []val.Value
	switch x := input.(type) {
	case *val.LinesVal:
		items = make([]val.Value, len(x.Lines))
		for i, l := range x.Lines {
			items[i] = &val.StringVal{V: l}
		}
	case *val.TableVal:
		items = make([]val.Value, len(x.Rows))
		for i, row := range x.Rows {
			items[i] = val.NewRecord(x.Columns, row)
		}
	case *val.ListVal:
		items = x.Items
	default:
		return nil, val.EffectReadonly, nil, fmt.Errorf("map/each expects Lines, Table, or List, got %s", input.Kind())
	}

	results := make([]val.Value, 0, len(items))
	var effs []store.EffectEntry
	efClass := val.EffectReadonly
	allRecords := len(items) > 0

	for _, it := range items {
		v, ec, ef, err := fn(it)
		effs = append(effs, ef...)
		efClass = maxEffect(efClass, ec)
		if err != nil {
			return nil, efClass, effs, err
		}
		if _, isRec := v.(*val.RecordVal); !isRec {
			allRecords = false
		}
		results = append(results, v)
	}

	// Promote non-empty homogeneous Record results into a Table so downstream
	// `| sort`, `| select`, and `| where` work immediately.
	if allRecords {
		var cols []string
		seen := make(map[string]struct{})
		rows := make([]map[string]val.Value, 0, len(results))
		for _, r := range results {
			rec := r.(*val.RecordVal)
			for _, k := range rec.Order {
				if _, ok := seen[k]; !ok {
					seen[k] = struct{}{}
					cols = append(cols, k)
				}
			}
			rows = append(rows, rec.Fields)
		}
		return &val.TableVal{Columns: cols, Rows: rows}, efClass, effs, nil
	}

	return &val.ListVal{Items: results}, efClass, effs, nil
}

func (ev *Evaluator) applyMapEach(ctx context.Context, turn, step int, input val.Value, lam *lang.LambdaExpr) (val.Value, val.EffectClass, []store.EffectEntry, error) {
	return ev.applyMapEachItems(input, func(it val.Value) (val.Value, val.EffectClass, []store.EffectEntry, error) {
		ev.pushEnv(map[string]val.Value{lam.Param: it})
		v, _, ec, _, ef, err := ev.evalExpr(ctx, turn, step, lam.Body)
		ev.popEnv()
		return v, ec, ef, err
	})
}

func (ev *Evaluator) applyMapEachCallable(ctx context.Context, turn, step int, input val.Value, name string) (val.Value, val.EffectClass, []store.EffectEntry, error) {
	if isDecoderFunc(name) {
		return ev.applyMapEachItems(input, func(it val.Value) (val.Value, val.EffectClass, []store.EffectEntry, error) {
			v, err := decodeStructured(name, it)
			return v, val.EffectReadonly, nil, err
		})
	}
	if recipe, ok := ev.Store.GetRecipe(name); ok {
		if len(recipe.Params) != 1 {
			return nil, val.EffectReadonly, nil, fmt.Errorf("map/each expects a 1-argument recipe, but %q takes %d argument(s)", name, len(recipe.Params))
		}
		return ev.applyMapEachItems(input, func(it val.Value) (val.Value, val.EffectClass, []store.EffectEntry, error) {
			v, _, ec, _, ef, err := ev.evalRecipe(ctx, turn, step, recipe, []val.Value{it}, nil)
			return v, ec, ef, err
		})
	}
	return nil, val.EffectReadonly, nil, fmt.Errorf("map/each expects a lambda `x => expr` or unary callable (`json`, `jsonl`, `csv`, `tsv`, or 1-arg `fn`), got %q", name)
}

func matchPredicate(lhs val.Value, op string, rhs val.Value) (bool, error) {
	ls := val.ScalarString(lhs)
	rs := val.ScalarString(rhs)
	switch op {
	case "contains":
		return strings.Contains(ls, rs), nil
	case "not contains":
		return !strings.Contains(ls, rs), nil
	case "matches":
		re, err := regexp.Compile(rs)
		if err != nil {
			return false, fmt.Errorf("invalid regex %q: %v", rs, err)
		}
		return re.MatchString(ls), nil
	case "not matches":
		re, err := regexp.Compile(rs)
		if err != nil {
			return false, fmt.Errorf("invalid regex %q: %v", rs, err)
		}
		return !re.MatchString(ls), nil
	case "==":
		return compareValues(lhs, rhs) == 0, nil
	case "!=":
		return compareValues(lhs, rhs) != 0, nil
	case "<":
		return compareValues(lhs, rhs) < 0, nil
	case "<=":
		return compareValues(lhs, rhs) <= 0, nil
	case ">":
		return compareValues(lhs, rhs) > 0, nil
	case ">=":
		return compareValues(lhs, rhs) >= 0, nil
	default:
		return false, fmt.Errorf("unsupported predicate operator %q", op)
	}
}

func compareValues(a, b val.Value) int {
	af, aNum := toFloat(a)
	bf, bNum := toFloat(b)
	if aNum && bNum {
		switch {
		case af < bf:
			return -1
		case af > bf:
			return 1
		default:
			return 0
		}
	}
	as := val.ScalarString(a)
	bs := val.ScalarString(b)
	return strings.Compare(as, bs)
}

func toFloat(v val.Value) (float64, bool) {
	switch x := v.(type) {
	case *val.IntVal:
		return float64(x.V), true
	case *val.FloatVal:
		return x.V, true
	case *val.StringVal:
		if f, err := strconv.ParseFloat(x.V, 64); err == nil {
			return f, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func clampRange(length int, startPtr, endPtr *int) (int, int) {
	s := 0
	if startPtr != nil {
		s = *startPtr
		if s < 0 {
			s = length + s
		}
	}
	e := length
	if endPtr != nil {
		e = *endPtr
		if e < 0 {
			e = length + e
		}
	}
	if s < 0 {
		s = 0
	}
	if s > length {
		s = length
	}
	if e < s {
		e = s
	}
	if e > length {
		e = length
	}
	return s, e
}

func sliceValue(v val.Value, startPtr, endPtr *int) (val.Value, error) {
	switch x := v.(type) {
	case *val.LinesVal:
		s, e := clampRange(len(x.Lines), startPtr, endPtr)
		return val.NewLinesFromSliceAt(x.Lines[s:e], x.BaseLine()+s), nil
	case *val.TableVal:
		s, e := clampRange(len(x.Rows), startPtr, endPtr)
		return &val.TableVal{Columns: x.Columns, Rows: x.Rows[s:e]}, nil
	case *val.ListVal:
		s, e := clampRange(len(x.Items), startPtr, endPtr)
		cp := make([]val.Value, e-s)
		copy(cp, x.Items[s:e])
		return &val.ListVal{Items: cp}, nil
	default:
		return nil, fmt.Errorf("cannot slice %s (supported: Lines, Table, List)", v.Kind())
	}
}
