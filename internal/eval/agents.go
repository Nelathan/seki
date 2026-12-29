package eval

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Nelathan/seki/internal/preflight"
	"github.com/Nelathan/seki/internal/store"
	"github.com/Nelathan/seki/internal/val"
)

const (
	defaultAgentTimeout = 5 * time.Minute
	maxNarrativeBytes   = preflight.DefaultEmitMaxBytes
)

var placeholderRe = regexp.MustCompile(`\{([a-zA-Z_][a-zA-Z0-9_]*)\}`)

func (ev *Evaluator) childStore(childSessionID string) *store.SessionStore {
	if ev.Sessions != nil {
		return ev.Sessions.GetOrCreateChildStore(childSessionID)
	}
	if ev.localChildren == nil {
		ev.localChildren = make(map[string]*store.SessionStore)
	}
	if st, ok := ev.localChildren[childSessionID]; ok {
		return st
	}
	st := store.NewSessionStore(childSessionID)
	ev.localChildren[childSessionID] = st
	return st
}

func (ev *Evaluator) existingStore(sessionID string) (*store.SessionStore, bool) {
	if ev.Sessions != nil {
		return ev.Sessions.GetExistingStore(sessionID)
	}
	if ev.localChildren == nil {
		return nil, false
	}
	st, ok := ev.localChildren[sessionID]
	return st, ok
}

func (ev *Evaluator) emitSpawn(req store.SpawnRequest) {
	ev.cellSpawns = append(ev.cellSpawns, req)
	if ev.OnSpawn != nil {
		ev.saveStore(ev.Store)
		ev.OnSpawn(req)
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

func (ev *Evaluator) saveStore(st *store.SessionStore) {
	if ev.Sessions != nil {
		_ = ev.Sessions.SaveStore(st)
	}
}

func (ev *Evaluator) parseAgentLimits(fnName string, kw map[string]val.Value) (time.Duration, int64, error) {
	timeout := defaultAgentTimeout
	if tv, ok := kw["timeout"]; ok {
		d, err := parseDurationVal(tv)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid %s timeout %q", fnName, val.ScalarString(tv))
		}
		timeout = d
	}
	var maxTokens int64
	if mv, ok := kw["max_tokens"]; ok {
		iv, ok := mv.(*val.IntVal)
		if !ok || iv.V < 0 {
			return 0, 0, fmt.Errorf("%s max_tokens= must be a non-negative Int", fnName)
		}
		maxTokens = iv.V
	}
	return timeout, maxTokens, nil
}

func (ev *Evaluator) evalFork(pos []val.Value, kw map[string]val.Value) (val.Value, error) {
	if isSub, _, _ := ev.Store.SubAgentInfo(); isSub {
		return nil, fmt.Errorf("nested sub-agents are disabled (trunk -> branch only); call return_parent(...) or bail(...) to report back to trunk")
	}
	var goal string
	if len(pos) >= 1 {
		gs, ok := pos[0].(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("fork(goal, ...) expects goal String, got %s", pos[0].Kind())
		}
		goal = gs.V
	} else if gv, ok := kw["goal"]; ok {
		goal = val.ScalarString(gv)
	}
	if strings.TrimSpace(goal) == "" {
		return nil, fmt.Errorf("fork(goal, ...) requires a non-empty goal string")
	}

	timeout, maxTokens, err := ev.parseAgentLimits("fork", kw)
	if err != nil {
		return nil, err
	}

	// Optional extra inputs= on fork are bound on top of the cloned L2 snapshot.
	var extraInputs *val.RecordVal
	if iv, ok := kw["inputs"]; ok {
		rv, ok := iv.(*val.RecordVal)
		if !ok {
			return nil, fmt.Errorf("fork inputs= must be a Record { k: v }, got %s", iv.Kind())
		}
		extraInputs = rv
	}

	rec, req := ev.Store.RegisterAgent("fork", "fork", "", "", goal, "", "", timeout.Milliseconds(), maxTokens, store.SummarizeInputRecord(extraInputs))
	if ev.currentBindName != "" {
		ev.Store.SetAgentHandleName(rec.ID, ev.currentBindName)
	}
	child := ev.childStore(rec.ChildSession)
	child.SetSubAgentMetadata(ev.Store.ID, rec.ID)
	child.CopyHandlesAndRecipesFrom(ev.Store)
	if extraInputs != nil {
		for _, k := range extraInputs.Order {
			if _, err := child.Bind(k, extraInputs.Fields[k], nil, 0, val.EffectReadonly); err != nil {
				return nil, fmt.Errorf("fork inputs.%s: %w", k, err)
			}
		}
	}
	ev.saveStore(child)
	ev.emitSpawn(req)

	return &val.AgentVal{
		ID:           rec.ID,
		KindName:     rec.Kind,
		ChildSession: rec.ChildSession,
		Goal:         rec.Goal,
		Transcript:   rec.Transcript,
	}, nil
}

func (ev *Evaluator) evalCreature(pos []val.Value, kw map[string]val.Value) (val.Value, error) {
	if isSub, _, _ := ev.Store.SubAgentInfo(); isSub {
		return nil, fmt.Errorf("nested sub-agents are disabled (trunk -> branch only); call return_parent(...) or bail(...) to report back to trunk")
	}
	var goal string
	if len(pos) >= 1 {
		gs, ok := pos[0].(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("creature(goal, ...) expects goal String, got %s", pos[0].Kind())
		}
		goal = gs.V
	} else if gv, ok := kw["goal"]; ok {
		goal = val.ScalarString(gv)
	}
	if strings.TrimSpace(goal) == "" {
		return nil, fmt.Errorf("creature(goal, ...) requires a non-empty goal string")
	}

	var model, prompt string
	if mv, ok := kw["model"]; ok {
		model = val.ScalarString(mv)
	}
	if pv, ok := kw["prompt"]; ok {
		prompt = val.ScalarString(pv)
	}
	var inputs *val.RecordVal
	if iv, ok := kw["inputs"]; ok {
		rv, ok := iv.(*val.RecordVal)
		if !ok {
			return nil, fmt.Errorf("creature inputs= must be a Record { k: v }, got %s", iv.Kind())
		}
		inputs = rv
	}

	timeout, maxTokens, err := ev.parseAgentLimits("creature", kw)
	if err != nil {
		return nil, err
	}

	rec, req := ev.Store.RegisterAgent("creature", "creature", "", "", goal, model, prompt, timeout.Milliseconds(), maxTokens, store.SummarizeInputRecord(inputs))
	if ev.currentBindName != "" {
		ev.Store.SetAgentHandleName(rec.ID, ev.currentBindName)
	}
	child := ev.childStore(rec.ChildSession)
	child.SetSubAgentMetadata(ev.Store.ID, rec.ID)
	if inputs != nil {
		for _, k := range inputs.Order {
			if _, err := child.Bind(k, inputs.Fields[k], nil, 0, val.EffectReadonly); err != nil {
				return nil, fmt.Errorf("creature inputs.%s: %w", k, err)
			}
		}
	}
	ev.saveStore(child)
	ev.emitSpawn(req)

	return &val.AgentVal{
		ID:           rec.ID,
		KindName:     rec.Kind,
		ChildSession: rec.ChildSession,
		Goal:         rec.Goal,
		Model:        rec.Model,
		Transcript:   rec.Transcript,
	}, nil
}

func (ev *Evaluator) evalRecall(pos []val.Value, kw map[string]val.Value) (val.Value, error) {
	if isSub, _, _ := ev.Store.SubAgentInfo(); isSub {
		return nil, fmt.Errorf("nested sub-agents are disabled (trunk -> branch only); call return_parent(...) or bail(...) to report back to trunk")
	}
	if len(pos) < 1 {
		return nil, fmt.Errorf("recall(agent, message, [inputs={...}]) requires an Agent handle or ID and message")
	}
	var prevID string
	switch x := pos[0].(type) {
	case *val.AgentVal:
		prevID = x.ID
	case *val.StringVal:
		prevID = x.V
	default:
		return nil, fmt.Errorf("recall first argument must be an Agent handle or ID String, got %s", pos[0].Kind())
	}

	prev, ok := ev.Store.SnapshotAgent(prevID)
	if !ok {
		return nil, fmt.Errorf("unknown agent %q; inspect bound agents with `l2.handles() | emit`", prevID)
	}
	if !prev.IsTerminal() {
		return nil, fmt.Errorf("agent %q is still running; wait for it to finish before recalling", prevID)
	}

	var msg string
	if len(pos) >= 2 {
		ms, ok := pos[1].(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("recall message must be String, got %s", pos[1].Kind())
		}
		msg = ms.V
	} else if mv, ok := kw["message"]; ok {
		msg = val.ScalarString(mv)
	}
	if strings.TrimSpace(msg) == "" {
		return nil, fmt.Errorf("recall(agent, message, ...) requires a non-empty message string")
	}

	model := prev.Model
	if mv, ok := kw["model"]; ok {
		model = val.ScalarString(mv)
	}
	var inputs *val.RecordVal
	if iv, ok := kw["inputs"]; ok {
		rv, ok := iv.(*val.RecordVal)
		if !ok {
			return nil, fmt.Errorf("recall inputs= must be a Record { k: v }, got %s", iv.Kind())
		}
		inputs = rv
	}

	timeout, maxTokens, err := ev.parseAgentLimits("recall", kw)
	if err != nil {
		return nil, err
	}

	// Recall spawns a fresh immutable child ID/session with full L1 transcript +
	// L2 handle continuity cloned from prev so prev stays frozen forever.
	originKind := prev.OriginKind
	if originKind == "" {
		originKind = prev.Kind
	}
	rec, req := ev.Store.RegisterAgent("recall", originKind, prev.ID, prev.Transcript, msg, model, prev.Prompt, timeout.Milliseconds(), maxTokens, store.SummarizeInputRecord(inputs))
	if ev.currentBindName != "" {
		ev.Store.SetAgentHandleName(rec.ID, ev.currentBindName)
	}
	child := ev.childStore(rec.ChildSession)
	child.SetSubAgentMetadata(ev.Store.ID, rec.ID)
	if prevStore, ok := ev.existingStore(prev.ChildSession); ok {
		child.CopyHandlesAndRecipesFrom(prevStore)
	} else if prev.Salvage != nil {
		for _, k := range prev.Salvage.Order {
			_, _ = child.Bind(k, prev.Salvage.Fields[k], nil, 0, val.EffectReadonly)
		}
	}
	if inputs != nil {
		for _, k := range inputs.Order {
			if _, err := child.Bind(k, inputs.Fields[k], nil, 0, val.EffectReadonly); err != nil {
				return nil, fmt.Errorf("recall inputs.%s already exists in %s's L2; choose a new handle name (e.g. %s_2)", k, prev.ID, k)
			}
		}
	}
	ev.saveStore(child)
	ev.emitSpawn(req)

	return &val.AgentVal{
		ID:           rec.ID,
		KindName:     rec.Kind,
		ChildSession: rec.ChildSession,
		Goal:         rec.Goal,
		Model:        rec.Model,
		ParentAgent:  rec.ParentAgent,
		Transcript:   rec.Transcript,
	}, nil
}

func (ev *Evaluator) evalBail(pos []val.Value, kw map[string]val.Value) (val.Value, error) {
	// bail(reason, export={...}) is sugar for return_parent(narrative=reason, export=export, status="bailed").
	kwCopy := make(map[string]val.Value, len(kw))
	for k, v := range kw {
		if k == "reason" {
			kwCopy["narrative"] = v
		} else {
			kwCopy[k] = v
		}
	}
	return ev.evalReturnParent(pos, kwCopy, "bailed")
}

func (ev *Evaluator) evalReturnParent(pos []val.Value, kw map[string]val.Value, forcedStatus string) (val.Value, error) {
	if isSub, _, _ := ev.Store.SubAgentInfo(); !isSub {
		return nil, fmt.Errorf("return_parent/bail can only be called inside a sub-agent")
	}

	var narrative string
	if len(pos) >= 1 {
		ns, ok := pos[0].(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("return_parent narrative must be String, got %s", pos[0].Kind())
		}
		narrative = ns.V
	} else if nv, ok := kw["narrative"]; ok {
		ns, ok := nv.(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("return_parent narrative= must be String, got %s", nv.Kind())
		}
		narrative = ns.V
	}
	if strings.TrimSpace(narrative) == "" {
		return nil, fmt.Errorf("return_parent/bail requires a non-empty narrative string")
	}
	if len(narrative) > maxNarrativeBytes {
		return nil, fmt.Errorf("narrative is %d B (cap %d B); keep narrative concise and pass bulky handles in export={...}", len(narrative), maxNarrativeBytes)
	}

	status := "completed"
	if forcedStatus != "" {
		status = forcedStatus
	} else if sv, ok := kw["status"]; ok {
		s := val.ScalarString(sv)
		switch s {
		case "completed", "ok":
			status = "completed"
		case "bailed", "blocked", "needs_input":
			status = s
		default:
			return nil, fmt.Errorf("invalid return_parent status=%q; use \"completed\", \"bailed\", \"blocked\", or \"needs_input\"", s)
		}
	}

	var exportRec *val.RecordVal
	if evVal, ok := kw["export"]; ok {
		if _, isNull := evVal.(*val.NullVal); !isNull {
			rv, ok := evVal.(*val.RecordVal)
			if !ok {
				return nil, fmt.Errorf("return_parent export= must be a Record { name: handle }, got %s", evVal.Kind())
			}
			exportRec = rv
		}
	}
	if exportRec == nil {
		exportRec = val.NewRecord(nil, nil)
	}

	var rendered string
	if tv, ok := kw["template"]; ok {
		if _, isNull := tv.(*val.NullVal); !isNull {
			ts, ok := tv.(*val.StringVal)
			if !ok {
				return nil, fmt.Errorf("return_parent template= must be String or null, got %s", tv.Kind())
			}
			var bindRec *val.RecordVal
			if bv, ok := kw["bind"]; ok {
				rv, ok := bv.(*val.RecordVal)
				if !ok {
					return nil, fmt.Errorf("return_parent bind= must be a Record, got %s", bv.Kind())
				}
				bindRec = rv
			}
			out, err := renderTemplate(ts.V, bindRec)
			if err != nil {
				return nil, err
			}
			rendered = out
		}
	}

	ev.Store.SetReturn(&store.ReturnPayload{
		Status:    status,
		Narrative: narrative,
		Rendered:  rendered,
		Export:    exportRec,
		At:        time.Now().UTC(),
	})
	ev.cellReturned = true
	ev.cellReturnStatus = status

	return val.NewRecord(
		[]string{"status", "narrative", "export_count"},
		map[string]val.Value{
			"status":       &val.StringVal{V: status},
			"narrative":    &val.StringVal{V: narrative},
			"export_count": &val.IntVal{V: int64(len(exportRec.Order))},
		},
	), nil
}

func (ev *Evaluator) evalPreview(pos []val.Value, kw map[string]val.Value) (val.Value, error) {
	var tmpl string
	var bindRec *val.RecordVal

	if len(pos) >= 1 {
		ts, ok := pos[0].(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("preview(template, bind={...}) expects template String, got %s", pos[0].Kind())
		}
		tmpl = ts.V
	} else if tv, ok := kw["template"]; ok {
		ts, ok := tv.(*val.StringVal)
		if !ok {
			return nil, fmt.Errorf("preview template= must be String, got %s", tv.Kind())
		}
		tmpl = ts.V
	} else {
		return nil, fmt.Errorf("preview(template, bind={...}) requires a template string")
	}

	if len(pos) >= 2 {
		rv, ok := pos[1].(*val.RecordVal)
		if !ok {
			return nil, fmt.Errorf("preview bind must be Record, got %s", pos[1].Kind())
		}
		bindRec = rv
	} else if bv, ok := kw["bind"]; ok {
		rv, ok := bv.(*val.RecordVal)
		if !ok {
			return nil, fmt.Errorf("preview bind= must be Record, got %s", bv.Kind())
		}
		bindRec = rv
	}

	out, err := renderTemplate(tmpl, bindRec)
	if err != nil {
		return nil, err
	}
	return &val.StringVal{V: out}, nil
}

// renderTemplate interpolates `{key}` placeholders from bind strictly (zero
// hallucination: missing placeholders and unused bind keys fail preflight).
func renderTemplate(tmpl string, bind *val.RecordVal) (string, error) {
	matches := placeholderRe.FindAllStringSubmatch(tmpl, -1)
	used := make(map[string]bool, len(matches))
	var missing []string
	missingSeen := make(map[string]bool)

	for _, m := range matches {
		key := m[1]
		used[key] = true
		if bind == nil {
			if !missingSeen[key] {
				missingSeen[key] = true
				missing = append(missing, key)
			}
			continue
		}
		if _, ok := bind.Fields[key]; !ok {
			if !missingSeen[key] {
				missingSeen[key] = true
				missing = append(missing, key)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", fmt.Errorf("template placeholder(s) missing in bind: %s", strings.Join(missing, ", "))
	}

	if bind != nil {
		var unused []string
		for _, k := range bind.Order {
			if !used[k] {
				unused = append(unused, k)
			}
		}
		if len(unused) > 0 {
			sort.Strings(unused)
			return "", fmt.Errorf("unused bind key(s) not referenced in template: %s", strings.Join(unused, ", "))
		}
	}

	rendered := placeholderRe.ReplaceAllStringFunc(tmpl, func(tok string) string {
		key := tok[1 : len(tok)-1]
		v := bind.Fields[key]
		switch x := v.(type) {
		case *val.StringVal:
			return x.V
		case *val.IntVal, *val.FloatVal, *val.BoolVal, *val.DurationVal, *val.NullVal:
			return val.ScalarString(x)
		default:
			return string(v.Project())
		}
	})
	if len(rendered) > maxNarrativeBytes {
		return "", fmt.Errorf("rendered template is %d B (cap %d B); pass bulky handles in export={...} instead", len(rendered), maxNarrativeBytes)
	}
	return rendered, nil
}

func (ev *Evaluator) evalAgentField(av *val.AgentVal, field string) (val.Value, error) {
	switch field {
	case "id":
		return &val.StringVal{V: av.ID}, nil
	case "kind":
		return &val.StringVal{V: av.KindName}, nil
	case "transcript":
		if rec, ok := ev.Store.SnapshotAgent(av.ID); ok && rec.Transcript != "" {
			return &val.StringVal{V: rec.Transcript}, nil
		}
		return &val.StringVal{V: av.Transcript}, nil
	}

	rec, ok := ev.Store.SnapshotAgent(av.ID)
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", av.ID)
	}
	if !rec.IsTerminal() {
		return nil, fmt.Errorf("agent %s is still running; wait for its return message or call %s.wait()", av.ID, av.ID)
	}
	switch field {
	case "export":
		if rec.Export == nil {
			return val.NewRecord(nil, nil), nil
		}
		return rec.Export, nil
	case "salvage":
		if rec.Salvage == nil {
			return val.NewRecord(nil, nil), nil
		}
		return rec.Salvage, nil
	case "narrative":
		return &val.StringVal{V: rec.Narrative}, nil
	case "rendered":
		return &val.StringVal{V: rec.Rendered}, nil
	case "effects":
		return store.AgentEffectsTable(rec.EffectsCommitted), nil
	default:
		return nil, fmt.Errorf("unknown Agent field %q; valid fields: id, kind, export, salvage, narrative, rendered, transcript, effects", field)
	}
}

func agentStatusRecord(rec store.AgentRecord, timedOut bool) *val.RecordVal {
	exp := rec.Export
	if exp == nil {
		exp = val.NewRecord(nil, nil)
	}
	salv := rec.Salvage
	if salv == nil {
		salv = val.NewRecord(nil, nil)
	}
	return val.NewRecord(
		[]string{"id", "kind", "status", "narrative", "export", "salvage", "effects", "transcript", "tokens", "duration", "timed_out"},
		map[string]val.Value{
			"id":         &val.StringVal{V: rec.ID},
			"kind":       &val.StringVal{V: rec.Kind},
			"status":     &val.StringVal{V: rec.Status},
			"narrative":  &val.StringVal{V: rec.Narrative},
			"export":     exp,
			"salvage":    salv,
			"effects":    store.AgentEffectsTable(rec.EffectsCommitted),
			"transcript": &val.StringVal{V: rec.Transcript},
			"tokens":     &val.IntVal{V: rec.Tokens},
			"duration":   &val.StringVal{V: val.FormatDuration(rec.Duration())},
			"timed_out":  &val.BoolVal{V: timedOut},
		},
	)
}

func (ev *Evaluator) evalAgentMethod(ctx context.Context, av *val.AgentVal, method string, pos []val.Value, kw map[string]val.Value, effs []store.EffectEntry) (val.Value, *val.ExitVal, val.EffectClass, []EmitOutput, []store.EffectEntry, error) {
	switch method {
	case "status":
		rec, ok := ev.Store.SnapshotAgent(av.ID)
		if !ok {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown agent %q", av.ID)
		}
		out := val.NewRecord(
			[]string{"id", "kind", "status", "narrative", "transcript", "tokens", "duration"},
			map[string]val.Value{
				"id":         &val.StringVal{V: rec.ID},
				"kind":       &val.StringVal{V: rec.Kind},
				"status":     &val.StringVal{V: rec.Status},
				"narrative":  &val.StringVal{V: rec.Narrative},
				"transcript": &val.StringVal{V: rec.Transcript},
				"tokens":     &val.IntVal{V: rec.Tokens},
				"duration":   &val.StringVal{V: val.FormatDuration(rec.Duration())},
			},
		)
		return out, nil, val.EffectReadonly, nil, effs, nil

	case "wait":
		timeout := defaultAgentTimeout
		if len(pos) >= 1 {
			d, err := parseDurationVal(pos[0])
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait timeout %q", val.ScalarString(pos[0]))
			}
			timeout = d
		} else if tv, ok := kw["timeout"]; ok {
			d, err := parseDurationVal(tv)
			if err != nil {
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("invalid wait timeout %q", val.ScalarString(tv))
			}
			timeout = d
		}
		recPtr, ok := ev.Store.GetAgent(av.ID)
		if !ok {
			return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown agent %q", av.ID)
		}
		ev.Store.AddAgentWaiter(av.ID)
		defer ev.Store.RemoveAgentWaiter(av.ID)
		doneCh := recPtr.DoneChan()
		timedOut := false
		if doneCh != nil {
			var timerCh <-chan time.Time
			if timeout > 0 {
				t := time.NewTimer(timeout)
				defer t.Stop()
				timerCh = t.C
			}
			select {
			case <-doneCh:
			case <-timerCh:
				timedOut = true
			case <-ctx.Done():
				return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("interrupted while waiting for agent %s", av.ID)
			}
		}
		if !timedOut {
			ev.Store.MarkAgentNotified(av.ID)
		}
		snap, _ := ev.Store.SnapshotAgent(av.ID)
		return agentStatusRecord(snap, timedOut), nil, val.EffectReadonly, nil, effs, nil

	default:
		return nil, nil, val.EffectReadonly, nil, effs, fmt.Errorf("unknown Agent method %q; valid methods: status, wait", method)
	}
}

func isAgentWaitArgs(pos []val.Value) bool {
	if len(pos) == 0 {
		return false
	}
	if _, ok := pos[0].(*val.AgentVal); ok {
		return true
	}
	if lv, ok := pos[0].(*val.ListVal); ok && len(lv.Items) > 0 {
		_, isAgent := lv.Items[0].(*val.AgentVal)
		return isAgent
	}
	return false
}

func extractAgentIDs(fnName string, pos []val.Value) ([]string, error) {
	if len(pos) == 0 {
		return nil, fmt.Errorf("%s() requires a List of Agent handles (or variadic Agent arguments)", fnName)
	}
	var items []val.Value
	if len(pos) == 1 {
		if lv, ok := pos[0].(*val.ListVal); ok {
			items = lv.Items
		} else {
			items = pos
		}
	} else {
		items = pos
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s() received an empty agent list", fnName)
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		av, ok := it.(*val.AgentVal)
		if !ok {
			return nil, fmt.Errorf("%s() expects Agent handles, got %s", fnName, it.Kind())
		}
		ids = append(ids, av.ID)
	}
	return ids, nil
}

func (ev *Evaluator) waitAgentsAll(ctx context.Context, ids []string, timeout time.Duration) (*val.TableVal, error) {
	chans := make([]<-chan struct{}, 0, len(ids))
	for _, id := range ids {
		rec, ok := ev.Store.GetAgent(id)
		if !ok {
			return nil, fmt.Errorf("unknown agent %q", id)
		}
		ev.Store.AddAgentWaiter(id)
		defer ev.Store.RemoveAgentWaiter(id)
		if ch := rec.DoneChan(); ch != nil {
			chans = append(chans, ch)
		}
	}

	allDone := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		wg.Add(len(chans))
		for _, ch := range chans {
			ch := ch
			go func() {
				defer wg.Done()
				<-ch
			}()
		}
		wg.Wait()
		close(allDone)
	}()

	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}
	select {
	case <-allDone:
	case <-timerCh:
	case <-ctx.Done():
		return nil, fmt.Errorf("interrupted while waiting for %d agent(s)", len(ids))
	}

	cols := []string{"id", "kind", "status", "narrative", "tokens", "duration"}
	rows := make([]map[string]val.Value, 0, len(ids))
	for _, id := range ids {
		snap, ok := ev.Store.SnapshotAgent(id)
		if !ok {
			continue
		}
		if snap.IsTerminal() {
			ev.Store.MarkAgentNotified(snap.ID)
		}
		narr := truncateRunes(snap.Narrative, 120)
		rows = append(rows, map[string]val.Value{
			"id":        &val.StringVal{V: snap.ID},
			"kind":      &val.StringVal{V: snap.Kind},
			"status":    &val.StringVal{V: snap.Status},
			"narrative": &val.StringVal{V: narr},
			"tokens":    &val.IntVal{V: snap.Tokens},
			"duration":  &val.StringVal{V: val.FormatDuration(snap.Duration())},
		})
	}
	return &val.TableVal{Columns: cols, Rows: rows}, nil
}

func (ev *Evaluator) waitAgentsAny(ctx context.Context, ids []string, timeout time.Duration) (*val.RecordVal, error) {
	winCh := make(chan string, len(ids))
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, id := range ids {
		rec, ok := ev.Store.GetAgent(id)
		if !ok {
			return nil, fmt.Errorf("unknown agent %q", id)
		}
		ch := rec.DoneChan()
		if ch == nil {
			select {
			case winCh <- id:
			default:
			}
			continue
		}
		id := id
		go func() {
			select {
			case <-ch:
				select {
				case winCh <- id:
				default:
				}
			case <-raceCtx.Done():
			}
		}()
	}

	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}

	select {
	case winID := <-winCh:
		cancel()
		ev.Store.MarkAgentNotified(winID)
		snap, _ := ev.Store.SnapshotAgent(winID)
		return agentStatusRecord(snap, false), nil
	case <-timerCh:
		cancel()
		return val.NewRecord(
			[]string{"id", "status", "timed_out", "duration"},
			map[string]val.Value{
				"id":        &val.StringVal{V: ""},
				"status":    &val.StringVal{V: "running"},
				"timed_out": &val.BoolVal{V: true},
				"duration":  &val.StringVal{V: val.FormatDuration(timeout)},
			},
		), nil
	case <-ctx.Done():
		cancel()
		return nil, fmt.Errorf("interrupted while waiting on %d agent(s)", len(ids))
	}
}
