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
		Cell:    `host = local(); x = host.exec("printf 'a\nb\nc\n'")`,
	})
	if err != nil || !r1.OK {
		t.Fatalf("turn 1 failed: err=%v resp=%+v", err, r1)
	}

	// Second independent client call reuses L2 handle `x` from turn 1.
	r2, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "s1",
		Cell:    `emit(x | count)`,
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
		Cell:    `h = local(); emit(h.read("id.txt"))`,
	})
	if err != nil || !rA.OK || len(rA.Emits) != 1 || rA.Emits[0].Text != "from-A" {
		t.Fatalf("session A cwd failed: err=%v resp=%+v", err, rA)
	}
	rB, err := daemon.Send(sock, daemon.Request{
		Method:  "eval",
		Session: "sB",
		Cwd:     dirB,
		Cell:    `h = local(); emit(h.read("id.txt"))`,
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
host = local()
big = host.exec("seq 1 60; echo warn_from_stderr >&2", effect="@readonly")
fn last_line(x) {
  x | tail 1
}
c = compact(1, 1, "initial capture")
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
emit(big.stdout | count)
emit(big.stderr)
emit(last_line(big.stdout))
emit(l3.search("initial capture") | count)
`,
	})
	if err != nil || !r2.OK {
		t.Fatalf("daemon #2 resume eval failed: err=%v resp=%+v", err, r2)
	}
	if len(r2.Emits) != 4 {
		t.Fatalf("expected 4 emits after restart, got %d: %+v", len(r2.Emits), r2.Emits)
	}
	if r2.Emits[0].Text != "60" || r2.Emits[1].Text != "warn_from_stderr" || r2.Emits[2].Text != "60" || r2.Emits[3].Text != "1" {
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
