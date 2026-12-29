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

func TestNonZeroExitSalvagesOutputAndTail(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
host = local()
out = host.exec("echo line1; echo fatal boom >&2; exit 3")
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
	res2 := ev.EvalCell(ctx, `emit(out)`)
	if res2.Failure != nil || len(res2.Emits) != 1 || !strings.Contains(res2.Emits[0].Text, "fatal boom") {
		t.Fatalf("could not emit salvaged non-zero output: %+v %+v", res2.Emits, res2.Failure)
	}
}

func TestSlicingLineNumbersNotOpsAndPreflightKwargs(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
host = local()
txt = host.exec("printf 'alpha\nbeta\ngamma\ndelta\nepsilon\n'", effect="@readonly")
s1 = txt[1:3]
s2 = txt | grep "gamma" numbered=true
s3 = txt | where line not contains "a"
emit(s1)
emit(s2)
emit(s3)
emit(txt | head 2 | tail 1)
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

	// Invalid effect= must fail AT PREFLIGHT before running earlier statements.
	resBad := ev.EvalCell(ctx, `
x = host.exec("echo nope", effect="@bogus")
`)
	if resBad.Failure == nil || !strings.Contains(resBad.Failure.Error, "preflight") || !strings.Contains(resBad.Failure.Error, "invalid effect") {
		t.Fatalf("expected preflight error for invalid effect, got: %+v", resBad.Failure)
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
root = local()
sub = root.cd("nested")
f = sub.read("hello.txt")
emit(f[-1])
emit(f[-2:])
tri = """
line "a"
line 'b'
"""
raw = r"""C:\path\n\t"""
bt = `+"`backtick\nraw\\n`"+`
emit(tri)
emit(raw)
emit(bt)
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
host = local()
e_bad = host.edit("app.go", "return 1", "return 2")
`, dir)
	if resAmb.Failure == nil || !strings.Contains(resAmb.Failure.Error, "lines 3, 4") {
		t.Fatalf("expected ambiguity error with lines 3, 4, got: %+v", resAmb.Failure)
	}

	// 2. dry_run=true returns diff without modifying file or logging effect.
	effBefore := len(ev.Store.ListEffects())
	resDry := ev.EvalCellWithCwd(ctx, `
d = host.edit("app.go", "func a() int { return 1 }", "func a() int { return 10 }", dry_run=true)
emit(d)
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
e_fail = host.edit("app.go", [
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
e_ok = host.edit("app.go", [
  { old: "func a() int { return 1 }", new: "// updated\nfunc a() int { return 10 }" },
  { old: "func b() int { return 1 }", new: "func b() int { return 20 }" }
])
emit(e_ok)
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
host = local()
hits = host.grep("NEEDLE", glob="*.go")
zero = host.grep("NO_SUCH_TOKEN")
fail_ok = host.exec("echo failed_test; exit 2", effect="@readonly", allow_fail=true)
emit(hits)
emit(zero | count)
emit(fail_ok)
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
	if res.Emits[2].Text != "failed_test" || !strings.Contains(res.Receipts[3], "exit=2") {
		t.Fatalf("unexpected allow_fail output/receipt: emit=%q receipt=%q", res.Emits[2].Text, res.Receipts[3])
	}

	// Pipe grep context + jsonl + job.wait_for
	res2 := ev.EvalCellWithCwd(ctx, `
log = host.exec("printf 'a\nERR1\nb\nc\nd\nERR2\ne\n'", effect="@readonly")
ctx_hits = log | grep "ERR" context=1 numbered=true
emit(ctx_hits)

jl = host.exec("printf '{\"name\":\"alpha\",\"n\":1}\n{\"name\":\"beta\",\"n\":5}\n'", effect="@readonly")
tbl = jl | jsonl | where n > 2 | select name
emit(tbl)

job = host.run("echo boot; sleep 0.05; echo SERVER_READY port=8080; sleep 2", effect="@readonly")
w = job.wait_for("SERVER_READY", timeout="3s")
emit(w)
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
	h1 := ev.EvalCell(ctx, `x = host.search("foo")`)
	if h1.Failure == nil || !strings.Contains(h1.Failure.Error, `did you mean "grep"`) {
		t.Fatalf("expected did-you-mean grep hint, got: %+v", h1.Failure)
	}
	h2 := ev.EvalCell(ctx, `y = log | filter line contains "a"`)
	if h2.Failure == nil || !strings.Contains(h2.Failure.Error, `did you mean "where"`) {
		t.Fatalf("expected did-you-mean where hint, got: %+v", h2.Failure)
	}
	h3 := ev.EvalCell(ctx, `print(log)`)
	if h3.Failure == nil || !strings.Contains(h3.Failure.Error, `did you mean emit`) {
		t.Fatalf("expected did-you-mean emit hint, got: %+v", h3.Failure)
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
host = local()
files = host.ls(".")
txts = files | where r => r.type == "file" && r.name matches "\\.txt$"
short_txts = files | where type == "file" && name not contains "skip"
counts = txts | map f => { name: f.name, lines: (host.read(f.name) | count), doubled: f.size * 2 - 1 } | sort lines desc
names = counts | map r => "file:" + r.name | lines
emit(counts)
emit(names)
emit(short_txts | count)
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
run_all = targets | each name => (name == "ok.txt" && host.write(name, "hi") != None || fail("stopped at " + name))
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
emit(evens)
emit(sliced)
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
host = local()
fn file_stat(t, name) {
  lines = t.read(name)
  { file: name, n: (lines | count) }
}
`, dir)
	if r1.Failure != nil {
		t.Fatalf("defining fn failed: %s", r1.Failure.Format())
	}
	if len(r1.Receipts) != 2 || !strings.Contains(r1.Receipts[1], "file_stat: fn(t, name)") {
		t.Fatalf("unexpected fn receipt: %v", r1.Receipts)
	}
	rec, ok := ev.Store.GetRecipe("file_stat")
	if !ok || !strings.Contains(rec.Source, "fn file_stat(t, name)") {
		t.Fatalf("expected verbatim Source stored on RecipeEntry, got: %+v", rec)
	}

	// Turn 2: call recipe directly and inside | map, and verify handles() lists it.
	r2 := ev.EvalCellWithCwd(ctx, `
files = host.ls(".") | where type == "file"
stats = files | map f => file_stat(host, f.name) | sort n desc
single = file_stat(host, "x.txt")
emit(stats)
emit(single)
emit(handles())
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
		t.Fatalf("expected handles() to list recipe, got: %q", r2.Emits[2].Text)
	}

	// Preflight checks: immutability, arity, and bare recipe value rejection.
	if r := ev.EvalCell(ctx, `fn file_stat(a) { a }`); r.Failure == nil || !strings.Contains(r.Failure.Error, "immutable") {
		t.Fatalf("expected immutability error on fn redefinition, got: %+v", r.Failure)
	}
	if r := ev.EvalCell(ctx, `bad = file_stat(host)`); r.Failure == nil || !strings.Contains(r.Failure.Error, "expects 2 argument") {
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
out = write_then_fail(host, "created.txt")
`, dir)
	if rEff.Failure == nil || len(rEff.Failure.EffectsCommitted) != 1 {
		t.Fatalf("expected 1 committed effect from failing recipe, got: %+v", rEff.Failure)
	}
}

func TestExecStdoutStderrViewsAndJobTailStream(t *testing.T) {
	ev := newTestEval(t)
	ctx := context.Background()

	res := ev.EvalCell(ctx, `
host = local()
out = host.exec("echo '{\"ok\":true}'; echo 'warn: noisy stderr' >&2", effect="@readonly")
parsed = out.stdout | json
err_lines = out.stderr
emit(parsed)
emit(err_lines)
`)
	if res.Failure != nil {
		t.Fatalf("stdout/stderr cell failed: %s", res.Failure.Format())
	}
	if !strings.Contains(res.Receipts[1], "stderr=1") {
		t.Fatalf("expected stderr=1 hint in receipt, got: %s", res.Receipts[1])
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
f = host.read("`+tmp+`")
emit(f.stderr)
`)
	if rBad.Failure == nil || !strings.Contains(rBad.Failure.Error, "non-exec Lines") {
		t.Fatalf("expected error accessing .stderr on read() handle, got: %+v", rBad.Failure)
	}

	// Detached job supports stream="stdout" and stream="stderr" in job.tail().
	rJob := ev.EvalCell(ctx, `
job = host.run("echo out_line; echo err_line >&2", effect="@readonly")
w = job.wait("3s")
emit(job.tail(10, stream="stdout"))
emit(job.tail(10, stream="stderr"))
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
host = local()
tbl = host.ls(".")
rec = { service: "billing", mem_mb: 2048 }
short = "ready"
logs = peek(host.exec("seq 1 20", effect="@readonly"), 2)
emit(logs | count)
`, dir)
	if res.Failure != nil {
		t.Fatalf("peek test failed: %s", res.Failure.Format())
	}
	if !strings.Contains(res.Receipts[1], "Table(1 rows: name, type, size, mode)") {
		t.Fatalf("expected inline table columns in receipt, got: %s", res.Receipts[1])
	}
	if !strings.Contains(res.Receipts[2], "Record(2 fields: service, mem_mb)") {
		t.Fatalf("expected inline record keys in receipt, got: %s", res.Receipts[2])
	}
	if !strings.Contains(res.Receipts[3], `String(5 B: "ready")`) {
		t.Fatalf("expected inline short string in receipt, got: %s", res.Receipts[3])
	}
	if !strings.Contains(res.Receipts[4], "logs: Lines(20 lines,") {
		t.Fatalf("expected full 20-line handle bound in L2, got: %s", res.Receipts[4])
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
host = local()
cmds = ["echo alpha_done", "echo beta_out; echo beta_warn >&2"]
jobs = cmds | map c => host.run(c, effect="@readonly")
summary = wait_all(jobs, timeout="5s")
combined = merge(jobs, tail=20)
emit(summary)
emit(combined)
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
slow = host.run("sleep 3; echo SLOW_READY", effect="@readonly")
fast = host.run("sleep 0.05; echo FAST_READY port=9000; sleep 3", effect="@readonly")
winner = wait_any(slow, fast, pattern="READY", timeout="3s")
emit(winner)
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

	ev.EvalCell(ctx, `host = local()`)                                // turn 1
	ev.EvalCell(ctx, `a = host.exec("echo one", effect="@readonly")`) // turn 2
	ev.EvalCell(ctx, `b = host.exec("echo two", effect="@readonly")`) // turn 3

	// Turn 4: default compact("...") covers turns 1..3 -> s1.
	c1 := ev.EvalCell(ctx, `s1 = compact("chapter 1 done"); emit(s1)`)
	if c1.Failure != nil || len(c1.Compactions) != 1 {
		t.Fatalf("s1 compact failed: %+v %+v", c1.Failure, c1.Compactions)
	}
	if c1.Compactions[0].ID != "s1" || c1.Compactions[0].FromTurn != 1 || c1.Compactions[0].ToTurn != 3 || c1.Compactions[0].FromSummary != "" {
		t.Fatalf("unexpected s1 record: %+v", c1.Compactions[0])
	}

	ev.EvalCell(ctx, `c = host.exec("echo three", effect="@readonly")`) // turn 5

	// Turn 6: default compact("...") starts strictly after s1 (turns 4..5) -> s2.
	c2 := ev.EvalCell(ctx, `s2 = compact("chapter 2 done")`)
	if c2.Failure != nil || len(c2.Compactions) != 1 {
		t.Fatalf("s2 compact failed: %+v", c2.Failure)
	}
	if c2.Compactions[0].ID != "s2" || c2.Compactions[0].FromTurn != 4 || c2.Compactions[0].ToTurn != 5 || c2.Compactions[0].FromSummary != "" {
		t.Fatalf("unexpected s2 record: %+v", c2.Compactions[0])
	}

	ev.EvalCell(ctx, `d = host.exec("echo four", effect="@readonly")`) // turn 7

	// Turn 8: compact("...", from="s2") rolls up s2..before turn 8 (turns 4..7) -> s3, keeping s1 untouched.
	c3 := ev.EvalCell(ctx, `s3 = compact("chapters 2+3 rolled up", from="s2"); emit(l3.summaries())`)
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
}
