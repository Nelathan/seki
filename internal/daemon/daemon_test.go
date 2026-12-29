package daemon_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nelathan/seki/internal/daemon"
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
