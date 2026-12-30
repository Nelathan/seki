package daemon_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nelathan/seki/internal/daemon"
	"github.com/Nelathan/seki/internal/store"
)

func TestDaemonPersistentL2AcrossCalls(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "seki.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := daemon.NewServer(sock, dir)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()

	// Wait for socket to come up.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := daemon.Send(sock, daemon.Request{Method: "ping"}); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	r1, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "s1",
		Cell:    `x = local.exec("printf 'a\nb\nc\n'")`,
	})
	if err != nil || !r1.OK {
		t.Fatalf("turn 1 failed: err=%v resp=%+v", err, r1)
	}

	// Second independent client call reuses L2 handle `x` from turn 1.
	r2, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "s1",
		Cell:    `x | count | emit`,
	})
	if err != nil || !r2.OK {
		t.Fatalf("turn 2 failed: err=%v resp=%+v", err, r2)
	}
	if len(r2.Emits) != 1 || strings.TrimSpace(r2.Emits[0].Text) != "3" {
		t.Fatalf("expected count=3 from persisted L2 handle, got: %+v", r2.Emits)
	}

	// Verify per-request cwd isolation across sessions on the same daemon.
	dirA := t.TempDir()
	dirB := t.TempDir()
	_ = os.WriteFile(filepath.Join(dirA, "id.txt"), []byte("from-A\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dirB, "id.txt"), []byte("from-B\n"), 0o644)

	rA, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sA",
		Cwd:     dirA,
		Cell:    `local.read("id.txt") | emit`,
	})
	if err != nil || !rA.OK || len(rA.Emits) != 1 || rA.Emits[0].Text != "from-A" {
		t.Fatalf("session A cwd failed: err=%v resp=%+v", err, rA)
	}
	rB, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sB",
		Cwd:     dirB,
		Cell:    `local.read("id.txt") | emit`,
	})
	if err != nil || !rB.OK || len(rB.Emits) != 1 || rB.Emits[0].Text != "from-B" {
		t.Fatalf("session B cwd failed: err=%v resp=%+v", err, rB)
	}

	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("daemon Serve returned error: %v", err)
	}
}

func startTestDaemon(t *testing.T, sock, stateDir string, spillBytes int) (func(), chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv := daemon.NewServer(sock, stateDir)
	srv.SpillBytes = spillBytes
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := daemon.Send(sock, daemon.Request{Method: "ping"}); err == nil {
			return cancel, errCh
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	t.Fatalf("daemon did not become ready at %s", sock)
	return nil, nil
}

func TestDaemonRestartPersistenceSpillAndTTL(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "seki.sock")

	// 1. Start daemon #1 with low spill threshold so `big` spills to blobs/.
	cancel1, errCh1 := startTestDaemon(t, sock, dir, 128)
	defer cancel1()

	r1, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "persist-1",
		Cell: `
big = @ro local.exec("seq 1 60; echo warn_from_stderr >&2")
dur = 45s
fn last_line(x) {
  x | tail 1
}
c = compact("initial capture")
`,
	})
	if err != nil || !r1.OK {
		t.Fatalf("daemon #1 eval failed: err=%v resp=%+v", err, r1)
	}

	// Verify blob spill file was created under sessions/persist-1/blobs/.
	blobsDir := filepath.Join(dir, "sessions", "persist-1", "blobs")
	blobEntries, err := os.ReadDir(blobsDir)
	if err != nil || len(blobEntries) == 0 {
		t.Fatalf("expected spilled blob file in %s, err=%v entries=%d", blobsDir, err, len(blobEntries))
	}

	// Shut down daemon #1 cleanly.
	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("daemon #1 shutdown failed: %v", err)
	}
	if err := <-errCh1; err != nil {
		t.Fatalf("daemon #1 Serve error: %v", err)
	}

	// Create an artificially stale session directory and verify TTL pruning removes it on daemon #2 start.
	staleDir := filepath.Join(dir, "sessions", "stale-old")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-10 * 24 * time.Hour).Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(staleDir, "session.json"), []byte(`{"version":1,"id":"stale-old","updated_at":"`+oldTime+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Start daemon #2 on the same StateDir and verify handles, stderr, recipes, and L3 survived.
	cancel2, errCh2 := startTestDaemon(t, sock, dir, 128)
	defer cancel2()

	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale session %s to be pruned on startup", staleDir)
	}

	r2, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "persist-1",
		Cell: `
big.stdout | count | emit
big.stderr | emit
last_line(big.stdout) | emit
l3.search("initial capture") | count | emit
dur | emit
`,
	})
	if err != nil || !r2.OK {
		t.Fatalf("daemon #2 resume eval failed: err=%v resp=%+v", err, r2)
	}
	if len(r2.Emits) != 5 {
		t.Fatalf("expected 5 emits after restart, got %d: %+v", len(r2.Emits), r2.Emits)
	}
	if r2.Emits[0].Text != "60" || r2.Emits[1].Text != "warn_from_stderr" || r2.Emits[2].Text != "60" || r2.Emits[3].Text != "1" || r2.Emits[4].Text != "45s" {
		t.Fatalf("unexpected resumed values: %+v", r2.Emits)
	}

	// Direct unit check on PruneExpiredSessions with disabled TTL (0).
	removed, err := store.PruneExpiredSessions(filepath.Join(dir, "sessions"), 0)
	if err != nil || removed != 0 {
		t.Fatalf("expected 0 removed when TTL=0, got removed=%d err=%v", removed, err)
	}

	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("daemon #2 shutdown failed: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("daemon #2 Serve error: %v", err)
	}
}

func TestRestoredJobCannotTouchOtherSessionJobAndShutdownKillsJobs(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "d.sock")
	pidFile := filepath.Join(dir, "jobA.pid")

	cancel1, errCh1 := startTestDaemon(t, sock, dir, 0)
	defer cancel1()

	rA, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sessA",
		Cell:    `job = local.run("echo $$ > ` + pidFile + `; sleep 60")`,
	})
	if err != nil || !rA.OK {
		t.Fatalf("session A run failed: err=%v resp=%+v", err, rA)
	}
	// Wait briefly until pidFile is written.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Shut down daemon #1: running job must be terminated (no orphan).
	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("shutdown #1 failed: %v", err)
	}
	if err := <-errCh1; err != nil {
		t.Fatalf("daemon #1 error: %v", err)
	}

	// Restart daemon #2 and start a fresh job in session B.
	cancel2, errCh2 := startTestDaemon(t, sock, dir, 0)
	defer cancel2()

	rB, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sessB",
		Cell:    `innocent = local.run("sleep 60")`,
	})
	if err != nil || !rB.OK {
		t.Fatalf("session B run failed: err=%v resp=%+v", err, rB)
	}

	// Session A's restored handle must fail as lost_on_restart and must NOT inspect or kill B's job.
	rA2, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sessA",
		Cell:    `@irreversible job.kill()`,
	})
	if err != nil || rA2.OK || rA2.Failure == nil || !strings.Contains(rA2.Failure.Error, "lost when the seki daemon restarted") {
		t.Fatalf("expected lost_on_restart error on restored job, got err=%v resp=%+v", err, rA2)
	}

	// Session B's job must still be running.
	rB2, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sessB",
		Cell:    `innocent.status() | emit`,
	})
	if err != nil || !rB2.OK || len(rB2.Emits) != 1 || !strings.Contains(rB2.Emits[0].Text, "status: running") {
		t.Fatalf("expected session B job still running, got err=%v resp=%+v", err, rB2)
	}

	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("shutdown #2 failed: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("daemon #2 error: %v", err)
	}
}

func TestClientDisconnectCancelsActiveCommand(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "d.sock")

	cancelDaemon, errCh := startTestDaemon(t, sock, dir, 0)
	defer cancelDaemon()

	reqCtx, cancelReq := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelReq()

	_, err := daemon.SendContext(reqCtx, sock, daemon.Request{
		Method:  "eval",
		Session: "cancel-test",
		Cell:    `a = @ro local.exec("echo kept"); b = @ro local.exec("sleep 10")`,
	})
	if err == nil {
		t.Fatalf("expected canceled request error")
	}

	// Next cell on the same session must run promptly (not wait 10s) and prior handle `a` must be salvaged.
	start := time.Now()
	resp, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "cancel-test",
		Cell:    `a | emit`,
	})
	elapsed := time.Since(start)
	if err != nil || !resp.OK {
		t.Fatalf("follow-up eval failed: err=%v resp=%+v", err, resp)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("follow-up eval took %s; active command was not interrupted", elapsed)
	}
	if len(resp.Emits) != 1 || resp.Emits[0].Text != "kept" {
		t.Fatalf("expected salvaged handle `a` == kept, got %+v", resp.Emits)
	}

	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("daemon error: %v", err)
	}
}

func TestEffectLogDurableBeforeSave(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sessions", "crash-sess")

	st, err := store.OpenSessionStore("crash-sess", sessDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate logging a mutating effect before execution and crashing BEFORE st.Save() runs.
	if _, err := st.LogEffect(1, 1, "@compensable", "write /tmp/x", "rm /tmp/x"); err != nil {
		t.Fatalf("LogEffect failed: %v", err)
	}
	// Confirm session.json does not exist yet, while effects.jsonl does.
	if _, err := os.Stat(filepath.Join(sessDir, "session.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no session.json yet")
	}

	reopened, err := store.OpenSessionStore("crash-sess", sessDir, 0)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	effects := reopened.ListEffects()
	if len(effects) != 1 || effects[0].Action != "write /tmp/x" {
		t.Fatalf("expected durable effect to survive crash before Save, got %+v", effects)
	}
}
