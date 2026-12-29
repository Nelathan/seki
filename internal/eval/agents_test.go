package eval

import (
	"context"
	"strings"
	"testing"

	"github.com/Nelathan/seki/internal/exec"
	"github.com/Nelathan/seki/internal/store"
	"github.com/Nelathan/seki/internal/val"
)

func TestSubAgentForkCreatureIsolationAndNoNesting(t *testing.T) {
	ctx := context.Background()
	st := store.NewSessionStore("trunk")
	runner := exec.NewRunner(t.TempDir())
	ev := New(st, runner)

	// Bind parent L2 handles and a recipe.
	r1 := ev.EvalCell(ctx, `
secret = "parent-only"
shared = "hello\nworld" | lines
fn dbl(x) { x + x }
a1 = fork("investigate branch", timeout=2m, max_tokens=50000)
a2 = creature("scan shared", model="flash", inputs={ data: shared }, timeout=1m)
`)
	if r1.Failure != nil {
		t.Fatalf("unexpected trunk failure: %s", r1.Failure.Format())
	}
	if len(r1.Spawns) != 2 {
		t.Fatalf("expected 2 async spawns, got %d", len(r1.Spawns))
	}
	if r1.Spawns[0].Kind != "fork" || r1.Spawns[0].AgentID != "a1" {
		t.Fatalf("unexpected first spawn: %+v", r1.Spawns[0])
	}
	if r1.Spawns[1].Kind != "creature" || r1.Spawns[1].AgentID != "a2" || r1.Spawns[1].Model != "flash" {
		t.Fatalf("unexpected second spawn: %+v", r1.Spawns[1])
	}

	// Verify fork child inherited both handles and recipe.
	forkChild, ok := ev.existingStore(r1.Spawns[0].ChildSession)
	if !ok {
		t.Fatalf("fork child store missing")
	}
	forkEv := New(forkChild, runner)
	fr := forkEv.EvalCell(ctx, `s = secret; d = dbl(3); d | emit`)
	if fr.Failure != nil {
		t.Fatalf("fork child should see parent handles and recipes: %s", fr.Failure.Format())
	}
	if len(fr.Emits) != 1 || fr.Emits[0].Text != "6" {
		t.Fatalf("expected dbl(3)=6, got %+v", fr.Emits)
	}

	// Verify creature child sees ONLY passed inputs, not parent's `secret`.
	creatureChild, ok := ev.existingStore(r1.Spawns[1].ChildSession)
	if !ok {
		t.Fatalf("creature child store missing")
	}
	crEv := New(creatureChild, runner)
	if bad := crEv.EvalCell(ctx, `secret | emit`); bad.Failure == nil {
		t.Fatalf("creature should NOT see unpassed parent handle `secret`")
	}
	crOk := crEv.EvalCell(ctx, `n = data | count; n | emit`)
	if crOk.Failure != nil || len(crOk.Emits) != 1 || crOk.Emits[0].Text != "2" {
		t.Fatalf("creature should see passed input `data`: res=%+v", crOk)
	}

	// Verify no nesting inside sub-agents.
	nested := forkEv.EvalCell(ctx, `fork("nested branch")`)
	if nested.Failure == nil || !strings.Contains(nested.Failure.Error, "nested sub-agents are disabled") {
		t.Fatalf("expected no-nesting diagnostic, got %+v", nested.Failure)
	}

	// Verify return_parent / bail forbidden in trunk.
	trunkRet := ev.EvalCell(ctx, `return_parent("nope")`)
	if trunkRet.Failure == nil || !strings.Contains(trunkRet.Failure.Error, "only be called inside a sub-agent") {
		t.Fatalf("expected sub-agent-only error in trunk, got %+v", trunkRet.Failure)
	}

	// Accessing a1.export while still running gives a crisp diagnostic.
	runningErr := ev.EvalCell(ctx, `a1.export | emit`)
	if runningErr.Failure == nil || !strings.Contains(runningErr.Failure.Error, "still running") {
		t.Fatalf("expected still-running diagnostic, got %+v", runningErr.Failure)
	}
}

func TestReturnParentBailAndPreviewValidation(t *testing.T) {
	ctx := context.Background()
	child := store.NewSessionStore("trunk__sub_a1")
	child.SetSubAgentMetadata("trunk", "a1")
	ev := New(child, exec.NewRunner(t.TempDir()))

	// Preview validates missing placeholders and unused keys.
	bad1 := ev.EvalCell(ctx, `preview("count={n}, host={h}", { n: 3 })`)
	if bad1.Failure == nil || !strings.Contains(bad1.Failure.Error, "missing in bind: h") {
		t.Fatalf("expected missing placeholder error, got %+v", bad1.Failure)
	}
	bad2 := ev.EvalCell(ctx, `preview("count={n}", { n: 3, extra: 1 })`)
	if bad2.Failure == nil || !strings.Contains(bad2.Failure.Error, "unused bind key") {
		t.Fatalf("expected unused bind key error, got %+v", bad2.Failure)
	}
	okPrev := ev.EvalCell(ctx, `p = @ro preview("count={n}", { n: 3 }); p | emit`)
	if okPrev.Failure != nil || len(okPrev.Emits) != 1 || okPrev.Emits[0].Text != "count=3" {
		t.Fatalf("preview failed: %+v", okPrev)
	}

	// return_parent rejects oversized narrative without closing child.
	big := strings.Repeat("x", 5000)
	over := ev.EvalCell(ctx, `return_parent("`+big+`")`)
	if over.Failure == nil || over.Returned {
		t.Fatalf("expected oversized narrative rejection without closing child")
	}

	// bail commits ReturnPayload with status="bailed" and stops further statements in cell.
	res := ev.EvalCell(ctx, `
logs = "err1\nerr2" | lines
bail("need DB credentials", export={ logs: logs })
should_not_run = "nope"
`)
	if res.Failure != nil {
		t.Fatalf("bail failed: %s", res.Failure.Format())
	}
	if !res.Returned || res.ReturnStatus != "bailed" {
		t.Fatalf("expected Returned=true ReturnStatus=bailed, got %v %q", res.Returned, res.ReturnStatus)
	}
	if child.Has("should_not_run") {
		t.Fatalf("statements after bail should not execute")
	}
	ret := child.GetReturn()
	if ret == nil || ret.Narrative != "need DB credentials" || ret.Export == nil {
		t.Fatalf("unexpected ReturnPayload: %+v", ret)
	}
	if _, ok := ret.Export.Fields["logs"].(*val.LinesVal); !ok {
		t.Fatalf("expected LinesVal in export.logs, got %T", ret.Export.Fields["logs"])
	}
}
