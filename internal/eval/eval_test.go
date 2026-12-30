package eval_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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
logs = local.sh("printf 'info ok\nerr OOM 1\ninfo ok\nerr OOM 2\nerr OOM 3\n'")
ooms = logs | where line contains "OOM" | tail 2
n = ooms | count
ooms | emit
`)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Receipts) != 3 {
		t.Fatalf("expected 3 receipts, got %d: %v", len(res.Receipts), res.Receipts)
	}
	if !strings.Contains(res.Receipts[0], "logs: Lines(5 lines,") || !strings.Contains(res.Receipts[0], "@compensable") {
		t.Fatalf("unexpected logs receipt (expected @compensable default): %s", res.Receipts[0])
	}
	// Verify explicit @ro prefix opt-out works and stays out of effect_log.
	beforeEff := len(ev.Store.ListEffects())
	resRO := ev.EvalCell(ctx, `ro = @ro local.sh("echo hi")`)
	if resRO.Failure != nil || !strings.Contains(resRO.Receipts[0], "@readonly") {
		t.Fatalf("expected @readonly opt-out, got: %+v %+v", resRO.Receipts, resRO.Failure)
	}
	if len(ev.Store.ListEffects()) != beforeEff {
		t.Fatalf("explicit @ro exec should not append to effect_log")
	}
	if !strings.Contains(res.Receipts[2], "n: Int(2)") {
		t.Fatalf("unexpected count receipt: %s", res.Receipts[2])
	}
	if len(res.Emits) != 1 || res.Emits[0].Text != "err OOM 2\nerr OOM 3" || res.Emits[0].Label != "ooms" {
		t.Fatalf("unexpected emit: %+v", res.Emits)
	}

	// Rebinding an immutable handle must fail preflight before execution.
	res2 := ev.EvalCell(ctx, `logs = local.sh("echo nope")`)
	if res2.Failure == nil || !strings.Contains(res2.Failure.Error, "immutable") {
		t.Fatalf("expected immutability preflight error, got: %+v", res2.Failure)
	}

	// Oversized | emit on an already-bound handle must fail AT PREFLIGHT before
	// running any earlier mutating statement in the same cell.
	noWritePath := filepath.Join(t.TempDir(), "should-not-exist.txt")
	res3 := ev.EvalCell(ctx, `
w = local.write("`+noWritePath+`", "must not run")
logs | emit 10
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
cfg = local.read("/definitely/missing/seki.toml") ? local.read("` + tmp + `") ? fail("no config")
cfg | emit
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
ls_out = local.ls("` + filepath.Dir(outPath) + `")
w = local.write("` + outPath + `", "hello seki")
boom = local.read("/no/such/file/after/write")
`
	res := ev.EvalCell(ctx, cell)
	if res.Failure == nil {
		t.Fatalf("expected failure at step 3")
	}
	if res.Failure.Step != 3 {
		t.Fatalf("expected step 3, got %d", res.Failure.Step)
	}
	if _, ok := res.Failure.SalvagedHandles["ls_out"]; !ok {
		t.Fatalf("expected ls_out in salvaged_handles: %+v", res.Failure.SalvagedHandles)
	}
	if len(res.Failure.EffectsCommitted) != 1 || res.Failure.EffectsCommitted[0].Class != "@compensable" {
		t.Fatalf("expected 1 @compensable effect committed, got: %+v", res.Failure.EffectsCommitted)
	}

	// Roll forward in next cell using salvaged handles without re-fetching.
	res2 := ev.EvalCell(ctx, `
check = local.read("`+outPath+`")
check | emit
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
job = local.run("echo started; sleep 10", timeout=150ms, on_timeout="detach")
st = job.status()
st | emit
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
st2 | emit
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

	ev.EvalCell(ctx, `a = @ro local.sh("printf %s%s SEC RET") | emit`)
	res := ev.EvalCell(ctx, `
c = compact("ran alpha")
hits = l3.search("SECRET")
hits | count | emit
z = l3.zoom(1, 1)
z[0].emits | emit
`)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 2 || res.Emits[0].Text != "1" || res.Emits[1].Text != "SECRET" {
		t.Fatalf("expected L3 search/zoom to include emits, got: %+v", res.Emits)
	}
}

func TestCompactionSnapshotAndFailurePreservation(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	ev.EvalCell(ctx, `logs = @ro local.sh("echo hi")`)
	res := ev.EvalCell(ctx, `compact("chapter one"); @ro local.sh("false")`)
	if res.Failure == nil {
		t.Fatalf("expected cell to fail on false")
	}
	if len(res.Compactions) != 1 {
		t.Fatalf("expected committed compaction to survive later failure in same cell, got %+v", res.Compactions)
	}
	c := res.Compactions[0]
	if c.ID != "s1" || c.TotalHandles != 1 || len(c.Handles) != 1 || c.Handles[0].Name != "logs" {
		t.Fatalf("expected deterministic handle snapshot on CompactionRecord, got %+v", c)
	}

	// Explicit turn ranges are rejected at preflight.
	badRange := ev.EvalCell(ctx, `compact("x", from=1, to=2)`)
	if badRange.Failure == nil || !strings.Contains(badRange.Failure.Error, "not supported") {
		t.Fatalf("expected explicit range to fail preflight, got %+v", badRange.Failure)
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
files = local.glob("`+filepath.ToSlash(dir)+`/**/*.go")
top = files | sort size desc | select path, size | head 2
top | emit
`)
	if res.Failure != nil {
		t.Fatalf("glob failed: %s", res.Failure.Format())
	}
	if len(res.Emits) != 1 || !strings.Contains(res.Emits[0].Text, "deep.go") || !strings.Contains(res.Emits[0].Text, "root.go") || strings.Contains(res.Emits[0].Text, "ignore.txt") {
		t.Fatalf("unexpected glob emit: %+v", res.Emits)
	}
}

func TestNonZeroExitSalvagesOutputAndTail(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
out = local.sh("echo line1; echo fatal boom >&2; exit 3")
`)
	if res.Failure == nil {
		t.Fatalf("expected failure on exit 3")
	}
	if !strings.Contains(res.Failure.Error, "fatal boom") || !strings.Contains(res.Failure.Error, "saved as out") {
		t.Fatalf("expected tail preview and saved handle in FailureReceipt.Error, got: %s", res.Failure.Error)
	}
	if _, ok := res.Failure.SalvagedHandles["out"]; !ok {
		t.Fatalf("expected `out` to be salvaged in L2, got: %+v", res.Failure.SalvagedHandles)
	}
	// Roll forward and emit salvaged `out` directly without re-running.
	res2 := ev.EvalCell(ctx, `out | emit`)
	if res2.Failure != nil || len(res2.Emits) != 1 || !strings.Contains(res2.Emits[0].Text, "fatal boom") {
		t.Fatalf("could not emit salvaged non-zero output: %+v %+v", res2.Emits, res2.Failure)
	}
}

func TestSlicingLineNumbersNotOpsAndPreflightKwargs(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
txt = @ro local.sh("printf 'alpha\nbeta\ngamma\ndelta\nepsilon\n'")
s1 = txt[1:3]
s2 = txt | grep "gamma" numbered=true
s3 = txt | where line not contains "a"
s1 | emit
s2 | emit
s3 | emit
txt | head 2 | tail 1 | emit
`)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 4 {
		t.Fatalf("expected 4 emits, got %d", len(res.Emits))
	}
	if res.Emits[0].Text != "beta\ngamma" {
		t.Fatalf("unexpected slice emit: %q", res.Emits[0].Text)
	}
	if res.Emits[1].Text != "3: gamma" {
		t.Fatalf("unexpected numbered grep emit: %q", res.Emits[1].Text)
	}
	if res.Emits[2].Text != "epsilon" {
		t.Fatalf("unexpected not contains emit: %q", res.Emits[2].Text)
	}
	if res.Emits[3].Label != "txt | head 2 | tail 1" {
		t.Fatalf("expected full pipe label with args, got: %q", res.Emits[3].Label)
	}

	// Legacy effect= kwarg must fail AT PREFLIGHT with prefix annotation guidance.
	resBad := ev.EvalCell(ctx, `
x = local.sh("echo nope", effect="@readonly")
`)
	if resBad.Failure == nil || !strings.Contains(resBad.Failure.Error, "preflight") || !strings.Contains(resBad.Failure.Error, "@ro") {
		t.Fatalf("expected preflight prefix hint for effect=, got: %+v", resBad.Failure)
	}

	// Annotating a mutating method with @ro must fail AT PREFLIGHT.
	resDishonest := ev.EvalCell(ctx, `w = @ro local.write("/tmp/never.txt", "no")`)
	if resDishonest.Failure == nil || !strings.Contains(resDishonest.Failure.Error, "cannot annotate mutating method") {
		t.Fatalf("expected preflight rejection for @ro write, got: %+v", resDishonest.Failure)
	}

	// Named `x = expr | emit` emits AND binds cleanly in L2.
	resEmitBind := ev.EvalCell(ctx, `bound_txt = txt | head 2 | emit`)
	if resEmitBind.Failure != nil || len(resEmitBind.Emits) != 1 || resEmitBind.Emits[0].Text != "alpha\nbeta" || !strings.Contains(resEmitBind.Receipts[0], "bound_txt: Lines(2 lines,") {
		t.Fatalf("expected named | emit to bind and emit, got: receipts=%v emits=%+v err=%+v", resEmitBind.Receipts, resEmitBind.Emits, resEmitBind.Failure)
	}

	// Pythonisms (None, local(), emit(...), handles()) return crisp single-fix hints.
	if r := ev.EvalCell(ctx, `v = None`); r.Failure == nil || !strings.Contains(r.Failure.Error, "null") {
		t.Fatalf("expected null hint for None, got: %+v", r.Failure)
	}
	if r := ev.EvalCell(ctx, `h = local()`); r.Failure == nil || !strings.Contains(r.Failure.Error, "pre-bound Target") {
		t.Fatalf("expected pre-bound Target hint for local(), got: %+v", r.Failure)
	}
	if r := ev.EvalCell(ctx, `emit(txt)`); r.Failure == nil || !strings.Contains(r.Failure.Error, "| emit") {
		t.Fatalf("expected pipe hint for emit(...), got: %+v", r.Failure)
	}
	if r := ev.EvalCell(ctx, `handles()`); r.Failure == nil || !strings.Contains(r.Failure.Error, "l2.handles()") {
		t.Fatalf("expected l2.handles() hint, got: %+v", r.Failure)
	}
}

func TestNegativeIndicesMultilineStringsAndTargetCd(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	sub := filepath.Join(dir, "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "hello.txt"), []byte("one\ntwo\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := ev.EvalCellWithCwd(ctx, `
sub = local.cd("nested")
f = sub.read("hello.txt")
f[-1] | emit
f[-2:] | emit
tri = """
line "a"
line 'b'
"""
raw = r"""C:\path\n\t"""
bt = `+"`backtick\nraw\\n`"+`
tri | emit
raw | emit
bt | emit
`, dir)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 5 {
		t.Fatalf("expected 5 emits, got %d", len(res.Emits))
	}
	if res.Emits[0].Text != "four" {
		t.Fatalf("expected f[-1] == 'four', got %q", res.Emits[0].Text)
	}
	if res.Emits[1].Text != "three\nfour" {
		t.Fatalf("expected f[-2:] == 'three\\nfour', got %q", res.Emits[1].Text)
	}
	if res.Emits[2].Text != "line \"a\"\nline 'b'\n" {
		t.Fatalf("unexpected triple-quoted string: %q", res.Emits[2].Text)
	}
	if res.Emits[3].Text != `C:\path\n\t` {
		t.Fatalf("unexpected raw triple-quoted string: %q", res.Emits[3].Text)
	}
	if res.Emits[4].Text != "backtick\nraw\\n" {
		t.Fatalf("unexpected backtick raw string: %q", res.Emits[4].Text)
	}
}

func TestTargetEditSingleMultiHunkDryRunAndErrors(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "app.go")
	orig := "package app\n\nfunc a() int { return 1 }\nfunc b() int { return 1 }\n"
	if err := os.WriteFile(srcPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Ambiguous target fails with line numbers and touches zero bytes.
	resAmb := ev.EvalCellWithCwd(ctx, `
e_bad = local.edit("app.go", "return 1", "return 2")
`, dir)
	if resAmb.Failure == nil || !strings.Contains(resAmb.Failure.Error, "lines 3, 4") {
		t.Fatalf("expected ambiguity error with lines 3, 4, got: %+v", resAmb.Failure)
	}

	// 2. dry_run=true returns diff without modifying file or logging effect.
	effBefore := len(ev.Store.ListEffects())
	resDry := ev.EvalCellWithCwd(ctx, `
d = local.edit("app.go", "func a() int { return 1 }", "func a() int { return 10 }", dry_run=true)
d | emit
`, dir)
	if resDry.Failure != nil || len(resDry.Emits) != 1 || !strings.Contains(resDry.Emits[0].Text, "+func a() int { return 10 }") {
		t.Fatalf("dry_run edit failed: %+v %+v", resDry.Emits, resDry.Failure)
	}
	if len(ev.Store.ListEffects()) != effBefore {
		t.Fatalf("dry_run edit should not log effect")
	}
	rawAfterDry, _ := os.ReadFile(srcPath)
	if string(rawAfterDry) != orig {
		t.Fatalf("dry_run modified file")
	}

	// 3. Atomic multi-hunk failure: hunk 2 missing must leave file untouched.
	resAtomFail := ev.EvalCellWithCwd(ctx, `
e_fail = local.edit("app.go", [
  { old: "func a() int { return 1 }", new: "func a() int { return 99 }" },
  { old: "does not exist", new: "nope" }
])
`, dir)
	if resAtomFail.Failure == nil || !strings.Contains(resAtomFail.Failure.Error, "hunk 2") {
		t.Fatalf("expected hunk 2 failure, got: %+v", resAtomFail.Failure)
	}
	rawAfterAtomFail, _ := os.ReadFile(srcPath)
	if string(rawAfterAtomFail) != orig {
		t.Fatalf("failed multi-hunk edit mutated file!")
	}

	// 4. Atomic multi-hunk success (hunk 1 expands by 1 line; hunk 2 header must keep original -4 line).
	resOk := ev.EvalCellWithCwd(ctx, `
e_ok = local.edit("app.go", [
  { old: "func a() int { return 1 }", new: "// updated\nfunc a() int { return 10 }" },
  { old: "func b() int { return 1 }", new: "func b() int { return 20 }" }
])
e_ok | emit
`, dir)
	if resOk.Failure != nil {
		t.Fatalf("multi-hunk edit failed: %s", resOk.Failure.Format())
	}
	if len(resOk.Emits) != 1 || !strings.Contains(resOk.Emits[0].Text, "@@ -4,1 +5,1 @@") {
		t.Fatalf("expected original -4,1 and post-edit +5,1 hunk header, got: %q", resOk.Emits[0].Text)
	}
	rawAfterOk, _ := os.ReadFile(srcPath)
	if !strings.Contains(string(rawAfterOk), "return 10") || !strings.Contains(string(rawAfterOk), "return 20") {
		t.Fatalf("unexpected file contents after multi-hunk edit: %q", string(rawAfterOk))
	}
}

func TestTargetGrepAllowFailPipeContextJsonlWaitForAndHints(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "hidden.go"), []byte("NEEDLE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("l1\nNEEDLE here\nl3\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("NEEDLE ignored by glob\n"), 0o644)

	res := ev.EvalCellWithCwd(ctx, `
hits = local.grep("NEEDLE", glob="*.go")
zero = local.grep("NO_SUCH_TOKEN")
fail_ok = @ro local.sh("echo failed_test; exit 2", allow_fail=true)
hits | emit
zero | count | emit
fail_ok | emit
`, dir)
	if res.Failure != nil {
		t.Fatalf("unexpected failure: %s", res.Failure.Format())
	}
	if len(res.Emits) != 3 {
		t.Fatalf("expected 3 emits, got %d", len(res.Emits))
	}
	if !strings.Contains(res.Emits[0].Text, "a.go") || strings.Contains(res.Emits[0].Text, ".git") || strings.Contains(res.Emits[0].Text, "b.txt") {
		t.Fatalf("unexpected target.grep emit: %q", res.Emits[0].Text)
	}
	if res.Emits[1].Text != "0" {
		t.Fatalf("expected 0-match grep count 0, got %q", res.Emits[1].Text)
	}
	if res.Emits[2].Text != "failed_test" || !strings.Contains(res.Receipts[2], "exit=2") {
		t.Fatalf("unexpected allow_fail output/receipt: emit=%q receipt=%q", res.Emits[2].Text, res.Receipts[2])
	}

	// Pipe grep context + jsonl + job.wait_for
	res2 := ev.EvalCellWithCwd(ctx, `
log = @ro local.sh("printf 'a\nERR1\nb\nc\nd\nERR2\ne\n'")
ctx_hits = log | grep "ERR" context=1 numbered=true
ctx_hits | emit

jl = @ro local.sh("printf '{\"name\":\"alpha\",\"n\":1}\n{\"name\":\"beta\",\"n\":5}\n'")
tbl = jsonl(jl) | where n > 2 | select name
tbl | emit

job = @ro local.run("echo boot; sleep 0.05; echo SERVER_READY port=8080; sleep 2")
w = job.wait_for("SERVER_READY", timeout=3s)
w | emit
k = job.kill()
`, dir)
	if res2.Failure != nil {
		t.Fatalf("pipe context/jsonl/wait_for failed: %s", res2.Failure.Format())
	}
	if !strings.Contains(res2.Emits[0].Text, "1: a") || !strings.Contains(res2.Emits[0].Text, "--") || !strings.Contains(res2.Emits[0].Text, "7: e") {
		t.Fatalf("unexpected pipe grep context output: %q", res2.Emits[0].Text)
	}
	if !strings.Contains(res2.Emits[1].Text, "beta") || strings.Contains(res2.Emits[1].Text, "alpha") {
		t.Fatalf("unexpected jsonl table output: %q", res2.Emits[1].Text)
	}
	if !strings.Contains(res2.Emits[2].Text, "matched: true") || !strings.Contains(res2.Emits[2].Text, "SERVER_READY") {
		t.Fatalf("unexpected wait_for output: %q", res2.Emits[2].Text)
	}

	// Preflight "did you mean" diagnostics.
	h1 := ev.EvalCell(ctx, `x = local.search("foo")`)
	if h1.Failure == nil || !strings.Contains(h1.Failure.Error, `did you mean "grep"`) {
		t.Fatalf("expected did-you-mean grep hint, got: %+v", h1.Failure)
	}
	h2 := ev.EvalCell(ctx, `y = log | filter line contains "a"`)
	if h2.Failure == nil || !strings.Contains(h2.Failure.Error, `did you mean "where"`) {
		t.Fatalf("expected did-you-mean where hint, got: %+v", h2.Failure)
	}
	h3 := ev.EvalCell(ctx, `print(log)`)
	if h3.Failure == nil || !strings.Contains(h3.Failure.Error, `expr | emit`) {
		t.Fatalf("expected pipe emit hint for print, got: %+v", h3.Failure)
	}
}

func TestTier1PipelineLambdasAndOperators(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("1\n2\n3\n4\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "skip.log"), []byte("ignore\n"), 0o644)

	res := ev.EvalCellWithCwd(ctx, `
files = local.ls(".")
txts = files | where r => r.type == "file" && r.name matches "\\.txt$"
short_txts = files | where type == "file" && name not contains "skip"
counts = txts | map f => { name: f.name, lines: (local.read(f.name) | count), doubled: f.size * 2 - 1 } | sort lines desc
names = counts | map r => "file:" + r.name | lines
counts | emit
names | emit
short_txts | count | emit
`, dir)
	if res.Failure != nil {
		t.Fatalf("Tier 1 lambda cell failed: %s", res.Failure.Format())
	}
	if len(res.Emits) != 3 {
		t.Fatalf("expected 3 emits, got %d", len(res.Emits))
	}
	if !strings.Contains(res.Emits[0].Text, "b.txt") || !strings.Contains(res.Emits[0].Text, "4") {
		t.Fatalf("unexpected counts table: %q", res.Emits[0].Text)
	}
	if res.Emits[1].Text != "file:b.txt\nfile:a.txt" {
		t.Fatalf("unexpected mapped names: %q", res.Emits[1].Text)
	}
	if res.Emits[2].Text != "2" {
		t.Fatalf("expected 2 short_txts, got %q", res.Emits[2].Text)
	}

	// Lambdas are inline-only (Tier 3 closures as L2 handles are rejected at preflight).
	badLam := ev.EvalCell(ctx, `f = x => x + 1`)
	if badLam.Failure == nil || !strings.Contains(badLam.Failure.Error, "inline-only") {
		t.Fatalf("expected preflight inline-only rejection for bare lambda, got: %+v", badLam.Failure)
	}

	// Effectful | each propagates committed effects to FailureReceipt when an iteration fails.
	effFail := ev.EvalCellWithCwd(ctx, `
targets = ["ok.txt", "boom"]
run_all = targets | each name => (name == "ok.txt" && local.write(name, "hi") != null || fail("stopped at " + name))
`, dir)
	if effFail.Failure == nil || !strings.Contains(effFail.Failure.Error, "stopped at boom") {
		t.Fatalf("expected each failure at boom, got: %+v", effFail.Failure)
	}
	if len(effFail.Failure.EffectsCommitted) != 1 {
		t.Fatalf("expected 1 committed effect from iteration 1 before failure, got: %+v", effFail.Failure.EffectsCommitted)
	}

	// List filtering, sorting, slicing with negative end arg still works.
	resList := ev.EvalCell(ctx, `
nums = [5, 1, 4, 2, 3]
evens = nums | where x => x == 2 || x == 4 | sort
sliced = nums | slice 1 -1
evens | emit
sliced | emit
`)
	if resList.Failure != nil {
		t.Fatalf("list lambda/slice failed: %s", resList.Failure.Format())
	}
	if resList.Emits[0].Text != "[2, 4]" || resList.Emits[1].Text != "[1, 4, 2]" {
		t.Fatalf("unexpected list emits: %+v", resList.Emits)
	}
}

func TestTier2NamedRecipes(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "x.txt"), []byte("a\nb\nc\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "y.txt"), []byte("one\n"), 0o644)

	// Turn 1: define immutable recipe.
	r1 := ev.EvalCellWithCwd(ctx, `
fn file_stat(t, name) {
  lines = t.read(name)
  { file: name, n: (lines | count) }
}
`, dir)
	if r1.Failure != nil {
		t.Fatalf("defining fn failed: %s", r1.Failure.Format())
	}
	if len(r1.Receipts) != 1 || !strings.Contains(r1.Receipts[0], "file_stat: fn(t, name)") {
		t.Fatalf("unexpected fn receipt: %v", r1.Receipts)
	}
	rec, ok := ev.Store.GetRecipe("file_stat")
	if !ok || !strings.Contains(rec.Source, "fn file_stat(t, name)") {
		t.Fatalf("expected verbatim Source stored on RecipeEntry, got: %+v", rec)
	}

	// Turn 2: call recipe directly and inside | map, and verify l2.handles() lists it.
	r2 := ev.EvalCellWithCwd(ctx, `
files = local.ls(".") | where type == "file"
stats = files | map f => file_stat(local, f.name) | sort n desc
single = file_stat(local, "x.txt")
stats | emit
single | emit
l2.handles() | emit
`, dir)
	if r2.Failure != nil {
		t.Fatalf("calling fn failed: %s", r2.Failure.Format())
	}
	if !strings.Contains(r2.Emits[0].Text, "x.txt") || !strings.Contains(r2.Emits[0].Text, "3") {
		t.Fatalf("unexpected stats table: %q", r2.Emits[0].Text)
	}
	if !strings.Contains(r2.Emits[1].Text, "file: x.txt") || !strings.Contains(r2.Emits[1].Text, "n: 3") {
		t.Fatalf("unexpected single record: %q", r2.Emits[1].Text)
	}
	if !strings.Contains(r2.Emits[2].Text, "file_stat") || !strings.Contains(r2.Emits[2].Text, "fn(t, name)") {
		t.Fatalf("expected l2.handles() to list recipe, got: %q", r2.Emits[2].Text)
	}

	// Preflight checks: immutability, arity, and bare recipe value rejection.
	if r := ev.EvalCell(ctx, `fn file_stat(a) { a }`); r.Failure == nil || !strings.Contains(r.Failure.Error, "immutable") {
		t.Fatalf("expected immutability error on fn redefinition, got: %+v", r.Failure)
	}
	if r := ev.EvalCell(ctx, `bad = file_stat(local)`); r.Failure == nil || !strings.Contains(r.Failure.Error, "expects 2 argument") {
		t.Fatalf("expected arity error, got: %+v", r.Failure)
	}
	if r := ev.EvalCell(ctx, `ref = file_stat`); r.Failure == nil || !strings.Contains(r.Failure.Error, "cannot be used as a bare value") {
		t.Fatalf("expected bare recipe value rejection, got: %+v", r.Failure)
	}

	// Effects committed inside a recipe propagate to FailureReceipt on mid-recipe failure.
	rEff := ev.EvalCellWithCwd(ctx, `
fn write_then_fail(t, p) {
  w = t.write(p, "written")
  t.read("/does/not/exist/recipe")
}
out = write_then_fail(local, "created.txt")
`, dir)
	if rEff.Failure == nil || len(rEff.Failure.EffectsCommitted) != 1 {
		t.Fatalf("expected 1 committed effect from failing recipe, got: %+v", rEff.Failure)
	}
}

func TestExecStdoutStderrViewsAndJobTailStream(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
out = @ro local.sh("echo '{\"ok\":true}'; echo 'warn: noisy stderr' >&2")
parsed = json(out.stdout)
err_lines = out.stderr
parsed | emit
err_lines | emit
`)
	if res.Failure != nil {
		t.Fatalf("stdout/stderr cell failed: %s", res.Failure.Format())
	}
	if !strings.Contains(res.Receipts[0], "stderr=1") {
		t.Fatalf("expected stderr=1 hint in receipt, got: %s", res.Receipts[0])
	}
	if !strings.Contains(res.Emits[0].Text, "ok: true") {
		t.Fatalf("expected clean JSON parsed from out.stdout, got: %q", res.Emits[0].Text)
	}
	if res.Emits[1].Text != "warn: noisy stderr" {
		t.Fatalf("expected stderr line, got: %q", res.Emits[1].Text)
	}

	// Non-exec Lines handle rejects .stderr cleanly.
	tmp := filepath.Join(t.TempDir(), "plain.txt")
	_ = os.WriteFile(tmp, []byte("hello\n"), 0o644)
	rBad := ev.EvalCell(ctx, `
f = local.read("`+tmp+`")
f.stderr | emit
`)
	if rBad.Failure == nil || !strings.Contains(rBad.Failure.Error, "non-exec Lines") {
		t.Fatalf("expected error accessing .stderr on read() handle, got: %+v", rBad.Failure)
	}

	// Detached job supports stream="stdout" and stream="stderr" in job.tail().
	rJob := ev.EvalCell(ctx, `
job = @ro local.run("echo out_line; echo err_line >&2")
w = job.wait(3s)
job.tail(10, stream="stdout") | emit
job.tail(10, stream="stderr") | emit
`)
	if rJob.Failure != nil {
		t.Fatalf("job.tail stream cell failed: %s", rJob.Failure.Format())
	}
	if rJob.Emits[0].Text != "out_line" || rJob.Emits[1].Text != "err_line" {
		t.Fatalf("unexpected job.tail stream emits: %+v", rJob.Emits)
	}
}

func TestStructuralReceiptPeeksAndPeekBuiltin(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "f1.txt"), []byte("hi\n"), 0o644)

	res := ev.EvalCellWithCwd(ctx, `
tbl = local.ls(".")
rec = { service: "billing", mem_mb: 2048 }
short = "ready"
logs = @ro local.sh("seq 1 20") | peek 2
logs | count | emit
`, dir)
	if res.Failure != nil {
		t.Fatalf("peek test failed: %s", res.Failure.Format())
	}
	if !strings.Contains(res.Receipts[0], "Table(1 rows: name, type, size, mode)") {
		t.Fatalf("expected inline table columns in receipt, got: %s", res.Receipts[0])
	}
	if !strings.Contains(res.Receipts[1], "Record(2 fields: service, mem_mb)") {
		t.Fatalf("expected inline record keys in receipt, got: %s", res.Receipts[1])
	}
	if !strings.Contains(res.Receipts[2], `String(5 B: "ready")`) {
		t.Fatalf("expected inline short string in receipt, got: %s", res.Receipts[2])
	}
	if !strings.Contains(res.Receipts[3], "logs: Lines(20 lines,") || !strings.Contains(res.Receipts[3], "@readonly") {
		t.Fatalf("expected full 20-line @readonly handle bound in L2, got: %s", res.Receipts[3])
	}
	if len(res.Emits) != 2 {
		t.Fatalf("expected 2 emits (peek + count), got %d", len(res.Emits))
	}
	if !strings.Contains(res.Emits[0].Text, "1\n2\n... (16 lines omitted; 20 total) ...\n19\n20") {
		t.Fatalf("unexpected peek preview: %q", res.Emits[0].Text)
	}
	if res.Emits[1].Text != "20" {
		t.Fatalf("expected full 20 lines retained in L2 after peek, got: %q", res.Emits[1].Text)
	}
}

func TestStreamCombinatorsWaitAllWaitAnyMerge(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
cmds = ["echo alpha_done", "echo beta_out; echo beta_warn >&2"]
jobs = cmds | map c => @ro local.run(c)
summary = wait_all(jobs, timeout=5s)
combined = merge(jobs, tail=20)
summary | emit
combined | emit
`)
	if res.Failure != nil {
		t.Fatalf("wait_all/merge cell failed: %s", res.Failure.Format())
	}
	if !strings.Contains(res.Emits[0].Text, "alpha_done") || !strings.Contains(res.Emits[0].Text, "exited") {
		t.Fatalf("unexpected wait_all table: %q", res.Emits[0].Text)
	}
	if !strings.Contains(res.Emits[1].Text, "alpha_done") || !strings.Contains(res.Emits[1].Text, ":err] beta_warn") {
		t.Fatalf("unexpected merge output: %q", res.Emits[1].Text)
	}

	// wait_any races two live jobs and wakes on the first pattern match.
	resRace := ev.EvalCell(ctx, `
slow = @ro local.run("sleep 3; echo SLOW_READY")
fast = @ro local.run("sleep 0.05; echo FAST_READY port=9000; sleep 3")
winner = wait_any(slow, fast, pattern="READY", timeout=3s)
winner | emit
k1 = slow.kill()
k2 = fast.kill()
`)
	if resRace.Failure != nil {
		t.Fatalf("wait_any race cell failed: %s", resRace.Failure.Format())
	}
	if !strings.Contains(resRace.Emits[0].Text, "matched: true") || !strings.Contains(resRace.Emits[0].Text, "FAST_READY") {
		t.Fatalf("expected fast job to win wait_any, got: %q", resRace.Emits[0].Text)
	}
}

func TestChapterCompactionSummaryIDsAndRollup(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	ev.EvalCell(ctx, `a0 = @ro local.sh("echo zero")`) // turn 1
	ev.EvalCell(ctx, `a = @ro local.sh("echo one")`)   // turn 2
	ev.EvalCell(ctx, `b = @ro local.sh("echo two")`)   // turn 3

	// Turn 4: default compact("...") covers turns 1..3 -> s1.
	c1 := ev.EvalCell(ctx, `s1 = compact("chapter 1 done"); s1 | emit`)
	if c1.Failure != nil || len(c1.Compactions) != 1 {
		t.Fatalf("s1 compact failed: %+v %+v", c1.Failure, c1.Compactions)
	}
	if c1.Compactions[0].ID != "s1" || c1.Compactions[0].FromTurn != 1 || c1.Compactions[0].ToTurn != 3 || c1.Compactions[0].FromSummary != "" {
		t.Fatalf("unexpected s1 record: %+v", c1.Compactions[0])
	}

	ev.EvalCell(ctx, `c = @ro local.sh("echo three")`) // turn 5

	// Turn 6: default compact("...") starts strictly after s1 (turns 4..5) -> s2.
	c2 := ev.EvalCell(ctx, `s2 = compact("chapter 2 done")`)
	if c2.Failure != nil || len(c2.Compactions) != 1 {
		t.Fatalf("s2 compact failed: %+v", c2.Failure)
	}
	if c2.Compactions[0].ID != "s2" || c2.Compactions[0].FromTurn != 4 || c2.Compactions[0].ToTurn != 5 || c2.Compactions[0].FromSummary != "" {
		t.Fatalf("unexpected s2 record: %+v", c2.Compactions[0])
	}

	ev.EvalCell(ctx, `d = @ro local.sh("echo four")`) // turn 7

	// Turn 8: compact("...", from="s2") rolls up s2..before turn 8 (turns 4..7) -> s3, keeping s1 untouched.
	c3 := ev.EvalCell(ctx, `s3 = compact("chapters 2+3 rolled up", from="s2"); l3.summaries() | emit`)
	if c3.Failure != nil || len(c3.Compactions) != 1 {
		t.Fatalf("s3 rollup compact failed: %+v", c3.Failure)
	}
	if c3.Compactions[0].ID != "s3" || c3.Compactions[0].FromSummary != "s2" || c3.Compactions[0].FromTurn != 4 || c3.Compactions[0].ToTurn != 7 {
		t.Fatalf("unexpected s3 record: %+v", c3.Compactions[0])
	}
	if len(c3.Emits) != 1 || !strings.Contains(c3.Emits[0].Text, "s1") || !strings.Contains(c3.Emits[0].Text, "s3") {
		t.Fatalf("unexpected l3.summaries() emit: %+v", c3.Emits)
	}

	// Unknown summary ID fails cleanly with available IDs.
	bad := ev.EvalCell(ctx, `x = compact("nope", from="s99")`)
	if bad.Failure == nil || !strings.Contains(bad.Failure.Error, "s1, s2, s3") {
		t.Fatalf("expected unknown summary error listing s1, s2, s3, got: %+v", bad.Failure)
	}

	// Verify @irreversible escalation logs @irreversible in l2.effects().
	irPath := filepath.Join(t.TempDir(), "perm.txt")
	resIr := ev.EvalCell(ctx, `
w = @irreversible local.write("`+irPath+`", "permanent")
l2.effects() | emit
`)
	if resIr.Failure != nil || !strings.Contains(resIr.Receipts[0], "@irreversible") || !strings.Contains(resIr.Emits[0].Text, "@irreversible") {
		t.Fatalf("expected @irreversible effect in receipt and l2.effects(): receipts=%v emits=%+v err=%+v", resIr.Receipts, resIr.Emits, resIr.Failure)
	}
}

func TestTargetTools(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	beforeEff := len(ev.Store.ListEffects())
	res := ev.EvalCell(ctx, `
t = local.tools()
t | emit
`)
	if res.Failure != nil {
		t.Fatalf("local.tools() failed: %s", res.Failure.Format())
	}
	if len(ev.Store.ListEffects()) != beforeEff {
		t.Fatalf("local.tools() must be @readonly and not log effects")
	}
	if !strings.Contains(res.Receipts[0], "Table(") || !strings.Contains(res.Receipts[0], "name, path") || !strings.Contains(res.Receipts[0], "@readonly") {
		t.Fatalf("unexpected tools receipt: %s", res.Receipts[0])
	}
	if len(res.Emits) != 1 || !strings.Contains(res.Emits[0].Text, "git") {
		t.Fatalf("expected git in local.tools() output, got: %+v", res.Emits)
	}
}

func TestCsvTsvAndCountBy(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
raw_csv = """
id,service,ms
007,auth,120
008,api,45
009,auth,310
010,"billing,core",250
"""
tbl = csv(raw_csv)
slow = tbl | where ms > 100 | sort ms desc
by_svc = tbl | count_by service
slow | emit
by_svc | emit

raw_tsv = "k\tv\nalpha\t2\nbeta\t10\n"
tsv_tbl = tsv(raw_tsv) | where v > 5
tsv_tbl | emit

levels = ["warn", "err", "warn", "info", "err", "warn"]
levels | count_by | emit
`)
	if res.Failure != nil {
		t.Fatalf("csv/tsv/count_by failed: %s", res.Failure.Format())
	}
	if len(res.Emits) != 4 {
		t.Fatalf("expected 4 emits, got %d", len(res.Emits))
	}
	// Leading-zero ID "007" stays String, quoted comma parses intact, numeric sort puts 310 first.
	if !strings.Contains(res.Emits[0].Text, "009") || !strings.Contains(res.Emits[0].Text, "billing,core") || !strings.Contains(res.Emits[0].Text, "007") || strings.Contains(res.Emits[0].Text, "008") {
		t.Fatalf("unexpected csv slow table: %q", res.Emits[0].Text)
	}
	if !strings.Contains(res.Emits[1].Text, "auth") || !strings.Contains(res.Emits[1].Text, "2") {
		t.Fatalf("unexpected count_by table: %q", res.Emits[1].Text)
	}
	if !strings.Contains(res.Emits[2].Text, "beta") || strings.Contains(res.Emits[2].Text, "alpha") {
		t.Fatalf("unexpected tsv table: %q", res.Emits[2].Text)
	}
	if !strings.Contains(res.Emits[3].Text, "warn") || !strings.Contains(res.Emits[3].Text, "3") {
		t.Fatalf("unexpected list count_by: %q", res.Emits[3].Text)
	}

	// Preflight hint for group_by -> count_by.
	h := ev.EvalCell(ctx, `tbl | group_by service`)
	if h.Failure == nil || !strings.Contains(h.Failure.Error, `did you mean "count_by"`) {
		t.Fatalf("expected count_by hint for group_by, got: %+v", h.Failure)
	}
}

func TestBraceGlobLinesStartLineEmitSalvageNestedAndNanJSON(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.py"), []byte("line1\nbet_py\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b.md"), []byte("bet_md\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "c.rs"), []byte("bet_rs\n"), 0o644)

	var sb strings.Builder
	for i := 1; i <= 10; i++ {
		sb.WriteString("row_")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteByte('\n')
	}
	_ = os.WriteFile(filepath.Join(dir, "ten.txt"), []byte(sb.String()), 0o644)

	ev := newTestEval(t)
	ctx := context.Background()

	// 1. Brace expansion in local.grep and local.glob.
	res1 := ev.EvalCellWithCwd(ctx, `
gh = local.grep("bet_", glob="*.{py,md}") | sort path
gf = local.glob("*.{py,md}") | sort path
gh | emit
gf | emit
`, dir)
	if res1.Failure != nil {
		t.Fatalf("brace glob/grep failed: %s", res1.Failure.Format())
	}
	if !strings.Contains(res1.Emits[0].Text, "a.py") || !strings.Contains(res1.Emits[0].Text, "b.md") || strings.Contains(res1.Emits[0].Text, "c.rs") {
		t.Fatalf("unexpected brace grep output: %q", res1.Emits[0].Text)
	}
	if !strings.Contains(res1.Emits[1].Text, "a.py") || !strings.Contains(res1.Emits[1].Text, "b.md") || strings.Contains(res1.Emits[1].Text, "c.rs") {
		t.Fatalf("unexpected brace glob output: %q", res1.Emits[1].Text)
	}

	// 2. Lines StartLine preservation across slices, tail, nl, and numbered grep.
	res2 := ev.EvalCellWithCwd(ctx, `
f = local.read("ten.txt")
f[3:6] | nl | emit
f | tail 2 | nl | emit
f[5:10] | grep "row_8" numbered=true | emit
`, dir)
	if res2.Failure != nil {
		t.Fatalf("StartLine test failed: %s", res2.Failure.Format())
	}
	if res2.Emits[0].Text != "4: row_4\n5: row_5\n6: row_6" {
		t.Fatalf("expected 4..6 line numbers on slice | nl, got: %q", res2.Emits[0].Text)
	}
	if res2.Emits[1].Text != "9: row_9\n10: row_10" {
		t.Fatalf("expected 9..10 line numbers on tail 2 | nl, got: %q", res2.Emits[1].Text)
	}
	if res2.Emits[2].Text != "8: row_8" {
		t.Fatalf("expected line 8 on sliced numbered grep, got: %q", res2.Emits[2].Text)
	}

	// 3. x = expr | emit salvages x on byte cap error and reports exact bytes.
	res3 := ev.EvalCellWithCwd(ctx, `big = local.read("ten.txt") | emit 10`, dir)
	if res3.Failure == nil {
		t.Fatalf("expected emit cap failure")
	}
	if _, ok := res3.Failure.SalvagedHandles["big"]; !ok {
		t.Fatalf("expected big to be salvaged on emit cap failure, got: %+v", res3.Failure.SalvagedHandles)
	}
	if !strings.Contains(res3.Failure.Error, "B (exceeds max_bytes=10 B)") {
		t.Fatalf("expected exact byte count in emit cap error, got: %s", res3.Failure.Error)
	}
	// Follow-up slice of salvaged handle works without re-reading.
	res3b := ev.EvalCellWithCwd(ctx, `big | head 1 | emit`, dir)
	if res3b.Failure != nil || res3b.Emits[0].Text != "row_1" {
		t.Fatalf("expected salvaged handle big to be usable, got: %+v %+v", res3b.Emits, res3b.Failure)
	}

	// 4. Nested Record/List emit expansion.
	res4 := ev.EvalCellWithCwd(ctx, `
nested = { items: [{ k: "a", n: 1 }, { k: "b", n: 2 }], meta: { ok: true, tags: ["x", "y"] } }
nested | emit
`, dir)
	if res4.Failure != nil {
		t.Fatalf("nested emit failed: %s", res4.Failure.Format())
	}
	if strings.Contains(res4.Emits[0].Text, "List(2 items)") || strings.Contains(res4.Emits[0].Text, "Record(") {
		t.Fatalf("expected nested record/list to expand on emit, got:\n%s", res4.Emits[0].Text)
	}
	if !strings.Contains(res4.Emits[0].Text, "k: a, n: 1") || !strings.Contains(res4.Emits[0].Text, "tags: [x, y]") {
		t.Fatalf("unexpected nested emit output:\n%s", res4.Emits[0].Text)
	}

	// 5. Python NaN / Infinity in json() and jsonl() (preserving quoted "NaN").
	res5 := ev.EvalCellWithCwd(ctx, `
raw = "{\"step\": 50, \"ctx_gain\": NaN, \"pos_inf\": Infinity, \"neg_inf\": -Infinity, \"label\": \"NaN\"}"
parsed = json(raw)
parsed | emit
jl = "{\"a\": 1, \"b\": NaN}\n{\"a\": 2, \"b\": 3.5}"
jlt = jsonl(jl)
jlt | emit
`, dir)
	if res5.Failure != nil {
		t.Fatalf("NaN JSON parse failed: %s", res5.Failure.Format())
	}
	if !strings.Contains(res5.Emits[0].Text, "ctx_gain: null") || !strings.Contains(res5.Emits[0].Text, "label: NaN") || !strings.Contains(res5.Emits[0].Text, "neg_inf: null") {
		t.Fatalf("unexpected NaN json projection: %s", res5.Emits[0].Text)
	}
	if !strings.Contains(res5.Emits[1].Text, "3.5") || !strings.Contains(res5.Emits[1].Text, "null") {
		t.Fatalf("unexpected NaN jsonl table: %s", res5.Emits[1].Text)
	}
}

func TestDecoderConstructorsAndMapCallable(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "svc-a.json"), []byte(`{"name":"svc-a","mem":4096,"hc":false}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "svc-b.json"), []byte(`{"name":"svc-b","mem":1024,"hc":false}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "svc-c.json"), []byte(`{"name":"svc-c","mem":8192,"hc":false}`), 0o644)

	// 1. Both `map f => json(local.read(f.path))` and `map f => local.read(f.path) | map json`
	//    auto-promote homogeneous JSON objects into a queryable Table, and point-free `| map <fn>` works.
	res := ev.EvalCellWithCwd(ctx, `
files = local.glob("*.json")
via_lambda = files | map f => json(local.read(f.path)) | where mem > 2048 | sort mem desc | emit
via_pointfree = files | map f => local.read(f.path) | map json | where mem > 2048 | sort mem desc | emit
fn get_name(r) { r.name }
names = via_pointfree | map get_name | lines | emit
exec_ro = json(@ro local.sh("echo '{\"v\":42}'")) | emit
exec_ro2 = @ro json(local.sh("echo '{\"v\":99}'")) | emit
`, dir)
	if res.Failure != nil {
		t.Fatalf("constructor + map callable cell failed: %s", res.Failure.Format())
	}
	if len(res.Emits) != 5 {
		t.Fatalf("expected 5 emits, got %d", len(res.Emits))
	}
	if res.Emits[0].Text != res.Emits[1].Text || !strings.Contains(res.Emits[0].Text, "svc-c") || !strings.Contains(res.Emits[0].Text, "svc-a") || strings.Contains(res.Emits[0].Text, "svc-b") {
		t.Fatalf("unexpected mapped json tables:\nlambda:\n%s\npointfree:\n%s", res.Emits[0].Text, res.Emits[1].Text)
	}
	if res.Emits[2].Text != "svc-c\nsvc-a" {
		t.Fatalf("unexpected recipe-mapped names: %q", res.Emits[2].Text)
	}
	if !strings.Contains(res.Emits[3].Text, "v: 42") || !strings.Contains(res.Emits[4].Text, "v: 99") {
		t.Fatalf("unexpected exec json outputs: %q / %q", res.Emits[3].Text, res.Emits[4].Text)
	}
	if len(ev.Store.ListEffects()) != 0 {
		t.Fatalf("expected 0 committed effects for @ro json(local.sh(...)), got %d", len(ev.Store.ListEffects()))
	}

	// 2. Preflight single-fix diagnostics for removed pipe verbs and type mismatches.
	cases := []struct {
		code string
		want string
	}{
		{`r = local.read("svc-a.json") | json`, "json is a constructor, not a pipe verb; use `json(x)`"},
		{`r = files | map f => local.read(f.path) | json`, "json is a constructor, not a pipe verb; use `| map json` or `map x => json(...)`"},
		{`raws = files | map f => local.read(f.path); r = json(raws)`, "json() expects Lines, String, or Blob, got List; use `| map json` to parse each item"},
		{`r = json(files)`, "json() expects Lines, String, or Blob, got Table"},
		{`r = files | map json`, "json() expects Lines, String, or Blob items, got Record (from Table)"},
		{`r = @ro json(local.write("x.json", "{}"))`, `cannot annotate mutating method "write" with @ro`},
	}
	for _, tc := range cases {
		got := ev.EvalCellWithCwd(ctx, tc.code, dir)
		if got.Failure == nil || !strings.Contains(got.Failure.Error, tc.want) {
			t.Fatalf("for %q expected error containing %q, got: %+v", tc.code, tc.want, got.Failure)
		}
	}
}

func TestExplicitShellMethodsAndPreflight(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	// local.bash supports bashisms like [[ ... ]].
	resBash := ev.EvalCell(ctx, `@ro local.bash("[[ 2 -gt 1 ]] && echo bash_ok") | emit`)
	if resBash.Failure != nil || len(resBash.Emits) != 1 || resBash.Emits[0].Text != "bash_ok" {
		t.Fatalf("expected bash_ok, got failure=%+v emits=%+v", resBash.Failure, resBash.Emits)
	}

	// local.exec hints the explicit shell methods.
	resExec := ev.EvalCell(ctx, `local.exec("echo hi")`)
	if resExec.Failure == nil || !strings.Contains(resExec.Failure.Error, "sh(...), bash(...), or zsh(...)") {
		t.Fatalf("expected exec hint, got: %+v", resExec.Failure)
	}

	// Preflight rejects an uninstalled shell using the caller's PATH.
	binOnlySh := t.TempDir()
	if err := os.Symlink("/bin/sh", filepath.Join(binOnlySh, "sh")); err != nil {
		t.Fatal(err)
	}
	resMissing := ev.EvalCellWithOptions(ctx, `@ro local.zsh("echo nope")`, "", []string{"PATH=" + binOnlySh})
	if resMissing.Failure == nil || !strings.Contains(resMissing.Failure.Error, `shell "zsh" is not installed on local; available shells: sh`) {
		t.Fatalf("expected preflight unavailable shell diagnostic, got: %+v", resMissing.Failure)
	}
}

func TestModelHabitDiagnosticsAndSilentBugFixes(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	// Seed a Lines handle and a Table handle.
	setup := ev.EvalCell(ctx, `
x = @ro local.sh("echo hello")
tbl = local.ls(".")
`)
	if setup.Failure != nil {
		t.Fatalf("setup failed: %s", setup.Failure.Format())
	}

	cases := []struct {
		name string
		code string
		want string
	}{
		// Two silent wrong answers from review §3.6:
		{"Lines + String errors instead of joining receipt", `x + " plus footer"`, "cannot concatenate Lines with String"},
		{"String + Lines errors instead of joining receipt", `"prefix " + x`, "cannot concatenate Lines with String"},
		{"sort by size rejected with hint", `tbl | sort by size`, "do not write `by` in sort"},
		{"sort unknown column rejected", `tbl | sort nope`, `unknown sort column "nope"`},
		{"sort column on Lines rejected", `x | sort nope`, `sort on Lines does not take column "nope"`},

		// Model-habit hints table from review §3.6:
		{"len(x)", `len(x)`, "x | count"},
		{"x.head(1)", `x.head(1)`, "x | head"},
		{"x.count()", `x.count()`, "x | count"},
		{"| print", `x | print`, `did you mean "emit"`},
		{"str(x)", `str(x)`, "x | emit"},
		{"where with and", `x | where line contains "h" and line contains "o"`, "use '&&' instead of 'and'"},
		{"where with or", `x | where line contains "h" or line contains "z"`, "use '||' instead of 'or'"},
		{"for loop", `for l in x { l }`, "| map x =>"},
		{"import json", `import json`, "built in"},
		{"bare ls", `ls`, "local.ls()"},
		{"local.append", `local.append("a", "b")`, "read + edit/write"},
		{"local.exists", `local.exists("a")`, "local.glob"},
	}

	for _, tc := range cases {
		res := ev.EvalCell(ctx, tc.code)
		if res.Failure == nil || !strings.Contains(res.Failure.Error, tc.want) {
			t.Fatalf("%s (%q): expected error containing %q, got failure=%+v emits=%+v", tc.name, tc.code, tc.want, res.Failure, res.Emits)
		}
	}
}
