package daemon_test

import (
	"context"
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

	if _, err := daemon.Send(sock, daemon.Request{Method: "shutdown"}); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("daemon Serve returned error: %v", err)
	}
}
