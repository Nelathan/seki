package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDaemonAsyncSubAgentsWaitRecallAndPersistence(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "daemon.sock")
	stateDir := filepath.Join(dir, "state")

	ctx, cancel := context.WithCancel(context.Background())
	srv := NewServer(sock, stateDir)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx) }()

	// Wait for socket.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Send(sock, Request{Method: "ping"}); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 1. Trunk binds input data and spawns two async agents in one cell.
	resp, err := Send(sock, Request{
		Method:  "eval",
		Session: "trunk1",
		Cwd:     dir,
		Cell: `
raw = "INFO ok\nERR oom1\nERR oom2" | lines
a1 = creature("find errors", inputs={ logs: raw })
a2 = fork("check hypothesis")
`,
	})
	if err != nil || !resp.OK {
		t.Fatalf("spawn cell failed: err=%v resp=%+v", err, resp)
	}
	if len(resp.Spawns) != 2 {
		t.Fatalf("expected 2 spawns, got %d", len(resp.Spawns))
	}
	sp1, sp2 := resp.Spawns[0], resp.Spawns[1]

	// 2. Start a concurrent wait_any([a1, a2]) in trunk to verify zero deadlock with agent_complete!
	waitCh := make(chan *Response, 1)
	go func() {
		wr, _ := Send(sock, Request{
			Method:  "eval",
			Session: "trunk1",
			Cwd:     dir,
			Cell:    `w = wait_any([a1, a2], timeout=5s); w.id | emit`,
		})
		waitCh <- wr
	}()
	time.Sleep(50 * time.Millisecond)

	// 3. Child a1 evaluates in its isolated L2 session and calls return_parent with export + template.
	childResp, err := Send(sock, Request{
		Method:  "eval",
		Session: sp1.ChildSession,
		Cwd:     dir,
		Cell: `
errs = logs | where line contains "ERR"
n = errs | count
return_parent(
  narrative="Found OOM errors in logs.",
  export={ errs: errs, count: n },
  template="OOM count={n}",
  bind={ n: n }
)
`,
	})
	if err != nil || !childResp.OK || !childResp.Returned || childResp.ReturnStatus != "completed" {
		t.Fatalf("child return_parent failed: err=%v resp=%+v", err, childResp)
	}

	// 4. Host reports a1 completion via agent_complete RPC.
	comp1, err := Send(sock, Request{
		Method:  "agent_complete",
		Session: "trunk1",
		AgentComplete: &AgentCompleteParams{
			AgentID:    sp1.AgentID,
			Status:     "completed",
			Transcript: sp1.TranscriptPath,
			Tokens:     1234,
		},
	})
	if err != nil || !comp1.OK {
		t.Fatalf("agent_complete a1 failed: err=%v resp=%+v", err, comp1)
	}
	if !strings.Contains(comp1.Notification, "Found OOM errors") || !strings.Contains(comp1.Notification, "a1.export") {
		t.Fatalf("unexpected notification: %s", comp1.Notification)
	}

	// Verify wait_any woke immediately with a1!
	select {
	case wr := <-waitCh:
		if wr == nil || !wr.OK || len(wr.Emits) != 1 || wr.Emits[0].Text != "a1" {
			t.Fatalf("wait_any failed: %+v", wr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("wait_any deadlocked or timed out")
	}

	// 5. Trunk inspects a1.export.errs by reference!
	expResp, err := Send(sock, Request{
		Method:  "eval",
		Session: "trunk1",
		Cwd:     dir,
		Cell:    `a1.export.errs | count | emit; a1.rendered | emit`,
	})
	if err != nil || !expResp.OK || len(expResp.Emits) != 2 || expResp.Emits[0].Text != "2" || expResp.Emits[1].Text != "OOM count=2" {
		t.Fatalf("expected exported handles on trunk, got err=%v resp=%+v", err, expResp)
	}

	// 6. Child a2 binds a handle then stops without calling return_parent -> status="stopped" with salvage.
	_, err = Send(sock, Request{
		Method:  "eval",
		Session: sp2.ChildSession,
		Cwd:     dir,
		Cell:    `clue = "heap=2G"`,
	})
	if err != nil {
		t.Fatalf("a2 eval failed: %v", err)
	}
	comp2, err := Send(sock, Request{
		Method:  "agent_complete",
		Session: "trunk1",
		AgentComplete: &AgentCompleteParams{
			AgentID:    sp2.AgentID,
			Status:     "stopped",
			LastText:   "Stopped early after spotting heap=2G.",
			Transcript: sp2.TranscriptPath,
			Tokens:     500,
		},
	})
	if err != nil || !comp2.OK || !strings.Contains(comp2.Notification, "a2.salvage") {
		t.Fatalf("agent_complete a2 failed: err=%v resp=%+v", err, comp2)
	}

	// 7. Trunk inspects a2.salvage and recalls a2 with extra L2 input -> fresh immutable handle a3.
	recResp, err := Send(sock, Request{
		Method:  "eval",
		Session: "trunk1",
		Cwd:     dir,
		Cell: `
a2.salvage.clue | emit
a3 = recall(a2, "Check Xmx flag too", inputs={ prev_errs: a1.export.errs })
`,
	})
	if err != nil || !recResp.OK || len(recResp.Emits) != 1 || recResp.Emits[0].Text != "heap=2G" {
		t.Fatalf("salvage/recall failed: err=%v resp=%+v", err, recResp)
	}
	if len(recResp.Spawns) != 1 || recResp.Spawns[0].Kind != "recall" || recResp.Spawns[0].AgentID != "a3" || recResp.Spawns[0].SourceTranscript != sp2.TranscriptPath {
		t.Fatalf("unexpected recall spawn: %+v", recResp.Spawns)
	}

	// Verify a3 inherited a2's L2 handle `clue` AND received new input `prev_errs`!
	a3Resp, err := Send(sock, Request{
		Method:  "eval",
		Session: recResp.Spawns[0].ChildSession,
		Cwd:     dir,
		Cell:    `clue | emit; prev_errs | count | emit`,
	})
	if err != nil || !a3Resp.OK || len(a3Resp.Emits) != 2 || a3Resp.Emits[0].Text != "heap=2G" || a3Resp.Emits[1].Text != "2" {
		t.Fatalf("a3 continuity check failed: err=%v resp=%+v", err, a3Resp)
	}

	// 8. Restart daemon and confirm a1.export and a2.salvage survive restart.
	cancel()
	<-errCh

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	srv2 := NewServer(sock, stateDir)
	go func() { _ = srv2.Serve(ctx2) }()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Send(sock, Request{Method: "ping"}); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	afterRestart, err := Send(sock, Request{
		Method:  "eval",
		Session: "trunk1",
		Cwd:     dir,
		Cell:    `a1.export.count | emit; a2.salvage.clue | emit`,
	})
	if err != nil || !afterRestart.OK || len(afterRestart.Emits) != 2 || afterRestart.Emits[0].Text != "2" || afterRestart.Emits[1].Text != "heap=2G" {
		t.Fatalf("agent state did not survive daemon restart: err=%v resp=%+v", err, afterRestart)
	}
}

func TestDaemonAgentReconcileOnResume(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "daemon.sock")
	stateDir := filepath.Join(dir, "state")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer(sock, stateDir)
	go func() { _ = srv.Serve(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Send(sock, Request{Method: "ping"}); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Spawn two agents: a1 will be aborted during shutdown (delivered=false),
	// a2 will be orphaned in "running" state (simulating host crash while daemon stays up).
	resp, err := Send(sock, Request{
		Method:  "eval",
		Session: "resume1",
		Cwd:     dir,
		Cell:    `a1 = fork("branch 1"); a2 = creature("branch 2")`,
	})
	if err != nil || !resp.OK || len(resp.Spawns) != 2 {
		t.Fatalf("spawn failed: err=%v resp=%+v", err, resp)
	}
	sp1, sp2 := resp.Spawns[0], resp.Spawns[1]

	// Child a2 binds an L2 handle before host exits abruptly.
	_, err = Send(sock, Request{
		Method:  "eval",
		Session: sp2.ChildSession,
		Cwd:     dir,
		Cell:    `partial_work = "found-it"`,
	})
	if err != nil {
		t.Fatalf("a2 eval failed: %v", err)
	}

	// Shutdown path reports a1 as aborted with delivered=false.
	deliveredFalse := false
	_, err = Send(sock, Request{
		Method:  "agent_complete",
		Session: "resume1",
		AgentComplete: &AgentCompleteParams{
			AgentID:    sp1.AgentID,
			Status:     "aborted",
			LastText:   "Interrupted mid-check.",
			Transcript: sp1.TranscriptPath,
			Delivered:  &deliveredFalse,
		},
	})
	if err != nil {
		t.Fatalf("agent_complete a1 failed: %v", err)
	}

	// On `pi --resume`, session_start calls agent_reconcile.
	rec1, err := Send(sock, Request{Method: "agent_reconcile", Session: "resume1"})
	if err != nil || !rec1.OK {
		t.Fatalf("agent_reconcile failed: err=%v resp=%+v", err, rec1)
	}
	if !strings.Contains(rec1.Notification, "[seki agent a1 (fork | aborted") || !strings.Contains(rec1.Notification, "[seki agent a2 (creature | aborted") {
		t.Fatalf("expected both a1 and a2 aborted notices, got:\n%s", rec1.Notification)
	}
	if !strings.Contains(rec1.Notification, "a2.salvage") {
		t.Fatalf("expected a2.salvage in reconciled notice, got:\n%s", rec1.Notification)
	}

	// Second reconcile must be idempotent (no duplicate notifications).
	rec2, err := Send(sock, Request{Method: "agent_reconcile", Session: "resume1"})
	if err != nil || !rec2.OK || rec2.Notification != "" {
		t.Fatalf("expected empty second reconcile, got err=%v resp=%+v", err, rec2)
	}

	// Trunk can immediately inspect a2.salvage and recall a2.
	check, err := Send(sock, Request{
		Method:  "eval",
		Session: "resume1",
		Cwd:     dir,
		Cell:    `a2.salvage.partial_work | emit; a3 = recall(a2, "continue")`,
	})
	if err != nil || !check.OK || len(check.Emits) != 1 || check.Emits[0].Text != "found-it" || len(check.Spawns) != 1 {
		t.Fatalf("expected salvage readback + recall after reconcile, got err=%v resp=%+v", err, check)
	}
}

func TestDaemonStreamSpawnsSameCellWaitAndNoDoubleNotify(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "daemon.sock")
	stateDir := filepath.Join(dir, "state")

	ctx, cancel := context.WithCancel(context.Background())
	srv := NewServer(sock, stateDir)
	go func() { _ = srv.Serve(ctx) }()
	defer func() {
		cancel()
		srv.Close()
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Send(sock, Request{Method: "ping"}); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Open raw socket with StreamSpawns=true and run spawn + wait in ONE cell.
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	req := Request{
		Method:       "eval",
		Session:      "stream1",
		Cwd:          dir,
		StreamSpawns: true,
		Cell: `
worker = creature("quick check")
res = worker.wait(5s) | emit
`,
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	// First frame MUST be the mid-cell spawn event before wait() finishes.
	if !scanner.Scan() {
		t.Fatalf("expected streamed spawn event, err=%v", scanner.Err())
	}
	var ev StreamEvent
	if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil || ev.Event != "spawn" || ev.Spawn == nil {
		t.Fatalf("expected StreamEvent(spawn), got %s (err=%v)", scanner.Text(), err)
	}

	// Simulate child completing while trunk is blocked in worker.wait(5s).
	_, err = Send(sock, Request{
		Method:  "eval",
		Session: ev.Spawn.ChildSession,
		Cwd:     dir,
		Cell:    `val_x = "ok"; return_parent("日本語テスト完了", export={ x: val_x })`,
	})
	if err != nil {
		t.Fatalf("child return_parent failed: %v", err)
	}
	comp, err := Send(sock, Request{
		Method:  "agent_complete",
		Session: "stream1",
		AgentComplete: &AgentCompleteParams{
			AgentID:    ev.Spawn.AgentID,
			Status:     "completed",
			Transcript: ev.Spawn.TranscriptPath,
			Tokens:     420,
		},
	})
	if err != nil || !comp.OK {
		t.Fatalf("agent_complete failed: err=%v resp=%+v", err, comp)
	}
	// Because trunk is actively waiting in worker.wait(5s), agent_complete must
	// flag AlreadyNotified=true so the host suppresses duplicate steering delivery.
	if !comp.AlreadyNotified || comp.Notification != "" {
		t.Fatalf("expected AlreadyNotified=true and empty Notification for waited agent, got: %+v", comp)
	}

	// Now read the final eval Response frame.
	if !scanner.Scan() {
		t.Fatalf("expected final eval response, err=%v", scanner.Err())
	}
	var finalResp Response
	if err := json.Unmarshal(scanner.Bytes(), &finalResp); err != nil || !finalResp.OK {
		t.Fatalf("final eval failed: err=%v raw=%s", err, scanner.Text())
	}
	if len(finalResp.Spawns) != 0 {
		t.Fatalf("expected streamed spawns omitted from final response, got %+v", finalResp.Spawns)
	}
	if len(finalResp.Emits) != 1 || !strings.Contains(finalResp.Emits[0].Text, "status: completed") || !strings.Contains(finalResp.Emits[0].Text, "timed_out: false") {
		t.Fatalf("expected same-cell worker.wait() to return completed without timeout, got: %+v", finalResp.Emits)
	}

	// Clean completed run must omit noisy salvage; unwaited agent must use HandleName in notification.
	r2, err := Send(sock, Request{
		Method:  "eval",
		Session: "stream1",
		Cwd:     dir,
		Cell:    `worker.salvage | emit; unwaited_job = creature("no wait")`,
	})
	if err != nil || !r2.OK || r2.Emits[0].Text != "{}" {
		t.Fatalf("expected empty salvage on completed worker, got err=%v resp=%+v", err, r2)
	}
	sp2 := r2.Spawns[0]
	comp2, err := Send(sock, Request{
		Method:  "agent_complete",
		Session: "stream1",
		AgentComplete: &AgentCompleteParams{
			AgentID:    sp2.AgentID,
			Status:     "stopped",
			LastText:   "Stopped early.",
			Transcript: sp2.TranscriptPath,
		},
	})
	if err != nil || !comp2.OK || comp2.AlreadyNotified {
		t.Fatalf("expected unwaited agent to deliver notification, got err=%v resp=%+v", err, comp2)
	}
	if !strings.Contains(comp2.Notification, "[seki agent unwaited_job (a2 | creature | stopped") || !strings.Contains(comp2.Notification, "recall(unwaited_job,") {
		t.Fatalf("expected notification to reference bound handle name unwaited_job, got:\n%s", comp2.Notification)
	}
}
