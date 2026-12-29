package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Nelathan/seki/internal/val"
)

// Job represents a live or finished background process owned by the daemon.
type Job struct {
	mu         sync.RWMutex
	ID         string
	Cmd        string
	TargetDesc string
	StartedAt  time.Time
	FinishedAt time.Time
	Status     string // "running", "exited", "killed", "timed_out"
	ExitCode   int
	buf        bytes.Buffer
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	done       chan struct{}
}

func (j *Job) appendOutput(p []byte) {
	j.mu.Lock()
	j.buf.Write(p)
	j.mu.Unlock()
}

func (j *Job) snapshot() (status string, exitCode int, dur time.Duration, output string) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	status = j.Status
	exitCode = j.ExitCode
	if j.FinishedAt.IsZero() {
		dur = time.Since(j.StartedAt)
	} else {
		dur = j.FinishedAt.Sub(j.StartedAt)
	}
	output = j.buf.String()
	return
}

type jobWriter struct {
	job *Job
}

func (w jobWriter) Write(p []byte) (int, error) {
	w.job.appendOutput(p)
	return len(p), nil
}

// Runner executes commands on composed Target capabilities and supervises
// detached RunningHandle jobs.
type Runner struct {
	mu         sync.RWMutex
	jobs       map[string]*Job
	nextJobID  int
	sshCtrlDir string
}

func NewRunner(stateDir string) *Runner {
	ctrlDir := filepath.Join(stateDir, "ssh")
	_ = os.MkdirAll(ctrlDir, 0o700)
	return &Runner{
		jobs:       make(map[string]*Job),
		sshCtrlDir: ctrlDir,
	}
}

func (r *Runner) isPureLocal(t *val.TargetVal) bool {
	return len(t.Hops) == 1 && t.Hops[0].Kind == "local"
}

// buildCommand constructs an *exec.Cmd across local/ssh/ct/docker hops without
// nested shell quoting.
func (r *Runner) buildCommand(ctx context.Context, t *val.TargetVal, shellCmd string) *exec.Cmd {
	if r.isPureLocal(t) {
		cmd := exec.CommandContext(ctx, "sh", "-c", shellCmd)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}

	var argv []string
	var sshHost string
	startIdx := 0

	if len(t.Hops) > 0 && t.Hops[0].Kind == "ssh" {
		sshHost = t.Hops[0].Arg
		startIdx = 1
	} else if len(t.Hops) > 0 && t.Hops[0].Kind == "local" {
		startIdx = 1
	}

	for _, hop := range t.Hops[startIdx:] {
		switch hop.Kind {
		case "ct":
			argv = append(argv, "pct", "exec", hop.Arg, "--")
		case "docker":
			argv = append(argv, "docker", "exec", "-i", hop.Arg)
		}
	}
	argv = append(argv, "sh", "-c", shellCmd)

	var cmd *exec.Cmd
	if sshHost != "" {
		// Quote each remote argv token once for ssh's single remote shell hop.
		quoted := make([]string, len(argv))
		for i, a := range argv {
			quoted[i] = shellQuote(a)
		}
		ctrlPath := filepath.Join(r.sshCtrlDir, "cm-%r@%h:%p")
		sshArgs := []string{
			"-o", "ControlMaster=auto",
			"-o", "ControlPersist=300",
			"-o", "ControlPath=" + ctrlPath,
			"-o", "BatchMode=yes",
			sshHost,
			strings.Join(quoted, " "),
		}
		cmd = exec.CommandContext(ctx, "ssh", sshArgs...)
	} else {
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startJob launches a command in its own process group and registers it in Runner.
func (r *Runner) startJob(target *val.TargetVal, shellCmd string) (*Job, error) {
	jobCtx, cancel := context.WithCancel(context.Background())
	cmd := r.buildCommand(jobCtx, target, shellCmd)

	r.mu.Lock()
	r.nextJobID++
	id := fmt.Sprintf("j%d", r.nextJobID)
	job := &Job{
		ID:         id,
		Cmd:        shellCmd,
		TargetDesc: target.Describe(),
		StartedAt:  time.Now().UTC(),
		Status:     "running",
		cmd:        cmd,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	r.jobs[id] = job
	r.mu.Unlock()

	w := jobWriter{job: job}
	cmd.Stdout = w
	cmd.Stderr = w

	if err := cmd.Start(); err != nil {
		cancel()
		job.mu.Lock()
		job.Status = "exited"
		job.ExitCode = 127
		job.FinishedAt = time.Now().UTC()
		job.mu.Unlock()
		close(job.done)
		return nil, err
	}

	go func() {
		err := cmd.Wait()
		job.mu.Lock()
		job.FinishedAt = time.Now().UTC()
		if job.Status == "running" {
			job.Status = "exited"
		}
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				job.ExitCode = exitErr.ExitCode()
			} else if job.ExitCode == 0 {
				job.ExitCode = 1
			}
		}
		job.mu.Unlock()
		close(job.done)
	}()

	return job, nil
}

func (r *Runner) killJob(job *Job, status string) {
	job.mu.Lock()
	if job.Status == "running" {
		job.Status = status
	}
	pid := 0
	if job.cmd != nil && job.cmd.Process != nil {
		pid = job.cmd.Process.Pid
	}
	job.mu.Unlock()

	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	job.cancel()
}

// Exec runs a command on target. If timeout expires and onTimeout=="detach",
// returns a live RunningHandleVal; if "kill", kills the process group and
// returns partial LinesVal + ExitVal(timed_out).
func (r *Runner) Exec(ctx context.Context, target *val.TargetVal, shellCmd string, timeout time.Duration, onTimeout string, effect val.EffectClass) (val.Value, *val.ExitVal, error) {
	job, err := r.startJob(target, shellCmd)
	if err != nil {
		return nil, nil, err
	}

	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}

	select {
	case <-job.done:
		_, code, dur, out := job.snapshot()
		ex := &val.ExitVal{Code: code, Duration: dur, Effect: effect}
		lines := val.NewLines(out)
		if code != 0 {
			return lines, ex, fmt.Errorf("command exited with code %d on %s", code, target.Describe())
		}
		return lines, ex, nil

	case <-timerCh:
		if onTimeout == "detach" {
			rh := &val.RunningHandleVal{
				ID:         job.ID,
				Cmd:        job.Cmd,
				TargetDesc: job.TargetDesc,
				Status:     "running",
			}
			_, _, dur, _ := job.snapshot()
			return rh, &val.ExitVal{Code: 0, Duration: dur, Effect: effect, TimedOut: true}, nil
		}
		r.killJob(job, "timed_out")
		<-job.done
		_, code, dur, out := job.snapshot()
		ex := &val.ExitVal{Code: code, Duration: dur, Effect: effect, TimedOut: true}
		return val.NewLines(out), ex, fmt.Errorf("command timed out after %s on %s", timeout, target.Describe())

	case <-ctx.Done():
		// SIGINT / cancellation: keep detached if onTimeout=="detach", else kill.
		if onTimeout != "detach" {
			r.killJob(job, "killed")
		}
		return nil, nil, fmt.Errorf("interrupted while running command on %s", target.Describe())
	}
}

// Run launches a background/timeout-controlled job and returns a RunningHandleVal
// (or LinesVal if it finishes within timeout when timeout > 0? Per SPEC.md §5,
// app.run returns a RunningHandle on detach, or Lines+Exit on finish/kill).
func (r *Runner) Run(ctx context.Context, target *val.TargetVal, shellCmd string, timeout time.Duration, onTimeout string, effect val.EffectClass) (val.Value, *val.ExitVal, error) {
	if timeout <= 0 {
		job, err := r.startJob(target, shellCmd)
		if err != nil {
			return nil, nil, err
		}
		rh := &val.RunningHandleVal{
			ID:         job.ID,
			Cmd:        job.Cmd,
			TargetDesc: job.TargetDesc,
			Status:     "running",
		}
		return rh, &val.ExitVal{Code: 0, Duration: 0, Effect: effect}, nil
	}
	return r.Exec(ctx, target, shellCmd, timeout, onTimeout, effect)
}

func (r *Runner) getJob(id string) (*Job, error) {
	r.mu.RLock()
	job, ok := r.jobs[id]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown RunningHandle %q", id)
	}
	return job, nil
}

func (r *Runner) JobStatus(id string) (*val.RecordVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	status, code, dur, out := job.snapshot()
	return val.NewRecord(
		[]string{"id", "status", "exit_code", "duration", "bytes"},
		map[string]val.Value{
			"id":        &val.StringVal{V: job.ID},
			"status":    &val.StringVal{V: status},
			"exit_code": &val.IntVal{V: int64(code)},
			"duration":  &val.StringVal{V: val.FormatDuration(dur)},
			"bytes":     &val.IntVal{V: int64(len(out))},
		},
	), nil
}

func (r *Runner) JobInspect(id string) (*val.RecordVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	status, code, dur, out := job.snapshot()
	return val.NewRecord(
		[]string{"id", "target", "cmd", "status", "exit_code", "duration", "bytes"},
		map[string]val.Value{
			"id":        &val.StringVal{V: job.ID},
			"target":    &val.StringVal{V: job.TargetDesc},
			"cmd":       &val.StringVal{V: job.Cmd},
			"status":    &val.StringVal{V: status},
			"exit_code": &val.IntVal{V: int64(code)},
			"duration":  &val.StringVal{V: val.FormatDuration(dur)},
			"bytes":     &val.IntVal{V: int64(len(out))},
		},
	), nil
}

func (r *Runner) JobTail(id string, n int) (*val.LinesVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	_, _, _, out := job.snapshot()
	lines := val.NewLines(out)
	if n > 0 && len(lines.Lines) > n {
		return val.NewLinesFromSlice(lines.Lines[len(lines.Lines)-n:]), nil
	}
	return lines, nil
}

func (r *Runner) JobWait(ctx context.Context, id string, timeout time.Duration) (*val.ExitVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}
	select {
	case <-job.done:
		_, code, dur, _ := job.snapshot()
		return &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}, nil
	case <-timerCh:
		_, code, dur, _ := job.snapshot()
		return &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly, TimedOut: true}, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("interrupted while waiting for job %s", id)
	}
}

func (r *Runner) JobKill(id string) (*val.ExitVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	r.killJob(job, "killed")
	select {
	case <-job.done:
	case <-time.After(2 * time.Second):
	}
	_, code, dur, _ := job.snapshot()
	return &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectIrreversible}, nil
}

// Read reads a file from target as immutable Lines (@readonly).
func (r *Runner) Read(ctx context.Context, target *val.TargetVal, path string) (*val.LinesVal, *val.ExitVal, error) {
	start := time.Now()
	if r.isPureLocal(target) {
		data, err := os.ReadFile(path)
		dur := time.Since(start)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: dur, Effect: val.EffectReadonly}, err
		}
		return val.NewLines(string(data)), &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectReadonly}, nil
	}
	v, ex, err := r.Exec(ctx, target, "cat -- "+shellQuote(path), 30*time.Second, "kill", val.EffectReadonly)
	if err != nil {
		return nil, ex, err
	}
	return v.(*val.LinesVal), ex, nil
}

// Write writes content to a file on target (@compensable). Returns an undo
// recipe string alongside the ExitVal.
func (r *Runner) Write(ctx context.Context, target *val.TargetVal, path, content string, dryRun bool) (*val.ExitVal, string, error) {
	start := time.Now()
	undo := fmt.Sprintf("rm -f %s", shellQuote(path))
	if r.isPureLocal(target) {
		if _, err := os.Stat(path); err == nil {
			undo = fmt.Sprintf("restore previous %s", path)
		}
		if dryRun {
			return &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectReadonly}, undo, nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, undo, err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return nil, undo, err
		}
		return &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectCompensable}, undo, nil
	}
	if dryRun {
		return &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectReadonly}, undo, nil
	}
	cmd := r.buildCommand(ctx, target, "cat > "+shellQuote(path))
	cmd.Stdin = strings.NewReader(content)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	dur := time.Since(start)
	if err != nil {
		return &val.ExitVal{Code: 1, Duration: dur, Effect: val.EffectCompensable}, undo, fmt.Errorf("write %s failed: %s", path, strings.TrimSpace(stderr.String()))
	}
	return &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectCompensable}, undo, nil
}

// Ls returns a structured Table of directory entries (@readonly).
func (r *Runner) Ls(ctx context.Context, target *val.TargetVal, path string) (*val.TableVal, *val.ExitVal, error) {
	if path == "" {
		path = "."
	}
	start := time.Now()
	if r.isPureLocal(target) {
		entries, err := os.ReadDir(path)
		dur := time.Since(start)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: dur, Effect: val.EffectReadonly}, err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		cols := []string{"name", "type", "size", "mode"}
		rows := make([]map[string]val.Value, 0, len(entries))
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				continue
			}
			typ := "file"
			if e.IsDir() {
				typ = "dir"
			} else if info.Mode()&os.ModeSymlink != 0 {
				typ = "symlink"
			}
			rows = append(rows, map[string]val.Value{
				"name": &val.StringVal{V: e.Name()},
				"type": &val.StringVal{V: typ},
				"size": &val.IntVal{V: info.Size()},
				"mode": &val.StringVal{V: info.Mode().String()},
			})
		}
		return &val.TableVal{Columns: cols, Rows: rows}, &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectReadonly}, nil
	}
	v, ex, err := r.Exec(ctx, target, "ls -la -- "+shellQuote(path), 30*time.Second, "kill", val.EffectReadonly)
	if err != nil {
		return nil, ex, err
	}
	lines := v.(*val.LinesVal)
	cols := []string{"line"}
	rows := make([]map[string]val.Value, 0, len(lines.Lines))
	for _, l := range lines.Lines {
		rows = append(rows, map[string]val.Value{"line": &val.StringVal{V: l}})
	}
	return &val.TableVal{Columns: cols, Rows: rows}, ex, nil
}

// Keep io referenced cleanly if needed later; avoid unused import.
var _ = io.EOF
