package preflight

import (
	"fmt"
	"strings"
	"time"

	"github.com/Nelathan/seki/internal/lang"
	"github.com/Nelathan/seki/internal/val"
)

const DefaultEmitMaxBytes = 4096
const HardEmitMaxBytes = 65536

// Diagnostic is a single-fix preflight error tied to a 1-based statement step.
type Diagnostic struct {
	Step    int
	Span    lang.Span
	Message string
}

func (d *Diagnostic) Error() string {
	return fmt.Sprintf("preflight step %d (%s): %s", d.Step, d.Span, d.Message)
}

var builtinFuncs = map[string]val.Kind{
	"ssh":           val.KindTarget,
	"fail":          val.KindNull,
	"compact":       val.KindRecord,
	"wait_all":      val.KindTable,
	"wait_any":      val.KindRecord,
	"merge":         val.KindLines,
	"fork":          val.KindAgent,
	"creature":      val.KindAgent,
	"recall":        val.KindAgent,
	"return_parent": val.KindRecord,
	"bail":          val.KindRecord,
	"preview":       val.KindString,
	"json":          val.KindJson,
	"jsonl":         val.KindTable,
	"csv":           val.KindTable,
	"tsv":           val.KindTable,
}

var decoderFuncs = map[string]bool{
	"json":  true,
	"jsonl": true,
	"csv":   true,
	"tsv":   true,
}

var reservedRoots = map[string]bool{
	"local": true,
	"l2":    true,
	"l3":    true,
}

var l2Methods = map[string]val.Kind{
	"handles": val.KindTable,
	"effects": val.KindTable,
}

var targetMethods = map[string]val.Kind{
	"cd":     val.KindTarget,
	"ct":     val.KindTarget,
	"docker": val.KindTarget,
	"sh":     val.KindLines,
	"bash":   val.KindLines,
	"zsh":    val.KindLines,
	"run":    val.KindRunningHandle,
	"read":   val.KindLines,
	"write":  val.KindExit,
	"edit":   val.KindLines,
	"ls":     val.KindTable,
	"glob":   val.KindTable,
	"grep":   val.KindTable,
	"tools":  val.KindTable,
}

var shellTargetMethods = map[string]bool{
	"sh":   true,
	"bash": true,
	"zsh":  true,
}

var jobMethods = map[string]val.Kind{
	"status":   val.KindRecord,
	"tail":     val.KindLines,
	"wait":     val.KindExit,
	"wait_for": val.KindRecord,
	"inspect":  val.KindRecord,
	"kill":     val.KindExit,
}

var agentMethods = map[string]val.Kind{
	"status": val.KindRecord,
	"wait":   val.KindRecord,
}

var agentFields = map[string]val.Kind{
	"id":         val.KindString,
	"kind":       val.KindString,
	"export":     val.KindRecord,
	"salvage":    val.KindRecord,
	"narrative":  val.KindString,
	"rendered":   val.KindString,
	"transcript": val.KindString,
	"effects":    val.KindTable,
}

var l3Methods = map[string]val.Kind{
	"zoom":      val.KindTable,
	"search":    val.KindTable,
	"summaries": val.KindTable,
}

var validPipeVerbs = map[string]bool{
	"where":    true,
	"map":      true,
	"each":     true,
	"select":   true,
	"tail":     true,
	"head":     true,
	"slice":    true,
	"nl":       true,
	"count":    true,
	"count_by": true,
	"grep":     true,
	"sort":     true,
	"lines":    true,
	"unique":   true,
	"reverse":  true,
	"emit":     true,
	"peek":     true,
}

var targetMethodHints = map[string]string{
	"exec":    "sh(...), bash(...), or zsh(...)",
	"search":  "grep",
	"rg":      "grep",
	"replace": "edit",
	"patch":   "edit",
	"find":    "glob",
	"cat":     "read",
	"dir":     "ls",
	"append":  "read + edit/write, or local.sh(\"printf ... >> path\")",
	"exists":  "local.glob(path) or @ro local.sh(\"test -e path\")",
	"rm":      "local.sh(\"rm ...\")",
	"mkdir":   "local.sh(\"mkdir -p ...\")",
}

var pipeVerbHints = map[string]string{
	"filter":    "where",
	"foreach":   "each",
	"transform": "map",
	"limit":     "head",
	"take":      "head",
	"len":       "count",
	"wc":        "count",
	"group_by":  "count_by",
	"uniq":      "unique",
	"sed":       "slice",
	"lines_of":  "lines",
	"print":     "emit",
	"show":      "emit",
	"cat":       "emit",
}

var builtinHints = map[string]string{
	"print":    "expr | emit",
	"show":     "expr | emit",
	"emit":     "expr | emit",
	"peek":     "expr | peek 5",
	"len":      "x | count",
	"str":      "x | emit (or x[0] for a line; pass Lines directly to local.write)",
	"handles":  "l2.handles()",
	"effects":  "l2.effects()",
	"bash":     "local.bash(...)",
	"sh":       "local.sh(...)",
	"zsh":      "local.zsh(...)",
	"cmd":      "local.bash(...) or local.sh(...)",
	"race":     "wait_any",
	"join":     "wait_all",
	"spawn":    "creature(...) or fork(...)",
	"subagent": "creature(...) or fork(...)",
	"return":   "return_parent(...)",
}

var bareIdentHints = map[string]string{
	"ls":   "local.ls() or @ro local.sh(\"ls\")",
	"pwd":  "@ro local.sh(\"pwd\")",
	"cat":  "local.read(\"path\")",
	"grep": "local.grep(\"pattern\") or expr | grep \"pattern\"",
	"find": "local.glob(\"**/*\")",
}

// Check runs sub-second static validation over a parsed cell against the
// current immutable L2 handle table and named recipes before any statement executes.
func Check(cell *lang.Cell, existingHandles map[string]val.HandleMeta, existingRecipes map[string]int) error {
	return CheckWithOptions(cell, existingHandles, existingRecipes, nil)
}

// CheckWithOptions runs static preflight validation and, when localShells is
// non-nil, verifies that explicit local shell calls (`local.sh`/`local.bash`/
// `local.zsh` and `local.run(..., shell=...)`) reference an installed shell.
func CheckWithOptions(cell *lang.Cell, existingHandles map[string]val.HandleMeta, existingRecipes map[string]int, localShells []string) error {
	var localShellSet map[string]bool
	if localShells != nil {
		localShellSet = make(map[string]bool, len(localShells))
		for _, sh := range localShells {
			localShellSet[sh] = true
		}
	}
	scope := make(map[string]val.HandleMeta, len(existingHandles)+len(cell.Stmts))
	for k, v := range existingHandles {
		scope[k] = v
	}
	recipes := make(map[string]int, len(existingRecipes))
	for k, v := range existingRecipes {
		recipes[k] = v
	}

	for idx, stmt := range cell.Stmts {
		step := idx + 1
		switch s := stmt.(type) {
		case *lang.FnStmt:
			if _, exists := scope[s.Name]; exists {
				return &Diagnostic{
					Step:    step,
					Span:    s.Span,
					Message: fmt.Sprintf("name %q is already bound as an L2 handle; choose a different recipe name", s.Name),
				}
			}
			if _, exists := recipes[s.Name]; exists {
				return &Diagnostic{
					Step:    step,
					Span:    s.Span,
					Message: fmt.Sprintf("recipe %q is immutable and already defined; choose a new name (e.g. %s_2)", s.Name, s.Name),
				}
			}
			if _, isBuiltin := builtinFuncs[s.Name]; isBuiltin || reservedRoots[s.Name] {
				return &Diagnostic{
					Step:    step,
					Span:    s.Span,
					Message: fmt.Sprintf("cannot define recipe with reserved name %q; choose a different name", s.Name),
				}
			}
			// Check recipe body in a child scope containing parameters + current L2 handles.
			fnScope := make(map[string]val.HandleMeta, len(scope)+len(s.Params)+len(s.Body))
			for k, v := range scope {
				fnScope[k] = v
			}
			localNames := make(map[string]bool, len(s.Params))
			for _, p := range s.Params {
				fnScope[p] = val.HandleMeta{}
				localNames[p] = true
			}
			// Register arity before checking body so self-recursive calls validate cleanly.
			recipes[s.Name] = len(s.Params)
			for _, bs := range s.Body {
				switch b := bs.(type) {
				case *lang.AssignStmt:
					if localNames[b.Name] {
						return &Diagnostic{
							Step:    step,
							Span:    b.Span,
							Message: fmt.Sprintf("local %q in fn %s is immutable and already bound; bind a new name", b.Name, s.Name),
						}
					}
					if _, isBuiltin := builtinFuncs[b.Name]; isBuiltin || reservedRoots[b.Name] {
						return &Diagnostic{
							Step:    step,
							Span:    b.Span,
							Message: fmt.Sprintf("cannot bind reserved name %q inside fn %s", b.Name, s.Name),
						}
					}
					k, err := checkExpr(step, b.Expr, fnScope, recipes, false)
					if err != nil {
						return err
					}
					fnScope[b.Name] = val.HandleMeta{Kind: k}
					localNames[b.Name] = true
				case *lang.ExprStmt:
					if _, err := checkExpr(step, b.Expr, fnScope, recipes, false); err != nil {
						return err
					}
				}
			}
		case *lang.AssignStmt:
			if _, exists := scope[s.Name]; exists {
				return &Diagnostic{
					Step:    step,
					Span:    s.Span,
					Message: fmt.Sprintf("handle %q is immutable and already bound; bind a new name (e.g. %s_2)", s.Name, s.Name),
				}
			}
			if _, exists := recipes[s.Name]; exists {
				return &Diagnostic{
					Step:    step,
					Span:    s.Span,
					Message: fmt.Sprintf("name %q is already defined as a recipe; choose a different handle name", s.Name),
				}
			}
			if _, isBuiltin := builtinFuncs[s.Name]; isBuiltin || reservedRoots[s.Name] {
				return &Diagnostic{
					Step:    step,
					Span:    s.Span,
					Message: fmt.Sprintf("cannot bind reserved name %q; choose a different handle name", s.Name),
				}
			}
			kind, err := checkExpr(step, s.Expr, scope, recipes, false)
			if err != nil {
				return err
			}
			scope[s.Name] = val.HandleMeta{Kind: kind}
		case *lang.ExprStmt:
			if _, err := checkExpr(step, s.Expr, scope, recipes, false); err != nil {
				return err
			}
		}
		if localShellSet != nil {
			if err := checkLocalShellStmt(step, stmt, localShellSet, localShells); err != nil {
				return err
			}
		}
	}
	return nil
}

func isLocalTargetExpr(expr lang.Expr) bool {
	switch e := expr.(type) {
	case *lang.IdentExpr:
		return e.Name == "local"
	case *lang.CallExpr:
		if fe, ok := e.Callee.(*lang.FieldExpr); ok && fe.Field == "cd" {
			return isLocalTargetExpr(fe.Object)
		}
	}
	return false
}

func checkLocalShellStmt(step int, stmt lang.Stmt, localShellSet map[string]bool, localShells []string) error {
	avail := "(none)"
	if len(localShells) > 0 {
		avail = strings.Join(localShells, ", ")
	}
	var walk func(expr lang.Expr) error
	walk = func(expr lang.Expr) error {
		if expr == nil {
			return nil
		}
		switch e := expr.(type) {
		case *lang.CallExpr:
			if fe, ok := e.Callee.(*lang.FieldExpr); ok && isLocalTargetExpr(fe.Object) {
				if shellTargetMethods[fe.Field] && !localShellSet[fe.Field] {
					return &Diagnostic{
						Step:    step,
						Span:    e.Span,
						Message: fmt.Sprintf("shell %q is not installed on local; available shells: %s", fe.Field, avail),
					}
				}
				if fe.Field == "run" {
					for _, a := range e.Args {
						if a.Name == "shell" {
							if lit, ok := a.Value.(*lang.StringLit); ok && shellTargetMethods[lit.Value] && !localShellSet[lit.Value] {
								return &Diagnostic{
									Step:    step,
									Span:    a.Span,
									Message: fmt.Sprintf("shell %q is not installed on local; available shells: %s", lit.Value, avail),
								}
							}
						}
					}
				}
			}
			if err := walk(e.Callee); err != nil {
				return err
			}
			for _, a := range e.Args {
				if err := walk(a.Value); err != nil {
					return err
				}
			}
		case *lang.FieldExpr:
			return walk(e.Object)
		case *lang.IndexExpr:
			if err := walk(e.Object); err != nil {
				return err
			}
			return walk(e.Index)
		case *lang.SliceExpr:
			if err := walk(e.Object); err != nil {
				return err
			}
			if err := walk(e.Start); err != nil {
				return err
			}
			return walk(e.End)
		case *lang.BinaryExpr:
			if err := walk(e.Left); err != nil {
				return err
			}
			return walk(e.Right)
		case *lang.UnaryExpr:
			return walk(e.Expr)
		case *lang.EffectExpr:
			return walk(e.Expr)
		case *lang.FallbackExpr:
			if err := walk(e.Left); err != nil {
				return err
			}
			return walk(e.Right)
		case *lang.LambdaExpr:
			return walk(e.Body)
		case *lang.ListLit:
			for _, it := range e.Items {
				if err := walk(it); err != nil {
					return err
				}
			}
		case *lang.RecordLit:
			for _, ent := range e.Entries {
				if err := walk(ent.Value); err != nil {
					return err
				}
			}
		case *lang.PipeExpr:
			if err := walk(e.Input); err != nil {
				return err
			}
			for _, st := range e.Stages {
				for _, a := range st.Args {
					if err := walk(a.Value); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	switch s := stmt.(type) {
	case *lang.AssignStmt:
		return walk(s.Expr)
	case *lang.ExprStmt:
		return walk(s.Expr)
	case *lang.FnStmt:
		for _, bs := range s.Body {
			if err := checkLocalShellStmt(step, bs, localShellSet, localShells); err != nil {
				return err
			}
		}
	}
	return nil
}

// DetectIrreversible inspects a parsed cell (and transitively any called named
// L2 recipes) for `@irreversible` annotations or `.kill(...)` calls. Operating
// on the AST avoids regex pitfalls with `#` inside strings or hidden recipe calls.
func DetectIrreversible(cell *lang.Cell, recipeBodies map[string][]lang.Stmt) []string {
	var reasons []string
	seen := make(map[string]bool)
	var walkStmts func(stmts []lang.Stmt, visiting map[string]bool)
	var walkExpr func(expr lang.Expr, visiting map[string]bool)

	add := func(r string) {
		if !seen[r] {
			seen[r] = true
			reasons = append(reasons, r)
		}
	}

	walkExpr = func(expr lang.Expr, visiting map[string]bool) {
		if expr == nil {
			return
		}
		switch e := expr.(type) {
		case *lang.EffectExpr:
			if e.Effect == "@irreversible" {
				add("@irreversible")
			}
			walkExpr(e.Expr, visiting)
		case *lang.CallExpr:
			if fe, ok := e.Callee.(*lang.FieldExpr); ok && fe.Field == "kill" {
				add(".kill()")
			}
			if id, ok := e.Callee.(*lang.IdentExpr); ok {
				if body, exists := recipeBodies[id.Name]; exists && !visiting[id.Name] {
					visiting[id.Name] = true
					walkStmts(body, visiting)
					delete(visiting, id.Name)
				}
			}
			walkExpr(e.Callee, visiting)
			for _, a := range e.Args {
				walkExpr(a.Value, visiting)
			}
		case *lang.FieldExpr:
			walkExpr(e.Object, visiting)
		case *lang.IndexExpr:
			walkExpr(e.Object, visiting)
			walkExpr(e.Index, visiting)
		case *lang.SliceExpr:
			walkExpr(e.Object, visiting)
			walkExpr(e.Start, visiting)
			walkExpr(e.End, visiting)
		case *lang.BinaryExpr:
			walkExpr(e.Left, visiting)
			walkExpr(e.Right, visiting)
		case *lang.UnaryExpr:
			walkExpr(e.Expr, visiting)
		case *lang.FallbackExpr:
			walkExpr(e.Left, visiting)
			walkExpr(e.Right, visiting)
		case *lang.LambdaExpr:
			walkExpr(e.Body, visiting)
		case *lang.ListLit:
			for _, it := range e.Items {
				walkExpr(it, visiting)
			}
		case *lang.RecordLit:
			for _, ent := range e.Entries {
				walkExpr(ent.Value, visiting)
			}
		case *lang.PipeExpr:
			walkExpr(e.Input, visiting)
			for _, st := range e.Stages {
				for _, a := range st.Args {
					if (st.Verb == "map" || st.Verb == "each") && a.Name == "" {
						if id, ok := a.Value.(*lang.IdentExpr); ok {
							if body, exists := recipeBodies[id.Name]; exists && !visiting[id.Name] {
								visiting[id.Name] = true
								walkStmts(body, visiting)
								delete(visiting, id.Name)
							}
						}
					}
					walkExpr(a.Value, visiting)
				}
			}
		}
	}

	walkStmts = func(stmts []lang.Stmt, visiting map[string]bool) {
		for _, s := range stmts {
			switch st := s.(type) {
			case *lang.AssignStmt:
				walkExpr(st.Expr, visiting)
			case *lang.ExprStmt:
				walkExpr(st.Expr, visiting)
			case *lang.FnStmt:
				// Defining a recipe does not execute it yet; only calls do.
			}
		}
	}

	// Include recipes defined earlier in the same cell so `fn f() { ... }; f()` is caught.
	allRecipes := make(map[string][]lang.Stmt, len(recipeBodies))
	for k, v := range recipeBodies {
		allRecipes[k] = v
	}
	for _, s := range cell.Stmts {
		if fn, ok := s.(*lang.FnStmt); ok {
			allRecipes[fn.Name] = fn.Body
		}
	}
	recipeBodies = allRecipes
	walkStmts(cell.Stmts, map[string]bool{})
	return reasons
}

func checkExpr(step int, expr lang.Expr, scope map[string]val.HandleMeta, recipes map[string]int, inWherePredicate bool) (val.Kind, error) {
	switch e := expr.(type) {
	case *lang.StringLit:
		return val.KindString, nil
	case *lang.IntLit:
		return val.KindInt, nil
	case *lang.FloatLit:
		return val.KindFloat, nil
	case *lang.BoolLit:
		return val.KindBool, nil
	case *lang.NullLit:
		return val.KindNull, nil
	case *lang.DurationLit:
		return val.KindDuration, nil
	case *lang.ListLit:
		for _, it := range e.Items {
			if _, err := checkExpr(step, it, scope, recipes, false); err != nil {
				return "", err
			}
		}
		return val.KindList, nil
	case *lang.RecordLit:
		for _, ent := range e.Entries {
			if _, err := checkExpr(step, ent.Value, scope, recipes, false); err != nil {
				return "", err
			}
		}
		return val.KindRecord, nil
	case *lang.IdentExpr:
		if e.Name == "local" {
			return val.KindTarget, nil
		}
		if e.Name == "l2" || e.Name == "l3" {
			return "", nil // namespace
		}
		if e.Name == "None" {
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: "use `null` instead of `None`",
			}
		}
		if m, ok := scope[e.Name]; ok {
			return m.Kind, nil
		}
		if k, ok := builtinFuncs[e.Name]; ok {
			return k, nil
		}
		if _, ok := recipes[e.Name]; ok {
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("recipe %q cannot be used as a bare value; call it with %s(...)", e.Name, e.Name),
			}
		}
		if inWherePredicate {
			// Inside `where`, bare identifiers like `line` or column names are row fields.
			return "", nil
		}
		if hint, ok := bareIdentHints[e.Name]; ok {
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unbound handle %q; use %s", e.Name, hint),
			}
		}
		return "", &Diagnostic{
			Step:    step,
			Span:    e.Span,
			Message: fmt.Sprintf("unbound handle %q; check spelling or run `l2.handles() | emit` to list bound L2 handles", e.Name),
		}
	case *lang.FieldExpr:
		objKind, err := checkExpr(step, e.Object, scope, recipes, inWherePredicate)
		if err != nil {
			return "", err
		}
		if id, ok := e.Object.(*lang.IdentExpr); ok && id.Name == "l2" {
			if ret, ok := l2Methods[e.Field]; ok {
				return ret, nil
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unknown l2 method %q; valid l2 methods: handles, effects", e.Field),
			}
		}
		if id, ok := e.Object.(*lang.IdentExpr); ok && id.Name == "l3" {
			if ret, ok := l3Methods[e.Field]; ok {
				return ret, nil
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unknown l3 method %q; valid l3 methods: zoom, search, summaries", e.Field),
			}
		}
		if objKind == val.KindTarget {
			if ret, ok := targetMethods[e.Field]; ok {
				return ret, nil
			}
			hint := ""
			if sug, ok := targetMethodHints[e.Field]; ok {
				hint = fmt.Sprintf(" (did you mean %q?)", sug)
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unknown Target method %q%s; valid methods: cd, ct, docker, sh, bash, zsh, run, read, write, edit, ls, glob, grep, tools", e.Field, hint),
			}
		}
		if objKind == val.KindRunningHandle {
			if ret, ok := jobMethods[e.Field]; ok {
				return ret, nil
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unknown RunningHandle method %q; valid methods: status, tail, wait, wait_for, inspect, kill", e.Field),
			}
		}
		if objKind == val.KindAgent {
			if ret, ok := agentMethods[e.Field]; ok {
				return ret, nil
			}
			if ret, ok := agentFields[e.Field]; ok {
				return ret, nil
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unknown Agent field/method %q; valid: status(), wait(), id, kind, export, salvage, narrative, rendered, transcript, effects", e.Field),
			}
		}
		if objKind == val.KindLines {
			if e.Field == "stdout" || e.Field == "stderr" {
				return val.KindLines, nil
			}
			if validPipeVerbs[e.Field] {
				return "", &Diagnostic{
					Step:    step,
					Span:    e.Span,
					Message: fmt.Sprintf("Lines does not have method .%s(); use a pipe instead: `x | %s ...`", e.Field, e.Field),
				}
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    e.Span,
				Message: fmt.Sprintf("unknown Lines field %q; exec/run Lines handles support .stdout and .stderr (or pipe with '|')", e.Field),
			}
		}
		if objKind == val.KindTable || objKind == val.KindList {
			if validPipeVerbs[e.Field] {
				return "", &Diagnostic{
					Step:    step,
					Span:    e.Span,
					Message: fmt.Sprintf("%s does not have method .%s(); use a pipe instead: `x | %s ...`", objKind, e.Field, e.Field),
				}
			}
		}
		return "", nil
	case *lang.IndexExpr:
		if _, err := checkExpr(step, e.Object, scope, recipes, false); err != nil {
			return "", err
		}
		if _, err := checkExpr(step, e.Index, scope, recipes, false); err != nil {
			return "", err
		}
		return "", nil
	case *lang.SliceExpr:
		objKind, err := checkExpr(step, e.Object, scope, recipes, false)
		if err != nil {
			return "", err
		}
		if e.Start != nil {
			if _, err := checkExpr(step, e.Start, scope, recipes, false); err != nil {
				return "", err
			}
		}
		if e.End != nil {
			if _, err := checkExpr(step, e.End, scope, recipes, false); err != nil {
				return "", err
			}
		}
		return objKind, nil
	case *lang.BinaryExpr:
		if e.Op == "&&" || e.Op == "||" {
			if _, err := checkExpr(step, e.Left, scope, recipes, inWherePredicate); err != nil {
				return "", err
			}
			if _, err := checkExpr(step, e.Right, scope, recipes, inWherePredicate); err != nil {
				return "", err
			}
			return val.KindBool, nil
		}
		lk, err := checkExpr(step, e.Left, scope, recipes, inWherePredicate)
		if err != nil {
			return "", err
		}
		rk, err := checkExpr(step, e.Right, scope, recipes, false)
		if err != nil {
			return "", err
		}
		switch e.Op {
		case "+", "-", "*", "/":
			if e.Op == "+" && (lk == val.KindString || rk == val.KindString) {
				other := rk
				if rk == val.KindString {
					other = lk
				}
				if other != "" && !isScalarKind(other) {
					return "", &Diagnostic{
						Step:    step,
						Span:    e.Span,
						Message: fmt.Sprintf("cannot concatenate %s with String using '+' (would join receipt text); index lines (e.g. x[0]), pipe with `| map`, or use local.edit", other),
					}
				}
				return val.KindString, nil
			}
			if lk == val.KindFloat || rk == val.KindFloat {
				return val.KindFloat, nil
			}
			if lk == val.KindInt && rk == val.KindInt {
				return val.KindInt, nil
			}
			return "", nil
		default:
			return val.KindBool, nil
		}
	case *lang.UnaryExpr:
		ok, err := checkExpr(step, e.Expr, scope, recipes, inWherePredicate)
		if err != nil {
			return "", err
		}
		if e.Op == "!" {
			return val.KindBool, nil
		}
		return ok, nil
	case *lang.EffectExpr:
		if e.Effect == "@readonly" {
			if bad := findMutatingMethod(e.Expr); bad != "" {
				hint := ""
				if bad == "write" || bad == "edit" {
					hint = " (use dry_run=true for a read-only preview)"
				}
				return "", &Diagnostic{
					Step:    step,
					Span:    e.Span,
					Message: fmt.Sprintf("cannot annotate mutating method %q with @ro%s", bad, hint),
				}
			}
		}
		return checkExpr(step, e.Expr, scope, recipes, inWherePredicate)
	case *lang.LambdaExpr:
		return "", &Diagnostic{
			Step:    step,
			Span:    e.Span,
			Message: "lambdas (`x => ...`) are inline-only inside `| map`, `| each`, or `| where` (or define a named recipe with `fn name(x) { ... }`)",
		}
	case *lang.FallbackExpr:
		lk, err := checkExpr(step, e.Left, scope, recipes, false)
		if err != nil {
			return "", err
		}
		rk, err := checkExpr(step, e.Right, scope, recipes, false)
		if err != nil {
			return "", err
		}
		if lk != "" {
			return lk, nil
		}
		return rk, nil
	case *lang.CallExpr:
		return checkCall(step, e, scope, recipes)
	case *lang.PipeExpr:
		return checkPipe(step, e, scope, recipes)
	default:
		return "", nil
	}
}

func checkCall(step int, call *lang.CallExpr, scope map[string]val.HandleMeta, recipes map[string]int) (val.Kind, error) {
	// Validate arguments first.
	argKinds := make([]val.Kind, len(call.Args))
	for i, a := range call.Args {
		k, err := checkExpr(step, a.Value, scope, recipes, false)
		if err != nil {
			return "", err
		}
		argKinds[i] = k
	}

	switch callee := call.Callee.(type) {
	case *lang.IdentExpr:
		if arity, isRecipe := recipes[callee.Name]; isRecipe {
			posCount := 0
			for _, a := range call.Args {
				if a.Name != "" {
					return "", &Diagnostic{
						Step:    step,
						Span:    a.Span,
						Message: fmt.Sprintf("recipe %q takes positional arguments only (unexpected %s=)", callee.Name, a.Name),
					}
				}
				posCount++
			}
			if posCount != arity {
				return "", &Diagnostic{
					Step:    step,
					Span:    call.Span,
					Message: fmt.Sprintf("recipe %q expects %d argument(s), got %d", callee.Name, arity, posCount),
				}
			}
			return "", nil
		}
		retKind, ok := builtinFuncs[callee.Name]
		if !ok {
			if callee.Name == "local" {
				return "", &Diagnostic{
					Step:    step,
					Span:    call.Span,
					Message: "local is already a pre-bound Target; use local.bash(...), local.sh(...), local.read(...), or local.cd(\"/path\") directly",
				}
			}
			if _, bound := scope[callee.Name]; bound {
				return "", &Diagnostic{
					Step:    step,
					Span:    call.Span,
					Message: fmt.Sprintf("handle %q is not callable; call a method like %s.sh(...) or pipe it with '|'", callee.Name, callee.Name),
				}
			}
			hint := ""
			if sug, ok := builtinHints[callee.Name]; ok {
				hint = fmt.Sprintf(" (use %s)", sug)
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    call.Span,
				Message: fmt.Sprintf("unknown function %q%s; run `seki guide` for built-in primitives", callee.Name, hint),
			}
		}
		if decoderFuncs[callee.Name] {
			if len(call.Args) != 1 || call.Args[0].Name != "" {
				return "", &Diagnostic{
					Step:    step,
					Span:    call.Span,
					Message: fmt.Sprintf("%s() requires a single Lines, String, or Blob argument, e.g. %s(raw)", callee.Name, callee.Name),
				}
			}
			ak := argKinds[0]
			if ak != "" && ak != val.KindLines && ak != val.KindString && ak != val.KindBlob {
				if ak == val.KindList {
					return "", &Diagnostic{
						Step:    step,
						Span:    call.Args[0].Span,
						Message: fmt.Sprintf("%s() expects Lines, String, or Blob, got List; use `| map %s` to parse each item", callee.Name, callee.Name),
					}
				}
				return "", &Diagnostic{
					Step:    step,
					Span:    call.Args[0].Span,
					Message: fmt.Sprintf("%s() expects Lines, String, or Blob, got %s", callee.Name, ak),
				}
			}
		}
		if callee.Name == "wait_all" || callee.Name == "wait_any" || callee.Name == "merge" {
			if len(call.Args) == 0 {
				return "", &Diagnostic{
					Step:    step,
					Span:    call.Span,
					Message: fmt.Sprintf("%s() requires a List of RunningHandles/Agents (or variadic handles)", callee.Name),
				}
			}
			for _, a := range call.Args {
				if a.Name == "timeout" {
					if err := checkDurationArg(step, a); err != nil {
						return "", err
					}
				}
			}
		}
		if callee.Name == "compact" {
			if err := checkCompactCall(step, call); err != nil {
				return "", err
			}
		}
		if callee.Name == "fork" || callee.Name == "creature" || callee.Name == "recall" {
			if err := checkSubAgentCall(step, callee.Name, call); err != nil {
				return "", err
			}
		}
		if callee.Name == "return_parent" || callee.Name == "bail" || callee.Name == "preview" {
			if err := checkReturnCall(step, callee.Name, call); err != nil {
				return "", err
			}
		}
		return retKind, nil
	case *lang.FieldExpr:
		retKind, err := checkExpr(step, callee, scope, recipes, false)
		if err != nil {
			return "", err
		}
		// Check on_timeout, effect, shell, and timeout kwargs statically on .run() / .sh() / .bash() / .zsh()
		if callee.Field == "run" || shellTargetMethods[callee.Field] {
			for _, a := range call.Args {
				switch a.Name {
				case "shell":
					if callee.Field != "run" {
						return "", &Diagnostic{
							Step:    step,
							Span:    a.Span,
							Message: fmt.Sprintf("shell= is only valid on .run(); call .sh(...), .bash(...), or .zsh(...) directly"),
						}
					}
					if s, ok := a.Value.(*lang.StringLit); ok && !shellTargetMethods[s.Value] {
						return "", &Diagnostic{
							Step:    step,
							Span:    a.Span,
							Message: fmt.Sprintf("invalid shell=%q; use \"sh\", \"bash\", or \"zsh\"", s.Value),
						}
					}
				case "on_timeout":
					if s, ok := a.Value.(*lang.StringLit); ok && s.Value != "kill" && s.Value != "detach" {
						return "", &Diagnostic{
							Step:    step,
							Span:    a.Span,
							Message: fmt.Sprintf("invalid on_timeout=%q; use \"kill\" or \"detach\"", s.Value),
						}
					}
				case "effect":
					return "", &Diagnostic{
						Step:    step,
						Span:    a.Span,
						Message: "use prefix annotation instead of effect=: `@ro local.sh(...)` or `@irreversible local.bash(...)`",
					}
				case "timeout":
					if err := checkDurationArg(step, a); err != nil {
						return "", err
					}
				case "allow_fail":
					if _, ok := a.Value.(*lang.BoolLit); !ok {
						return "", &Diagnostic{
							Step:    step,
							Span:    a.Span,
							Message: "allow_fail must be Bool (true or false)",
						}
					}
				}
			}
		}
		if callee.Field == "wait" || callee.Field == "wait_for" {
			for _, a := range call.Args {
				if a.Name == "timeout" || (callee.Field == "wait" && a.Name == "") {
					if err := checkDurationArg(step, a); err != nil {
						return "", err
					}
				}
			}
		}
		return retKind, nil
	default:
		return checkExpr(step, call.Callee, scope, recipes, false)
	}
}

func checkPipe(step int, pipe *lang.PipeExpr, scope map[string]val.HandleMeta, recipes map[string]int) (val.Kind, error) {
	curKind, err := checkExpr(step, pipe.Input, scope, recipes, false)
	if err != nil {
		return "", err
	}
	for stIdx, st := range pipe.Stages {
		if !validPipeVerbs[st.Verb] {
			if decoderFuncs[st.Verb] {
				var msg string
				if stIdx > 0 && pipe.Stages[stIdx-1].Verb == "map" {
					msg = fmt.Sprintf("%s is a constructor, not a pipe verb; use `| map %s` or `map x => %s(...)`", st.Verb, st.Verb, st.Verb)
				} else if curKind == val.KindList {
					msg = fmt.Sprintf("%s is a constructor, not a pipe verb; use `| map %s` to parse each item", st.Verb, st.Verb)
				} else {
					msg = fmt.Sprintf("%s is a constructor, not a pipe verb; use `%s(x)`", st.Verb, st.Verb)
				}
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: msg,
				}
			}
			hint := ""
			if sug, ok := pipeVerbHints[st.Verb]; ok {
				hint = fmt.Sprintf(" (did you mean %q?)", sug)
			}
			return "", &Diagnostic{
				Step:    step,
				Span:    st.Span,
				Message: fmt.Sprintf("unknown pipeline verb %q%s; valid verbs: %s", st.Verb, hint, validVerbList()),
			}
		}
		switch st.Verb {
		case "where":
			if len(st.Args) != 1 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "where requires a single predicate or lambda, e.g. `| where line contains \"OOM\"` or `| where r => r.size > 0 && r.type == \"file\"`",
				}
			}
			if lam, ok := st.Args[0].Value.(*lang.LambdaExpr); ok {
				child := childScopeWith(scope, lam.Param, elemKindFor(curKind))
				if _, err := checkExpr(step, lam.Body, child, recipes, false); err != nil {
					return "", err
				}
			} else {
				if _, err := checkExpr(step, st.Args[0].Value, scope, recipes, true); err != nil {
					return "", err
				}
			}
		case "map", "each":
			if len(st.Args) != 1 || st.Args[0].Name != "" {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: fmt.Sprintf("%s requires a single lambda or unary callable, e.g. `| %s x => x.path` or `| %s json`", st.Verb, st.Verb, st.Verb),
				}
			}
			switch arg := st.Args[0].Value.(type) {
			case *lang.LambdaExpr:
				child := childScopeWith(scope, arg.Param, elemKindFor(curKind))
				bodyKind, err := checkExpr(step, arg.Body, child, recipes, false)
				if err != nil {
					return "", err
				}
				if bodyKind == val.KindRecord {
					curKind = val.KindTable
				} else {
					curKind = val.KindList
				}
			case *lang.IdentExpr:
				if decoderFuncs[arg.Name] {
					ek := elemKindFor(curKind)
					if ek != "" && ek != val.KindLines && ek != val.KindString && ek != val.KindBlob {
						return "", &Diagnostic{
							Step:    step,
							Span:    arg.Span,
							Message: fmt.Sprintf("%s() expects Lines, String, or Blob items, got %s (from %s)", arg.Name, ek, curKind),
						}
					}
					curKind = val.KindList
				} else if arity, isRecipe := recipes[arg.Name]; isRecipe {
					if arity != 1 {
						return "", &Diagnostic{
							Step:    step,
							Span:    arg.Span,
							Message: fmt.Sprintf("%s expects a 1-argument recipe, but %q takes %d argument(s)", st.Verb, arg.Name, arity),
						}
					}
					curKind = val.KindList
				} else {
					return "", &Diagnostic{
						Step:    step,
						Span:    arg.Span,
						Message: fmt.Sprintf("%s expects a lambda `x => expr` or unary callable (`json`, `jsonl`, `csv`, `tsv`, or 1-arg `fn`), e.g. `| %s r => r.name` or `| %s json`", st.Verb, st.Verb, st.Verb),
					}
				}
			default:
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Args[0].Span,
					Message: fmt.Sprintf("%s expects a lambda `x => expr` or unary callable (`json`, `jsonl`, `csv`, `tsv`, or 1-arg `fn`), e.g. `| %s r => r.name` or `| %s json`", st.Verb, st.Verb, st.Verb),
				}
			}
		case "grep":
			if len(st.Args) < 1 || len(st.Args) > 5 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "grep requires a pattern string (and optional numbered=true, context=N, before=N, after=N), e.g. `| grep \"ERROR\" context=2`",
				}
			}
			for _, a := range st.Args {
				if _, err := checkExpr(step, a.Value, scope, recipes, false); err != nil {
					return "", err
				}
			}
			curKind = val.KindLines
		case "slice":
			if len(st.Args) < 1 || len(st.Args) > 2 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "slice requires 1 or 2 integers, e.g. `| slice 10 30`",
				}
			}
			for _, a := range st.Args {
				if _, err := checkExpr(step, a.Value, scope, recipes, false); err != nil {
					return "", err
				}
			}
		case "nl":
			if len(st.Args) != 0 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "nl takes no arguments: `| nl`",
				}
			}
			curKind = val.KindLines
		case "tail", "head":
			if len(st.Args) > 1 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: fmt.Sprintf("%s takes at most 1 integer argument, e.g. `| %s 20`", st.Verb, st.Verb),
				}
			}
			if len(st.Args) == 1 {
				if _, err := checkExpr(step, st.Args[0].Value, scope, recipes, false); err != nil {
					return "", err
				}
			}
		case "count":
			if len(st.Args) != 0 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "count takes no arguments: `| count`",
				}
			}
			curKind = val.KindInt
		case "count_by":
			if len(st.Args) > 1 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "count_by takes 0 arguments (for Lines/List) or 1 column name (for Table), e.g. `| count_by status`",
				}
			}
			curKind = val.KindTable
		case "select":
			if len(st.Args) == 0 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "select requires at least one column name, e.g. `| select name, status`",
				}
			}
			curKind = val.KindTable
		case "lines":
			curKind = val.KindLines
		case "emit":
			if len(st.Args) > 1 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "emit takes at most 1 integer cap, e.g. `| emit` or `| emit 8192`",
				}
			}
			maxBytes := DefaultEmitMaxBytes
			for _, a := range st.Args {
				if _, err := checkExpr(step, a.Value, scope, recipes, false); err != nil {
					return "", err
				}
				if a.Name == "" || a.Name == "max_bytes" {
					if lit, ok := a.Value.(*lang.IntLit); ok {
						if lit.Value <= 0 || lit.Value > HardEmitMaxBytes {
							return "", &Diagnostic{
								Step:    step,
								Span:    a.Span,
								Message: fmt.Sprintf("emit max_bytes=%d out of range (1..%d); slice with `| tail N` or `| head N`", lit.Value, HardEmitMaxBytes),
							}
						}
						maxBytes = int(lit.Value)
					}
				}
			}
			// Static cap check when emitting an already-bound L2 handle directly (`h | emit`).
			if stIdx == 0 {
				if id, ok := pipe.Input.(*lang.IdentExpr); ok {
					if meta, exists := scope[id.Name]; exists && meta.ByteSize > maxBytes {
						return "", &Diagnostic{
							Step: step,
							Span: st.Span,
							Message: fmt.Sprintf(
								"%s | emit is %s B (exceeds max_bytes=%s B); slice with `%s | tail 20 | emit` or `%s | head 20 | emit` or pass `%s | emit %d`",
								id.Name, val.FormatComma(meta.ByteSize), val.FormatComma(maxBytes), id.Name, id.Name, id.Name, min(meta.ByteSize, HardEmitMaxBytes),
							),
						}
					}
				}
			}
			// Preserve curKind through | emit so `x = expr | emit` binds cleanly.
		case "peek":
			if len(st.Args) > 1 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "peek takes at most 1 integer argument, e.g. `| peek` or `| peek 5`",
				}
			}
			for _, a := range st.Args {
				if _, err := checkExpr(step, a.Value, scope, recipes, false); err != nil {
					return "", err
				}
				if a.Name == "" || a.Name == "n" {
					if lit, ok := a.Value.(*lang.IntLit); ok && lit.Value <= 0 {
						return "", &Diagnostic{
							Step:    step,
							Span:    a.Span,
							Message: "peek n must be a positive integer",
						}
					}
				}
			}
			// Preserve curKind through | peek
		case "sort":
			if len(st.Args) > 2 {
				return "", &Diagnostic{
					Step:    step,
					Span:    st.Span,
					Message: "sort takes at most [col] [desc], e.g. `| sort size desc`",
				}
			}
			if len(st.Args) >= 1 {
				if id, ok := st.Args[0].Value.(*lang.IdentExpr); ok && id.Name == "by" {
					hint := "`| sort <col>`"
					if len(st.Args) >= 2 {
						if colID, ok := st.Args[1].Value.(*lang.IdentExpr); ok {
							hint = fmt.Sprintf("`| sort %s`", colID.Name)
						}
					}
					return "", &Diagnostic{
						Step:    step,
						Span:    st.Args[0].Span,
						Message: fmt.Sprintf("do not write `by` in sort; use %s (or add `desc`)", hint),
					}
				}
			}
			if len(st.Args) == 2 {
				dirOK := false
				if id, ok := st.Args[1].Value.(*lang.IdentExpr); ok && (id.Name == "desc" || id.Name == "asc") {
					dirOK = true
				}
				if !dirOK {
					return "", &Diagnostic{
						Step:    step,
						Span:    st.Args[1].Span,
						Message: "second argument to sort must be `desc` or `asc`, e.g. `| sort size desc`",
					}
				}
			}
		case "unique", "reverse":
			// Preserve curKind
		}
	}
	return curKind, nil
}

func checkDurationArg(step int, a lang.Arg) error {
	switch lit := a.Value.(type) {
	case *lang.DurationLit:
		if lit.Value < 0 {
			return &Diagnostic{
				Step:    step,
				Span:    a.Span,
				Message: fmt.Sprintf("duration %s must be non-negative", lit.Text),
			}
		}
	case *lang.StringLit:
		if _, err := time.ParseDuration(lit.Value); err != nil {
			return &Diagnostic{
				Step:    step,
				Span:    a.Span,
				Message: fmt.Sprintf("invalid duration %q; use a duration literal like 30s or 500ms", lit.Value),
			}
		}
	}
	return nil
}

func findMutatingMethod(expr lang.Expr) string {
	switch e := expr.(type) {
	case *lang.CallExpr:
		if fe, ok := e.Callee.(*lang.FieldExpr); ok {
			if fe.Field == "write" || fe.Field == "edit" || fe.Field == "kill" {
				return fe.Field
			}
		}
		for _, a := range e.Args {
			if m := findMutatingMethod(a.Value); m != "" {
				return m
			}
		}
	case *lang.FallbackExpr:
		if m := findMutatingMethod(e.Left); m != "" {
			return m
		}
		return findMutatingMethod(e.Right)
	}
	return ""
}

func isScalarKind(k val.Kind) bool {
	switch k {
	case val.KindString, val.KindInt, val.KindFloat, val.KindBool, val.KindDuration, val.KindNull:
		return true
	default:
		return false
	}
}

func elemKindFor(collectionKind val.Kind) val.Kind {
	switch collectionKind {
	case val.KindLines:
		return val.KindString
	case val.KindTable:
		return val.KindRecord
	default:
		return ""
	}
}

func childScopeWith(parent map[string]val.HandleMeta, name string, kind val.Kind) map[string]val.HandleMeta {
	child := make(map[string]val.HandleMeta, len(parent)+1)
	for k, v := range parent {
		child[k] = v
	}
	child[name] = val.HandleMeta{Kind: kind}
	return child
}

func validVerbList() string {
	return strings.Join([]string{"where", "map", "each", "select", "tail", "head", "slice", "nl", "count", "count_by", "grep", "sort", "lines", "unique", "reverse", "emit", "peek"}, ", ")
}

func checkCompactCall(step int, call *lang.CallExpr) error {
	if len(call.Args) == 0 {
		return &Diagnostic{
			Step:    step,
			Span:    call.Span,
			Message: "compact() requires a summary string, e.g. compact(\"chapter done\") or compact(\"merged\", from=\"s2\")",
		}
	}
	posCount := 0
	for _, a := range call.Args {
		if a.Name == "" {
			posCount++
			if posCount > 1 {
				return &Diagnostic{
					Step:    step,
					Span:    a.Span,
					Message: "explicit turn ranges are not supported; use compact(\"summary\") or compact(\"merged\", from=\"s2\"|\"all\")",
				}
			}
			continue
		}
		switch a.Name {
		case "summary":
		case "from":
			if _, ok := a.Value.(*lang.IntLit); ok {
				return &Diagnostic{
					Step:    step,
					Span:    a.Span,
					Message: "numeric turn ranges are not supported; pass a summary ID like from=\"s2\" or from=\"all\"",
				}
			}
		case "to":
			return &Diagnostic{
				Step:    step,
				Span:    a.Span,
				Message: "compact to= is not supported (breaks KV-cache prefix); use compact(\"summary\") or compact(\"merged\", from=\"s2\"|\"all\")",
			}
		default:
			return &Diagnostic{
				Step:    step,
				Span:    a.Span,
				Message: fmt.Sprintf("unknown keyword argument %q on compact(); valid: summary=, from=", a.Name),
			}
		}
	}
	return nil
}

func checkSubAgentCall(step int, fn string, call *lang.CallExpr) error {
	allowed := map[string]bool{}
	switch fn {
	case "fork":
		allowed = map[string]bool{"goal": true, "inputs": true, "timeout": true, "max_tokens": true}
	case "creature":
		allowed = map[string]bool{"goal": true, "model": true, "prompt": true, "inputs": true, "timeout": true, "max_tokens": true}
	case "recall":
		allowed = map[string]bool{"message": true, "model": true, "inputs": true, "timeout": true, "max_tokens": true}
	}
	if len(call.Args) == 0 {
		return &Diagnostic{
			Step:    step,
			Span:    call.Span,
			Message: fmt.Sprintf("%s() requires arguments (run `seki guide` for syntax)", fn),
		}
	}
	for _, a := range call.Args {
		if a.Name == "" {
			continue
		}
		if !allowed[a.Name] {
			return &Diagnostic{
				Step:    step,
				Span:    a.Span,
				Message: fmt.Sprintf("unknown keyword argument %q on %s()", a.Name, fn),
			}
		}
		if a.Name == "timeout" {
			if err := checkDurationArg(step, a); err != nil {
				return err
			}
		}
		if a.Name == "max_tokens" {
			if lit, ok := a.Value.(*lang.IntLit); ok && lit.Value < 0 {
				return &Diagnostic{
					Step:    step,
					Span:    a.Span,
					Message: fmt.Sprintf("%s max_tokens= must be non-negative", fn),
				}
			}
		}
	}
	return nil
}

func checkReturnCall(step int, fn string, call *lang.CallExpr) error {
	allowed := map[string]bool{}
	switch fn {
	case "return_parent":
		allowed = map[string]bool{"narrative": true, "export": true, "status": true, "template": true, "bind": true}
	case "bail":
		allowed = map[string]bool{"reason": true, "narrative": true, "export": true}
	case "preview":
		allowed = map[string]bool{"template": true, "bind": true}
	}
	if len(call.Args) == 0 {
		return &Diagnostic{
			Step:    step,
			Span:    call.Span,
			Message: fmt.Sprintf("%s() requires at least one argument", fn),
		}
	}
	for _, a := range call.Args {
		if a.Name == "" {
			continue
		}
		if !allowed[a.Name] {
			return &Diagnostic{
				Step:    step,
				Span:    a.Span,
				Message: fmt.Sprintf("unknown keyword argument %q on %s()", a.Name, fn),
			}
		}
		if fn == "return_parent" && a.Name == "status" {
			if s, ok := a.Value.(*lang.StringLit); ok {
				switch s.Value {
				case "completed", "ok", "bailed", "blocked", "needs_input":
				default:
					return &Diagnostic{
						Step:    step,
						Span:    a.Span,
						Message: fmt.Sprintf("invalid return_parent status=%q; use \"completed\", \"bailed\", \"blocked\", or \"needs_input\"", s.Value),
					}
				}
			}
		}
	}
	return nil
}
