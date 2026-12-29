package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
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
	Turn     int
	Receipts []string
	Emits    []EmitOutput
	Failure  *FailureReceipt
}

// Evaluator executes parsed cells against a SessionStore and Runner.
type Evaluator struct {
	Store      *store.SessionStore
	Runner     *exec.Runner
	currentCwd string
}

func New(st *store.SessionStore, r *exec.Runner) *Evaluator {
	return &Evaluator{Store: st, Runner: r}
}

// EvalCell parses, preflight-checks, and runs a cell with roll-forward salvage.
func (ev *Evaluator) EvalCell(ctx context.Context, src string) *CellResult {
	return ev.EvalCellWithCwd(ctx, src, "")
}

// EvalCellWithCwd evaluates a cell with an explicit caller working directory so
// a shared persistent daemon resolves relative paths and local() targets in the
// caller's directory.
func (ev *Evaluator) EvalCellWithCwd(ctx context.Context, src, cwd string) *CellResult {
	ev.currentCwd = cwd
	turn := ev.Store.NextTurn()
	res := &CellResult{Turn: turn}

	cell, err := lang.ParseCell(src)
	if err != nil {
		res.Failure = &FailureReceipt{Step: 1, Error: err.Error(), SalvagedHandles: map[string]string{}}
		ev.Store.AppendTurn(src, nil, nil, err.Error())
		return res
	}

	if err := preflight.Check(cell, ev.Store.MetaSnapshot()); err != nil {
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

	for idx, stmt := range cell.Stmts {
		step := idx + 1
		if ctx.Err() != nil {
			res.Failure = &FailureReceipt{
				Step:             step,
				Error:            "interrupted (SIGINT); prior handles salvaged",
				SalvagedHandles:  salvaged,
				EffectsCommitted: committedEffects,
			}
			ev.Store.AppendTurn(src, res.Receipts, emitTexts(res.Emits), res.Failure.Error)
			return res
		}

		start := time.Now()
		var bindName string
		var expr lang.Expr
		switch s := stmt.(type) {
		case *lang.AssignStmt:
			bindName = s.Name
			expr = s.Expr
		case *lang.ExprStmt:
			expr = s.Expr
		}

		v, exitVal, effect, emitted, stepEffects, err := ev.evalExpr(ctx, turn, step, expr)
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
			ev.Store.AppendTurn(src, res.Receipts, emitTexts(res.Emits), errMsg)
			return res
		}

		if emitted != nil {
			res.Emits = append(res.Emits, *emitted)
			// Bare emit(...) statements don't bind a new L2 handle unless assigned.
			if bindName == "" {
				continue
			}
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
			ev.Store.AppendTurn(src, res.Receipts, emitTexts(res.Emits), err.Error())
			return res
		}
		salvaged[entry.Name] = entry.Value.Summary()
		res.Receipts = append(res.Receipts, val.FormatReceipt(entry.Name, entry.Value, entry.Exit, entry.Duration, entry.Effect))
	}

	ev.Store.AppendTurn(src, res.Receipts, emitTexts(res.Emits), "")
	return res
}

func emitTexts(emits []EmitOutput) []string {
	out := make([]string, len(emits))
	for i, e := range emits {
		out[i] = e.Text
	}
	return out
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
	case *val.ListVal:
		return x != nil
	case *val.NoneVal:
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
	default:
		return ""
	}
}

func (ev *Evaluator) evalExpr(ctx context.Context, turn, step int, expr lang.Expr) (val.Value, *val.ExitVal, val.EffectClass, *EmitOutput, []store.EffectEntry, error) {
	switch e := expr.(type) {
	case *lang.StringLit:
		return &val.StringVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.IntLit:
		return &val.IntVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.FloatLit:
		return &val.FloatVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.BoolLit:
		return &val.BoolVal{V: e.Value}, nil, val.EffectReadonly, nil, nil, nil
	case *lang.NoneLit:
		return &val.NoneVal{}, nil, val.EffectReadonly, nil, nil, nil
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
		entry, ok := ev.Store.Get(e.Name)
		if !ok {
			return nil, nil, val.EffectReadonly, nil, nil, fmt.Errorf("unbound handle %q", e.Name)
		}
		return entry.Value, nil, val.EffectReadonly, nil, nil, nil
	case *lang.FieldExpr:
		obj, _, _, _, effs, err := ev.evalExpr(ctx, turn, step, e.Object)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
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
	case *lang.FallbackExpr:
		v, ex, efClass, em, effs, err := ev.evalExpr(ctx, turn, step, e.Left)
		if err == nil {
			return v, ex, efClass, em, effs, nil
		}
		v2, ex2, efClass2, em2, effs2, err2 := ev.evalExpr(ctx, turn, step, e.Right)
		return v2, ex2, efClass2, em2, append(effs, effs2...), err2
	case *lang.CallExpr:
		return ev.evalCall(ctx, turn, step, e)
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

func (ev *Evaluator) evalCall(ctx context.Context, turn, step int, call *lang.CallExpr) (val.Value, *val.ExitVal, val.EffectClass, *EmitOutput, []store.EffectEntry, error) {
	// Builtin function call
	if id, ok := call.Callee.(*lang.IdentExpr); ok {
		pos, kw, effs, err := ev.evalArgs(ctx, turn, step, call.Args)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
		}
		switch id.Name {
		case "local":
			dir := ev.currentCwd
			if len(pos) >= 1 {
				argDir := val.ScalarString(pos[0])
				if !filepath.IsAbs(argDir) && dir != "" {
					dir = filepath.Join(dir, argDir)
				} else {
					dir = argDir
				}
				dir = filepath.Clean(dir)
			}
			return val.LocalTargetAt(dir), nil, val.EffectReadonly, nil, effs, nil
		case "ssh":
			if len(pos) < 1 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("ssh(host) requires a host string")
			}
			host, ok := pos[0].(*val.StringVal)
			if !ok {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("ssh(host) expects String, got %s", pos[0].Kind())
			}
			return &val.TargetVal{Hops: []val.TargetHop{{Kind: "ssh", Arg: host.V}}}, nil, val.EffectReadonly, nil, effs, nil
		case "emit":
			if len(pos) < 1 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("emit(expr, max_bytes=4096) requires an expression")
			}
			maxBytes := preflight.DefaultEmitMaxBytes
			if mb, ok := kw["max_bytes"]; ok {
				if iv, ok := mb.(*val.IntVal); ok {
					maxBytes = int(iv.V)
				}
			}
			proj := pos[0].Project()
			if len(proj) > maxBytes {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf(
					"emit projection is %s (exceeds max_bytes=%s); slice with `| tail N` or `| head N` or pass max_bytes=%d",
					val.FormatBytes(len(proj)), val.FormatBytes(maxBytes), min(len(proj), preflight.HardEmitMaxBytes),
				)
			}
			return pos[0], nil, val.EffectReadonly, &EmitOutput{Label: exprLabel(call.Args[0].Value), Text: string(proj)}, effs, nil
		case "fail":
			msg := "explicit fail()"
			if len(pos) > 0 {
				msg = val.ScalarString(pos[0])
			}
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("%s", msg)
		case "compact":
			if len(pos) < 3 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("compact(from_turn, to_turn, summary) requires 3 arguments")
			}
			fromI, ok1 := pos[0].(*val.IntVal)
			toI, ok2 := pos[1].(*val.IntVal)
			sumS, ok3 := pos[2].(*val.StringVal)
			if !ok1 || !ok2 || !ok3 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("compact(from_turn: Int, to_turn: Int, summary: String) argument type mismatch")
			}
			rec := ev.Store.RecordCompaction(int(fromI.V), int(toI.V), sumS.V)
			out := val.NewRecord([]string{"from_turn", "to_turn", "summary"}, map[string]val.Value{
				"from_turn": &val.IntVal{V: int64(rec.FromTurn)},
				"to_turn":   &val.IntVal{V: int64(rec.ToTurn)},
				"summary":   &val.StringVal{V: rec.Summary},
			})
			return out, nil, val.EffectReadonly, nil, effs, nil
		case "preview":
			if len(pos) < 1 {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("preview(template, bind={...}) requires a template string")
			}
			tpl, ok := pos[0].(*val.StringVal)
			if !ok {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("preview template must be String, got %s", pos[0].Kind())
			}
			rendered := tpl.V
			var bindRec *val.RecordVal
			if len(pos) >= 2 {
				bindRec, _ = pos[1].(*val.RecordVal)
			}
			if b, ok := kw["bind"]; ok {
				bindRec, _ = b.(*val.RecordVal)
			}
			if bindRec != nil {
				for _, k := range bindRec.Order {
					rendered = strings.ReplaceAll(rendered, "{"+k+"}", val.ScalarString(bindRec.Fields[k]))
				}
			}
			return &val.StringVal{V: rendered}, nil, val.EffectReadonly, nil, effs, nil
		case "handles":
			list := ev.Store.ListHandles()
			cols := []string{"name", "summary", "effect"}
			rows := make([]map[string]val.Value, 0, len(list))
			for _, h := range list {
				rows = append(rows, map[string]val.Value{
					"name":    &val.StringVal{V: h.Name},
					"summary": &val.StringVal{V: h.Value.Summary()},
					"effect":  &val.StringVal{V: string(h.Effect)},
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
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown function %q", id.Name)
		}
	}

	// Method call on namespace or object
	if fe, ok := call.Callee.(*lang.FieldExpr); ok {
		pos, kw, effs, err := ev.evalArgs(ctx, turn, step, call.Args)
		if err != nil {
			return nil, nil, val.EffectReadonly, nil, effs, err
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
			return ev.evalTargetMethod(ctx, turn, step, recv, fe.Field, pos, kw, effs)
		case *val.RunningHandleVal:
			return ev.evalJobMethod(ctx, turn, step, recv, fe.Field, pos, kw, effs)
		default:
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("%s has no method %q", recv.Kind(), fe.Field)
		}
	}

	return nil, nil, val.EffectReadonly, nil, nil, fmt.Errorf("expression is not callable")
}

func (ev *Evaluator) evalTargetMethod(ctx context.Context, turn, step int, target *val.TargetVal, method string, pos []val.Value, kw map[string]val.Value, effs []store.EffectEntry) (val.Value, *val.ExitVal, val.EffectClass, *EmitOutput, []store.EffectEntry, error) {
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
		if !dryRun {
			ef := ev.Store.LogEffect(turn, step, val.EffectCompensable, fmt.Sprintf("edit %s on %s (%d hunk(s))", path, target.Describe(), len(edits)), fmt.Sprintf("git checkout -- %s", path))
			effs = append(effs, ef)
		}
		diffLines, ex, err := ev.Runner.Edit(ctx, target, path, edits, replaceAll, dryRun)
		cls := val.EffectCompensable
		if dryRun {
			cls = val.EffectReadonly
		}
		return diffLines, ex, cls, nil, effs, err
	case "write":
		if len(pos) < 2 {
			return nil, nil, val.EffectCompensable, nil, effs, fmt.Errorf("target.write(path, content) requires path and content")
		}
		path := val.ScalarString(pos[0])
		content := string(pos[1].Project())
		dryRun := false
		if dr, ok := kw["dry_run"]; ok {
			if bv, ok := dr.(*val.BoolVal); ok {
				dryRun = bv.V
			}
		}
		if !dryRun {
			ef := ev.Store.LogEffect(turn, step, val.EffectCompensable, fmt.Sprintf("write %s on %s (%d B)", path, target.Describe(), len(content)), fmt.Sprintf("restore/rm %s", path))
			effs = append(effs, ef)
		}
		ex, _, err := ev.Runner.Write(ctx, target, path, content, dryRun)
		cls := val.EffectCompensable
		if dryRun {
			cls = val.EffectReadonly
		}
		return ex, ex, cls, nil, effs, err
	case "exec", "run":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("target.%s(cmd) requires a command string", method)
		}
		cmdStr := val.ScalarString(pos[0])
		timeout := 30 * time.Second
		if method == "run" {
			timeout = 0 // detach immediately unless timeout specified
		}
		if tv, ok := kw["timeout"]; ok {
			d, err := time.ParseDuration(val.ScalarString(tv))
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid timeout %q; use Go duration like \"30s\" or \"500ms\"", val.ScalarString(tv))
			}
			timeout = d
		}
		onTimeout := "kill"
		if ot, ok := kw["on_timeout"]; ok {
			onTimeout = val.ScalarString(ot)
		}
		effect := val.EffectCompensable
		if efv, ok := kw["effect"]; ok {
			switch val.ScalarString(efv) {
			case "@compensable", "compensable":
				effect = val.EffectCompensable
			case "@irreversible", "irreversible":
				effect = val.EffectIrreversible
			case "@readonly", "readonly":
				effect = val.EffectReadonly
			default:
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid effect=%q; use @readonly, @compensable, or @irreversible", val.ScalarString(efv))
			}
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
			ef := ev.Store.LogEffect(turn, step, effect, fmt.Sprintf("%s on %s: %s", method, target.Describe(), cmdStr), undo)
			effs = append(effs, ef)
		}
		var v val.Value
		var ex *val.ExitVal
		var err error
		if method == "run" {
			v, ex, err = ev.Runner.Run(ctx, target, cmdStr, timeout, onTimeout, effect, allowFail)
		} else {
			v, ex, err = ev.Runner.Exec(ctx, target, cmdStr, timeout, onTimeout, effect, allowFail)
		}
		return v, ex, effect, nil, effs, err
	default:
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown Target method %q", method)
	}
}

func (ev *Evaluator) evalJobMethod(ctx context.Context, turn, step int, job *val.RunningHandleVal, method string, pos []val.Value, kw map[string]val.Value, effs []store.EffectEntry) (val.Value, *val.ExitVal, val.EffectClass, *EmitOutput, []store.EffectEntry, error) {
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
		lines, err := ev.Runner.JobTail(job.ID, n)
		return lines, nil, val.EffectReadonly, nil, effs, err
	case "wait":
		var timeout time.Duration
		if len(pos) >= 1 {
			d, err := time.ParseDuration(val.ScalarString(pos[0]))
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait duration %q", val.ScalarString(pos[0]))
			}
			timeout = d
		}
		ex, err := ev.Runner.JobWait(ctx, job.ID, timeout)
		return ex, ex, val.EffectReadonly, nil, effs, err
	case "wait_for":
		if len(pos) < 1 {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("job.wait_for(pattern, timeout=\"60s\") requires a regex pattern")
		}
		timeout := 60 * time.Second
		if len(pos) >= 2 {
			d, err := time.ParseDuration(val.ScalarString(pos[1]))
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_for timeout %q", val.ScalarString(pos[1]))
			}
			timeout = d
		}
		if tv, ok := kw["timeout"]; ok {
			d, err := time.ParseDuration(val.ScalarString(tv))
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait_for timeout %q", val.ScalarString(tv))
			}
			timeout = d
		}
		rec, err := ev.Runner.JobWaitFor(ctx, job.ID, val.ScalarString(pos[0]), timeout)
		return rec, nil, val.EffectReadonly, nil, effs, err
	case "kill":
		ef := ev.Store.LogEffect(turn, step, val.EffectIrreversible, fmt.Sprintf("kill job %s (%s)", job.ID, job.Cmd), "")
		effs = append(effs, ef)
		ex, err := ev.Runner.JobKill(job.ID)
		return ex, ex, val.EffectIrreversible, nil, effs, err
	default:
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown RunningHandle method %q", method)
	}
}

func (ev *Evaluator) evalPipe(ctx context.Context, turn, step int, pipe *lang.PipeExpr) (val.Value, *val.ExitVal, val.EffectClass, *EmitOutput, []store.EffectEntry, error) {
	cur, ex, efClass, _, effs, err := ev.evalExpr(ctx, turn, step, pipe.Input)
	if err != nil {
		return nil, ex, efClass, nil, effs, err
	}

	for _, st := range pipe.Stages {
		var stageErr error
		cur, stageErr = ev.applyPipeStage(ctx, turn, step, cur, st)
		if stageErr != nil {
			return nil, ex, efClass, nil, effs, stageErr
		}
	}
	return cur, ex, efClass, nil, effs, nil
}

func (ev *Evaluator) applyPipeStage(ctx context.Context, turn, step int, input val.Value, st lang.PipeStage) (val.Value, error) {
	switch st.Verb {
	case "tail":
		n := 10
		if len(st.Args) == 1 {
			v, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
			if err != nil {
				return nil, err
			}
			iv, ok := v.(*val.IntVal)
			if !ok {
				return nil, fmt.Errorf("tail expects Int, got %s", v.Kind())
			}
			n = int(iv.V)
		}
		switch x := input.(type) {
		case *val.LinesVal:
			if n >= len(x.Lines) {
				return x, nil
			}
			return val.NewLinesFromSlice(x.Lines[len(x.Lines)-n:]), nil
		case *val.TableVal:
			if n >= len(x.Rows) {
				return x, nil
			}
			return &val.TableVal{Columns: x.Columns, Rows: x.Rows[len(x.Rows)-n:]}, nil
		default:
			return nil, fmt.Errorf("tail expects Lines or Table, got %s", input.Kind())
		}

	case "head":
		n := 10
		if len(st.Args) == 1 {
			v, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
			if err != nil {
				return nil, err
			}
			iv, ok := v.(*val.IntVal)
			if !ok {
				return nil, fmt.Errorf("head expects Int, got %s", v.Kind())
			}
			n = int(iv.V)
		}
		switch x := input.(type) {
		case *val.LinesVal:
			if n >= len(x.Lines) {
				return x, nil
			}
			return val.NewLinesFromSlice(x.Lines[:n]), nil
		case *val.TableVal:
			if n >= len(x.Rows) {
				return x, nil
			}
			return &val.TableVal{Columns: x.Columns, Rows: x.Rows[:n]}, nil
		default:
			return nil, fmt.Errorf("head expects Lines or Table, got %s", input.Kind())
		}

	case "count":
		switch x := input.(type) {
		case *val.LinesVal:
			return &val.IntVal{V: int64(len(x.Lines))}, nil
		case *val.TableVal:
			return &val.IntVal{V: int64(len(x.Rows))}, nil
		case *val.ListVal:
			return &val.IntVal{V: int64(len(x.Items))}, nil
		default:
			return nil, fmt.Errorf("count expects Lines, Table, or List, got %s", input.Kind())
		}

	case "grep":
		v, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
		if err != nil {
			return nil, err
		}
		numbered := false
		before, after := 0, 0
		for _, a := range st.Args[1:] {
			av, _, _, _, _, err := ev.evalExpr(ctx, turn, step, a.Value)
			if err != nil {
				return nil, err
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
			return nil, fmt.Errorf("grep invalid regex %q: %v", pat, err)
		}
		lines, ok := input.(*val.LinesVal)
		if !ok {
			lines = val.NewLines(string(input.Project()))
		}
		var out []string
		if before <= 0 && after <= 0 {
			for idx, l := range lines.Lines {
				if re.MatchString(l) {
					if numbered {
						out = append(out, fmt.Sprintf("%d: %s", idx+1, l))
					} else {
						out = append(out, l)
					}
				}
			}
			return val.NewLinesFromSlice(out), nil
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
					out = append(out, fmt.Sprintf("%d: %s", i+1, lines.Lines[i]))
				} else {
					out = append(out, lines.Lines[i])
				}
			}
		}
		return val.NewLinesFromSlice(out), nil

	case "slice":
		sv, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[0].Value)
		if err != nil {
			return nil, err
		}
		siv, ok := sv.(*val.IntVal)
		if !ok {
			return nil, fmt.Errorf("slice start expects Int, got %s", sv.Kind())
		}
		s := int(siv.V)
		var endPtr *int
		if len(st.Args) >= 2 {
			evv, _, _, _, _, err := ev.evalExpr(ctx, turn, step, st.Args[1].Value)
			if err != nil {
				return nil, err
			}
			eiv, ok := evv.(*val.IntVal)
			if !ok {
				return nil, fmt.Errorf("slice end expects Int, got %s", evv.Kind())
			}
			en := int(eiv.V)
			endPtr = &en
		}
		return sliceValue(input, &s, endPtr)

	case "nl":
		lines, ok := input.(*val.LinesVal)
		if !ok {
			lines = val.NewLines(string(input.Project()))
		}
		out := make([]string, len(lines.Lines))
		for i, l := range lines.Lines {
			out[i] = fmt.Sprintf("%d: %s", i+1, l)
		}
		return val.NewLinesFromSlice(out), nil

	case "where":
		pred, ok := st.Args[0].Value.(*lang.BinaryExpr)
		if !ok {
			return nil, fmt.Errorf("where expects a comparison like `line contains \"OOM\"` or `size > 100`")
		}
		fieldIdent, ok := pred.Left.(*lang.IdentExpr)
		if !ok {
			return nil, fmt.Errorf("where left-hand side must be a field name (e.g. `line` or column name)")
		}
		rhs, _, _, _, _, err := ev.evalExpr(ctx, turn, step, pred.Right)
		if err != nil {
			return nil, err
		}
		switch x := input.(type) {
		case *val.LinesVal:
			var out []string
			for _, l := range x.Lines {
				ok, err := matchPredicate(&val.StringVal{V: l}, pred.Op, rhs)
				if err != nil {
					return nil, err
				}
				if ok {
					out = append(out, l)
				}
			}
			return val.NewLinesFromSlice(out), nil
		case *val.TableVal:
			var rows []map[string]val.Value
			for _, row := range x.Rows {
				lhs := row[fieldIdent.Name]
				if lhs == nil {
					lhs = &val.NoneVal{}
				}
				ok, err := matchPredicate(lhs, pred.Op, rhs)
				if err != nil {
					return nil, err
				}
				if ok {
					rows = append(rows, row)
				}
			}
			return &val.TableVal{Columns: x.Columns, Rows: rows}, nil
		default:
			return nil, fmt.Errorf("where expects Lines or Table, got %s", input.Kind())
		}

	case "select":
		tbl, ok := input.(*val.TableVal)
		if !ok {
			return nil, fmt.Errorf("select expects Table, got %s", input.Kind())
		}
		cols := make([]string, 0, len(st.Args))
		for _, a := range st.Args {
			switch x := a.Value.(type) {
			case *lang.IdentExpr:
				cols = append(cols, x.Name)
			case *lang.StringLit:
				cols = append(cols, x.Value)
			default:
				return nil, fmt.Errorf("select expects column names")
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
		return &val.TableVal{Columns: cols, Rows: rows}, nil

	case "sort":
		desc := false
		col := ""
		for _, a := range st.Args {
			if id, ok := a.Value.(*lang.IdentExpr); ok {
				if id.Name == "desc" {
					desc = true
				} else if col == "" {
					col = id.Name
				}
			} else if s, ok := a.Value.(*lang.StringLit); ok && col == "" {
				col = s.Value
			}
		}
		switch x := input.(type) {
		case *val.LinesVal:
			cp := append([]string(nil), x.Lines...)
			sort.Slice(cp, func(i, j int) bool {
				if desc {
					return cp[i] > cp[j]
				}
				return cp[i] < cp[j]
			})
			return val.NewLinesFromSlice(cp), nil
		case *val.TableVal:
			if col == "" && len(x.Columns) > 0 {
				col = x.Columns[0]
			}
			cp := append([]map[string]val.Value(nil), x.Rows...)
			sort.SliceStable(cp, func(i, j int) bool {
				cmp := compareValues(cp[i][col], cp[j][col])
				if desc {
					return cmp > 0
				}
				return cmp < 0
			})
			return &val.TableVal{Columns: x.Columns, Rows: cp}, nil
		default:
			return nil, fmt.Errorf("sort expects Lines or Table, got %s", input.Kind())
		}

	case "json":
		raw := input.Project()
		jv, err := val.NewJson(raw)
		if err != nil {
			return nil, fmt.Errorf("json parse failed: %v", err)
		}
		return val.FromJSONValue(jv.Parsed), nil

	case "jsonl":
		lines, ok := input.(*val.LinesVal)
		if !ok {
			lines = val.NewLines(string(input.Project()))
		}
		var parsed []any
		for i, l := range lines.Lines {
			trimmed := strings.TrimSpace(l)
			if trimmed == "" {
				continue
			}
			var item any
			if err := json.Unmarshal([]byte(trimmed), &item); err != nil {
				return nil, fmt.Errorf("jsonl parse failed at line %d: %v", i+1, err)
			}
			parsed = append(parsed, item)
		}
		return val.FromJSONValue(parsed), nil

	case "lines":
		return val.NewLines(string(input.Project())), nil

	case "unique":
		lines, ok := input.(*val.LinesVal)
		if !ok {
			return nil, fmt.Errorf("unique expects Lines, got %s", input.Kind())
		}
		seen := make(map[string]struct{}, len(lines.Lines))
		var out []string
		for _, l := range lines.Lines {
			if _, ok := seen[l]; !ok {
				seen[l] = struct{}{}
				out = append(out, l)
			}
		}
		return val.NewLinesFromSlice(out), nil

	case "reverse":
		switch x := input.(type) {
		case *val.LinesVal:
			cp := make([]string, len(x.Lines))
			for i := range x.Lines {
				cp[i] = x.Lines[len(x.Lines)-1-i]
			}
			return val.NewLinesFromSlice(cp), nil
		case *val.TableVal:
			cp := make([]map[string]val.Value, len(x.Rows))
			for i := range x.Rows {
				cp[i] = x.Rows[len(x.Rows)-1-i]
			}
			return &val.TableVal{Columns: x.Columns, Rows: cp}, nil
		default:
			return nil, fmt.Errorf("reverse expects Lines or Table, got %s", input.Kind())
		}

	default:
		return nil, fmt.Errorf("unknown pipeline verb %q", st.Verb)
	}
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
		return val.NewLinesFromSlice(x.Lines[s:e]), nil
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
