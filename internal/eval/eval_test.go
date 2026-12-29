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
	if !strings.Contains(res.Receipts[1], "logs: Lines(5 lines,") {
		t.Fatalf("unexpected logs receipt: %s", res.Receipts[1])
	}
	if !strings.Contains(res.Receipts[3], "n: Int(2)") {
		t.Fatalf("unexpected count receipt: %s", res.Receipts[3])
	}
	if len(res.Emits) != 1 || res.Emits[0] != "err OOM 2\nerr OOM 3" {
		t.Fatalf("unexpected emit: %q", res.Emits)
	}

	// Rebinding an immutable handle must fail preflight before execution.
	res2 := ev.EvalCell(ctx, `logs = host.exec("echo nope")`)
	if res2.Failure == nil || !strings.Contains(res2.Failure.Error, "immutable") {
		t.Fatalf("expected immutability preflight error, got: %+v", res2.Failure)
	}

	// Oversized emit must be rejected with a 1-line slice diagnostic.
	res3 := ev.EvalCell(ctx, `emit(logs, max_bytes=10)`)
	if res3.Failure == nil || !strings.Contains(res3.Failure.Error, "exceeds max_bytes") {
		t.Fatalf("expected emit cap error, got: %+v", res3.Failure)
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
	if len(res.Emits) != 1 || strings.TrimSpace(res.Emits[0]) != "port = 8080" {
		t.Fatalf("expected fallback content, got: %q", res.Emits)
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
	if len(res2.Emits) != 1 || res2.Emits[0] != "hello seki" {
		t.Fatalf("unexpected roll-forward emit: %q", res2.Emits)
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
	if len(res.Emits) != 1 || !strings.Contains(res.Emits[0], "status: running") {
		t.Fatalf("expected running job status, got: %q", res.Emits)
	}

	res2 := ev.EvalCell(ctx, `
k = job.kill()
st2 = job.status()
emit(st2)
`)
	if res2.Failure != nil {
		t.Fatalf("kill cell failed: %s", res2.Failure.Format())
	}
	if len(res2.Emits) != 1 || !strings.Contains(res2.Emits[0], "status: killed") {
		t.Fatalf("expected killed job status, got: %q", res2.Emits)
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
	if len(res.Emits) != 1 || res.Emits[0] != "1" {
		t.Fatalf("expected 1 L3 search hit, got: %q", res.Emits)
	}
}
