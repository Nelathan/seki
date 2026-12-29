package eval_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Nelathan/seki/internal/eval"
	"github.com/Nelathan/seki/internal/exec"
	"github.com/Nelathan/seki/internal/store"
)

func newTestEval(t *testing.T) *eval.Evaluator {
	t.Helper()
	st := store.NewSessionStore("test")
	r := exec.NewRunner(t.TempDir())
	return eval.New(st, r)
}

func TestPipelinesEmitAndImmutability(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
host = local()
logs = host.exec("printf 'info ok\nerr OOM 1\ninfo ok\nerr OOM 2\nerr OOM 3\n'")
ooms = logs | where line contains "OOM" | tail 2
n = ooms | count
emit(ooms)
`)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Receipts) != 4 {
		t.Fatalf("expected 4 receipts, got %d: %v", len(res.Receipts), res.Receipts)
	}
	if !strings.Contains(res.Receipts[1], "logs: Lines(5 lines,") || !strings.Contains(res.Receipts[1], "@compensable") {
		t.Fatalf("unexpected logs receipt (expected @compensable default): %s", res.Receipts[1])
	}
	// Verify explicit effect="@readonly" opt-out works and stays out of effect_log.
	beforeEff := len(ev.Store.ListEffects())
	resRO := ev.EvalCell(ctx, `ro = host.exec("echo hi", effect="@readonly")`)
	if resRO.Failure != nil || !strings.Contains(resRO.Receipts[0], "@readonly") {
		t.Fatalf("expected @readonly opt-out, got: %+v %+v", resRO.Receipts, resRO.Failure)
	}
	if len(ev.Store.ListEffects()) != beforeEff {
		t.Fatalf("explicit @readonly exec should not append to effect_log")
	}
	if !strings.Contains(res.Receipts[3], "n: Int(2)") {
		t.Fatalf("unexpected count receipt: %s", res.Receipts[3])
	}
	if len(res.Emits) != 1 || res.Emits[0].Text != "err OOM 2\nerr OOM 3" || res.Emits[0].Label != "ooms" {
		t.Fatalf("unexpected emit: %+v", res.Emits)
	}

	// Rebinding an immutable handle must fail preflight before execution.
	res2 := ev.EvalCell(ctx, `logs = host.exec("echo nope")`)
	if res2.Failure == nil || !strings.Contains(res2.Failure.Error, "immutable") {
		t.Fatalf("expected immutability preflight error, got: %+v", res2.Failure)
	}

	// Oversized emit on an already-bound handle must fail AT PREFLIGHT before
	// running any earlier mutating statement in the same cell.
	noWritePath := filepath.Join(t.TempDir(), "should-not-exist.txt")
	res3 := ev.EvalCell(ctx, `
w = host.write("`+noWritePath+`", "must not run")
emit(logs, max_bytes=10)
`)
	if res3.Failure == nil || !strings.Contains(res3.Failure.Error, "preflight") || !strings.Contains(res3.Failure.Error, "exceeds max_bytes") {
		t.Fatalf("expected preflight emit cap error, got: %+v", res3.Failure)
	}
	if _, err := os.Stat(noWritePath); err == nil {
		t.Fatalf("mutating write executed despite preflight emit cap failure")
	}
}

func TestFailableFallback(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	tmp := filepath.Join(t.TempDir(), "default.toml")
	if err := os.WriteFile(tmp, []byte("port = 8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cell := `
host = local()
cfg = host.read("/definitely/missing/seki.toml") ? host.read("` + tmp + `") ? fail("no config")
emit(cfg)
`
	res := ev.EvalCell(ctx, cell)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 1 || strings.TrimSpace(res.Emits[0].Text) != "port = 8080" {
		t.Fatalf("expected fallback content, got: %+v", res.Emits)
	}
}

func TestRollForwardSalvageAndEffectLog(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	outPath := filepath.Join(t.TempDir(), "note.txt")

	cell := `
host = local()
ls_out = host.ls("` + filepath.Dir(outPath) + `")
w = host.write("` + outPath + `", "hello seki")
boom = host.read("/no/such/file/after/write")
`
	res := ev.EvalCell(ctx, cell)
	if res.Failure == nil {
		t.Fatalf("expected failure at step 4")
	}
	if res.Failure.Step != 4 {
		t.Fatalf("expected step 4, got %d", res.Failure.Step)
	}
	if _, ok := res.Failure.SalvagedHandles["ls_out"]; !ok {
		t.Fatalf("expected ls_out in salvaged_handles: %+v", res.Failure.SalvagedHandles)
	}
	if len(res.Failure.EffectsCommitted) != 1 || res.Failure.EffectsCommitted[0].Class != "@compensable" {
		t.Fatalf("expected 1 @compensable effect committed, got: %+v", res.Failure.EffectsCommitted)
	}

	// Roll forward in next cell using salvaged handles without re-fetching.
	res2 := ev.EvalCell(ctx, `
check = host.read("`+outPath+`")
emit(check)
`)
	if res2.Failure != nil {
		t.Fatalf("roll-forward cell failed: %s", res2.Failure.Format())
	}
	if len(res2.Emits) != 1 || res2.Emits[0].Text != "hello seki" {
		t.Fatalf("unexpected roll-forward emit: %+v", res2.Emits)
	}
}

func TestDetachedRunningHandleAndKill(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
host = local()
job = host.run("echo started; sleep 10", timeout="150ms", on_timeout="detach")
st = job.status()
emit(st)
`)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 1 || !strings.Contains(res.Emits[0].Text, "status: running") {
		t.Fatalf("expected running job status, got: %+v", res.Emits)
	}

	res2 := ev.EvalCell(ctx, `
k = job.kill()
st2 = job.status()
emit(st2)
`)
	if res2.Failure != nil {
		t.Fatalf("kill cell failed: %s", res2.Failure.Format())
	}
	if len(res2.Emits) != 1 || !strings.Contains(res2.Emits[0].Text, "status: killed") {
		t.Fatalf("expected killed job status, got: %+v", res2.Emits)
	}
}

func TestL3SearchZoomAndCompact(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	ev.EvalCell(ctx, `host = local()`)
	ev.EvalCell(ctx, `a = host.exec("echo alpha")`)
	res := ev.EvalCell(ctx, `
c = compact(1, 2, "initialized local target and ran alpha")
hits = l3.search("alpha")
emit(hits | count)
`)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 1 || res.Emits[0].Text != "1" {
		t.Fatalf("expected 1 L3 search hit, got: %+v", res.Emits)
	}
}

func TestTargetGlob(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "root.go"), []byte("package a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "deep.go"), []byte("package b\n// extra\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "ignore.txt"), []byte("nope\n"), 0o644)

	res := ev.EvalCell(ctx, `
host = local()
files = host.glob("`+filepath.ToSlash(dir)+`/**/*.go")
top = files | sort size desc | select path, size | head 2
emit(top)
`)
	if res.Failure != nil {
		t.Fatalf("glob failed: %s", res.Failure.Format())
	}
	if len(res.Emits) != 1 || !strings.Contains(res.Emits[0].Text, "deep.go") || !strings.Contains(res.Emits[0].Text, "root.go") || strings.Contains(res.Emits[0].Text, "ignore.txt") {
		t.Fatalf("unexpected glob emit: %+v", res.Emits)
	}
}
