package exec

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Nelathan/seki/internal/val"
)

const (
	DefaultMaxJobBytes   = 64 * 1024 * 1024 // 64 MB per job stream cap
	DefaultMaxChunkBytes = 4 * 1024 * 1024  // 4 MB merge chunk ring cap
)

type streamChunk struct {
	ts     time.Time
	seq    uint64
	stream string
	text   string
}

// Job represents a live or finished background process owned by the daemon.
type Job struct {
	mu          sync.RWMutex
	ID          string
	Cmd         string
	TargetDesc  string
	StartedAt   time.Time
	FinishedAt  time.Time
	Status      string // "running", "exited", "killed", "timed_out"
	ExitCode    int
	maxBytes    int
	truncated   bool
	keepChunks  bool
	chunkBytes  int
	buf         bytes.Buffer
	stdoutBuf   bytes.Buffer
	stderrBuf   bytes.Buffer
	chunks      []streamChunk
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	done        chan struct{}
	notifyCh    chan struct{}
}

func (j *Job) appendOutput(stream string, p []byte) {
	now := time.Now().UTC()
	j.mu.Lock()
	if j.maxBytes <= 0 || j.buf.Len() < j.maxBytes {
		toWrite := p
		if j.maxBytes > 0 && j.buf.Len()+len(toWrite) > j.maxBytes {
			rem := j.maxBytes - j.buf.Len()
			toWrite = toWrite[:rem]
			j.truncated = true
		}
		j.buf.Write(toWrite)
		if stream == "stderr" {
			j.stderrBuf.Write(toWrite)
		} else {
			j.stdoutBuf.Write(toWrite)
		}
		if j.keepChunks && len(toWrite) > 0 {
			j.chunks = append(j.chunks, streamChunk{
				ts:     now,
				seq:    uint64(len(j.chunks)),
				stream: stream,
				text:   string(toWrite),
			})
			j.chunkBytes += len(toWrite)
			for j.chunkBytes > DefaultMaxChunkBytes && len(j.chunks) > 1 {
				j.chunkBytes -= len(j.chunks[0].text)
				j.chunks = j.chunks[1:]
			}
		}
	} else {
		j.truncated = true
	}
	if j.notifyCh != nil {
		close(j.notifyCh)
		j.notifyCh = make(chan struct{})
	}
	j.mu.Unlock()
}

func (j *Job) outputSliceAndNotify(fromOffset int) (status string, exitCode int, dur time.Duration, delta string, newLen int, notify <-chan struct{}) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	status = j.Status
	exitCode = j.ExitCode
	if j.FinishedAt.IsZero() {
		dur = time.Since(j.StartedAt)
	} else {
		dur = j.FinishedAt.Sub(j.StartedAt)
	}
	b := j.buf.Bytes()
	newLen = len(b)
	if fromOffset < len(b) {
		delta = string(b[fromOffset:])
	}
	notify = j.notifyCh
	return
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

func (j *Job) snapshotStreams() (status string, exitCode int, dur time.Duration, combined, stdout, stderr string) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	status = j.Status
	exitCode = j.ExitCode
	if j.FinishedAt.IsZero() {
		dur = time.Since(j.StartedAt)
	} else {
		dur = j.FinishedAt.Sub(j.StartedAt)
	}
	combined = j.buf.String()
	stdout = j.stdoutBuf.String()
	stderr = j.stderrBuf.String()
	return
}

type jobWriter struct {
	job    *Job
	stream string
}

func (w jobWriter) Write(p []byte) (int, error) {
	w.job.appendOutput(w.stream, p)
	return len(p), nil
}

// Runner executes commands on composed Target capabilities and supervises
// detached RunningHandle jobs.
type Runner struct {
	mu          sync.RWMutex
	jobs        map[string]*Job
	nextJobID   int
	runPrefix   string
	sshCtrlDir  string
	maxJobBytes int
}

func NewRunner(stateDir string) *Runner {
	ctrlDir := filepath.Join(stateDir, "ssh")
	_ = os.MkdirAll(ctrlDir, 0o700)
	var b [3]byte
	_, _ = rand.Read(b[:])
	maxBytes := DefaultMaxJobBytes
	if v := os.Getenv("SEKI_MAX_OUTPUT_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxBytes = n
		}
	}
	return &Runner{
		jobs:        make(map[string]*Job),
		runPrefix:   hex.EncodeToString(b[:]),
		sshCtrlDir:  ctrlDir,
		maxJobBytes: maxBytes,
	}
}

func (r *Runner) dropJob(id string) {
	r.mu.Lock()
	delete(r.jobs, id)
	r.mu.Unlock()
}

// Close terminates all currently running background jobs owned by this Runner
// so `seki stop` / daemon shutdown does not leave orphan processes behind.
func (r *Runner) Close() {
	r.mu.RLock()
	running := make([]*Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		j.mu.RLock()
		isRunning := j.Status == "running"
		j.mu.RUnlock()
		if isRunning {
			running = append(running, j)
		}
	}
	r.mu.RUnlock()
	for _, j := range running {
		r.killJob(j, "killed")
	}
	for _, j := range running {
		select {
		case <-j.done:
		case <-time.After(1 * time.Second):
		}
	}
}

func (r *Runner) isPureLocal(t *val.TargetVal) bool {
	return t.IsPureLocal()
}

func resolveLocalPath(t *val.TargetVal, p string) string {
	if filepath.IsAbs(p) || t.WorkDir == "" {
		return p
	}
	return filepath.Join(t.WorkDir, p)
}

type envCtxKey struct{}

// WithEnv attaches a caller environment slice ("KEY=VALUE") to ctx so local
// commands and SSH invocations inherit the caller's PATH/credentials rather
// than whoever originally started the daemon.
func WithEnv(ctx context.Context, env []string) context.Context {
	if len(env) == 0 {
		return ctx
	}
	return context.WithValue(ctx, envCtxKey{}, env)
}

func envFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	if env, ok := ctx.Value(envCtxKey{}).([]string); ok && len(env) > 0 {
		return env
	}
	return nil
}

// buildCommand constructs an *exec.Cmd across local/ssh/ct/docker hops without
// nested shell quoting.
func (r *Runner) buildCommand(ctx context.Context, t *val.TargetVal, shell, shellCmd string) *exec.Cmd {
	if shell == "" {
		shell = "sh"
	}
	callerEnv := envFromContext(ctx)
	if r.isPureLocal(t) {
		shellBin := shell
		if callerEnv != nil {
			if p, ok := lookPathInEnv(shell, callerEnv); ok {
				shellBin = p
			}
		}
		cmd := exec.CommandContext(ctx, shellBin, "-c", shellCmd)
		if t.WorkDir != "" {
			cmd.Dir = t.WorkDir
		}
		if callerEnv != nil {
			cmd.Env = callerEnv
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}

	if t.WorkDir != "" {
		shellCmd = "cd -- " + shellQuote(t.WorkDir) + " && " + shellCmd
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
	argv = append(argv, shell, "-c", shellCmd)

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
		sshBin := "ssh"
		if callerEnv != nil {
			if p, ok := lookPathInEnv("ssh", callerEnv); ok {
				sshBin = p
			}
		}
		cmd = exec.CommandContext(ctx, sshBin, sshArgs...)
	} else {
		bin := argv[0]
		if callerEnv != nil {
			if p, ok := lookPathInEnv(bin, callerEnv); ok {
				bin = p
			}
		}
		cmd = exec.CommandContext(ctx, bin, argv[1:]...)
	}
	if callerEnv != nil {
		cmd.Env = callerEnv
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startJob launches a command in its own process group and registers it in Runner.
func (r *Runner) startJob(env []string, target *val.TargetVal, shell, shellCmd string, keepChunks bool) (*Job, error) {
	jobCtx, cancel := context.WithCancel(context.Background())
	if len(env) > 0 {
		jobCtx = WithEnv(jobCtx, env)
	}
	cmd := r.buildCommand(jobCtx, target, shell, shellCmd)

	r.mu.Lock()
	r.nextJobID++
	id := fmt.Sprintf("j%s-%d", r.runPrefix, r.nextJobID)
	job := &Job{
		ID:         id,
		Cmd:        shellCmd,
		TargetDesc: target.Describe(),
		StartedAt:  time.Now().UTC(),
		Status:     "running",
		maxBytes:   r.maxJobBytes,
		keepChunks: keepChunks,
		cmd:        cmd,
		cancel:     cancel,
		done:       make(chan struct{}),
		notifyCh:   make(chan struct{}),
	}
	r.jobs[id] = job
	r.mu.Unlock()

	cmd.Stdout = jobWriter{job: job, stream: "stdout"}
	cmd.Stderr = jobWriter{job: job, stream: "stderr"}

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

// Exec runs a command under `sh` on target.
func (r *Runner) Exec(ctx context.Context, target *val.TargetVal, shellCmd string, timeout time.Duration, onTimeout string, effect val.EffectClass, allowFail bool) (val.Value, *val.ExitVal, error) {
	return r.ExecShell(ctx, target, "sh", shellCmd, timeout, onTimeout, effect, allowFail)
}

// ExecShell runs a command under an explicit shell ("sh", "bash", or "zsh") on
// target. If timeout expires and onTimeout=="detach", returns a live
// RunningHandleVal; if "kill", kills the process group and returns partial
// LinesVal + ExitVal(timed_out). When allowFail is true, non-zero exits return
// (LinesVal, ExitVal, nil) without halting the cell.
func (r *Runner) ExecShell(ctx context.Context, target *val.TargetVal, shell, shellCmd string, timeout time.Duration, onTimeout string, effect val.EffectClass, allowFail bool) (val.Value, *val.ExitVal, error) {
	job, err := r.startJob(envFromContext(ctx), target, shell, shellCmd, onTimeout == "detach")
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
		_, code, dur, out, stdout, stderr := job.snapshotStreams()
		r.dropJob(job.ID)
		ex := &val.ExitVal{Code: code, Duration: dur, Effect: effect}
		lines := val.NewExecLines(out, stdout, stderr)
		if code != 0 && !allowFail {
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
		_, code, dur, out, stdout, stderr := job.snapshotStreams()
		r.dropJob(job.ID)
		ex := &val.ExitVal{Code: code, Duration: dur, Effect: effect, TimedOut: true}
		return val.NewExecLines(out, stdout, stderr), ex, fmt.Errorf("command timed out after %s on %s", timeout, target.Describe())

	case <-ctx.Done():
		// SIGINT / cancellation: keep detached if onTimeout=="detach", else kill.
		if onTimeout != "detach" {
			r.killJob(job, "killed")
			select {
			case <-job.done:
			case <-time.After(500 * time.Millisecond):
			}
			r.dropJob(job.ID)
		}
		return nil, nil, fmt.Errorf("interrupted while running command on %s", target.Describe())
	}
}

// Run launches a background/timeout-controlled job under `sh`.
func (r *Runner) Run(ctx context.Context, target *val.TargetVal, shellCmd string, timeout time.Duration, onTimeout string, effect val.EffectClass, allowFail bool) (val.Value, *val.ExitVal, error) {
	return r.RunShell(ctx, target, "sh", shellCmd, timeout, onTimeout, effect, allowFail)
}

// RunShell launches a background/timeout-controlled job under an explicit shell
// ("sh", "bash", or "zsh") and returns a RunningHandleVal (or LinesVal if it
// finishes within timeout when timeout > 0).
func (r *Runner) RunShell(ctx context.Context, target *val.TargetVal, shell, shellCmd string, timeout time.Duration, onTimeout string, effect val.EffectClass, allowFail bool) (val.Value, *val.ExitVal, error) {
	if timeout <= 0 {
		job, err := r.startJob(envFromContext(ctx), target, shell, shellCmd, true)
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
	return r.ExecShell(ctx, target, shell, shellCmd, timeout, onTimeout, effect, allowFail)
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

func (r *Runner) JobTail(id string, n int, stream string) (*val.LinesVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	_, _, _, combined, stdout, stderr := job.snapshotStreams()
	raw := combined
	switch stream {
	case "", "all", "combined":
		raw = combined
	case "stdout":
		raw = stdout
	case "stderr":
		raw = stderr
	default:
		return nil, fmt.Errorf("invalid job.tail stream=%q; use \"all\", \"stdout\", or \"stderr\"", stream)
	}
	lines := val.NewLines(raw)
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

// JobWaitFor waits until the job's output matches pattern, the job exits, or
// timeout elapses, eliminating manual sleep/status polling loops.
func (r *Runner) JobWaitFor(ctx context.Context, id, pattern string, timeout time.Duration) (*val.RecordVal, error) {
	job, err := r.getJob(id)
	if err != nil {
		return nil, err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("wait_for invalid regex %q: %v", pattern, err)
	}

	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}

	makeRec := func(matched, timedOut bool, status, line string, code int, dur time.Duration) *val.RecordVal {
		return val.NewRecord(
			[]string{"matched", "status", "line", "exit_code", "duration", "timed_out"},
			map[string]val.Value{
				"matched":   &val.BoolVal{V: matched},
				"status":    &val.StringVal{V: status},
				"line":      &val.StringVal{V: line},
				"exit_code": &val.IntVal{V: int64(code)},
				"duration":  &val.StringVal{V: val.FormatDuration(dur)},
				"timed_out": &val.BoolVal{V: timedOut},
			},
		)
	}

	scanOffset := 0
	scanDelta := func(delta string, eof bool) (string, int) {
		if delta == "" {
			return "", 0
		}
		consumed := 0
		if !eof {
			lastNL := strings.LastIndexByte(delta, '\n')
			if lastNL < 0 {
				// Partial line without newline yet; check for match anyway without advancing offset.
				if re.MatchString(delta) {
					return delta, 0
				}
				return "", 0
			}
			consumed = lastNL + 1
			delta = delta[:lastNL]
		} else {
			consumed = len(delta)
			delta = strings.TrimSuffix(delta, "\n")
		}
		for _, l := range strings.Split(delta, "\n") {
			if l != "" && re.MatchString(l) {
				return l, consumed
			}
		}
		return "", consumed
	}

	for {
		status, code, dur, delta, _, notify := job.outputSliceAndNotify(scanOffset)
		if matchLine, adv := scanDelta(delta, false); matchLine != "" {
			return makeRec(true, false, status, matchLine, code, dur), nil
		} else {
			scanOffset += adv
		}
		select {
		case <-job.done:
			// Final scan of remaining bytes after EOF.
			status, code, dur, delta, _, _ = job.outputSliceAndNotify(scanOffset)
			if matchLine, _ := scanDelta(delta, true); matchLine != "" {
				return makeRec(true, false, status, matchLine, code, dur), nil
			}
			return makeRec(false, false, status, "", code, dur), nil
		default:
		}
		select {
		case <-notify:
		case <-job.done:
		case <-timerCh:
			status, code, dur, _ = job.snapshot()
			return makeRec(false, true, status, "", code, dur), nil
		case <-ctx.Done():
			return nil, fmt.Errorf("interrupted while waiting for %q on job %s", pattern, id)
		}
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

// JobWaitAll waits concurrently for all listed jobs to finish or until timeout
// elapses, returning a Table(id, status, exit_code, duration, bytes, tail).
func (r *Runner) JobWaitAll(ctx context.Context, ids []string, timeout time.Duration) (*val.TableVal, error) {
	jobs := make([]*Job, len(ids))
	for i, id := range ids {
		j, err := r.getJob(id)
		if err != nil {
			return nil, err
		}
		jobs[i] = j
	}

	allDone := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		wg.Add(len(jobs))
		for _, j := range jobs {
			j := j
			go func() {
				defer wg.Done()
				<-j.done
			}()
		}
		wg.Wait()
		close(allDone)
	}()

	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}

	select {
	case <-allDone:
	case <-timerCh:
	case <-ctx.Done():
		return nil, fmt.Errorf("interrupted while waiting for %d job(s)", len(ids))
	}

	cols := []string{"id", "status", "exit_code", "duration", "bytes", "tail"}
	rows := make([]map[string]val.Value, 0, len(jobs))
	for _, j := range jobs {
		status, code, dur, out := j.snapshot()
		lastLine := ""
		if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) > 0 && lines[len(lines)-1] != "" {
			lastLine = lines[len(lines)-1]
			if len(lastLine) > 120 {
				lastLine = lastLine[:120] + "..."
			}
		}
		rows = append(rows, map[string]val.Value{
			"id":        &val.StringVal{V: j.ID},
			"status":    &val.StringVal{V: status},
			"exit_code": &val.IntVal{V: int64(code)},
			"duration":  &val.StringVal{V: val.FormatDuration(dur)},
			"bytes":     &val.IntVal{V: int64(len(out))},
			"tail":      &val.StringVal{V: lastLine},
		})
	}
	return &val.TableVal{Columns: cols, Rows: rows}, nil
}

// JobWaitAny races N jobs and returns as soon as the first job matches pattern
// (or finishes if pattern is empty), or when timeout elapses.
func (r *Runner) JobWaitAny(ctx context.Context, ids []string, pattern string, timeout time.Duration) (*val.RecordVal, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("wait_any requires at least one RunningHandle")
	}
	jobs := make([]*Job, len(ids))
	for i, id := range ids {
		j, err := r.getJob(id)
		if err != nil {
			return nil, err
		}
		jobs[i] = j
	}
	var re *regexp.Regexp
	if pattern != "" {
		var err error
		re, err = regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("wait_any invalid regex %q: %v", pattern, err)
		}
	}

	makeRec := func(id string, matched, timedOut bool, status, line string, code int, dur time.Duration) *val.RecordVal {
		return val.NewRecord(
			[]string{"id", "matched", "status", "line", "exit_code", "duration", "timed_out"},
			map[string]val.Value{
				"id":        &val.StringVal{V: id},
				"matched":   &val.BoolVal{V: matched},
				"status":    &val.StringVal{V: status},
				"line":      &val.StringVal{V: line},
				"exit_code": &val.IntVal{V: int64(code)},
				"duration":  &val.StringVal{V: val.FormatDuration(dur)},
				"timed_out": &val.BoolVal{V: timedOut},
			},
		)
	}

	raceCtx, cancelRace := context.WithCancel(ctx)
	defer cancelRace()

	winCh := make(chan *val.RecordVal, len(jobs))
	var wg sync.WaitGroup
	for _, j := range jobs {
		j := j
		wg.Add(1)
		go func() {
			defer wg.Done()
			if re == nil {
				select {
				case <-j.done:
					status, code, dur, out := j.snapshot()
					lastLine := ""
					if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) > 0 {
						lastLine = lines[len(lines)-1]
					}
					select {
					case winCh <- makeRec(j.ID, true, false, status, lastLine, code, dur):
					default:
					}
				case <-raceCtx.Done():
				}
				return
			}
			scanOffset := 0
			for {
				status, code, dur, delta, _, notify := j.outputSliceAndNotify(scanOffset)
				if delta != "" {
					if lastNL := strings.LastIndexByte(delta, '\n'); lastNL >= 0 {
						for _, l := range strings.Split(delta[:lastNL], "\n") {
							if l != "" && re.MatchString(l) {
								select {
								case winCh <- makeRec(j.ID, true, false, status, l, code, dur):
								default:
								}
								return
							}
						}
						scanOffset += lastNL + 1
					} else if re.MatchString(delta) {
						select {
						case winCh <- makeRec(j.ID, true, false, status, delta, code, dur):
						default:
						}
						return
					}
				}
				select {
				case <-j.done:
					status, code, dur, delta, _, _ = j.outputSliceAndNotify(scanOffset)
					for _, l := range strings.Split(strings.TrimSuffix(delta, "\n"), "\n") {
						if l != "" && re.MatchString(l) {
							select {
							case winCh <- makeRec(j.ID, true, false, status, l, code, dur):
							default:
							}
							return
						}
					}
					return
				default:
				}
				select {
				case <-notify:
				case <-j.done:
				case <-raceCtx.Done():
					return
				}
			}
		}()
	}

	allExhausted := make(chan struct{})
	go func() {
		wg.Wait()
		close(allExhausted)
	}()

	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}

	select {
	case rec := <-winCh:
		cancelRace()
		return rec, nil
	case <-allExhausted:
		select {
		case rec := <-winCh:
			return rec, nil
		default:
			return makeRec("", false, false, "exited", "", 0, 0), nil
		}
	case <-timerCh:
		cancelRace()
		return makeRec("", false, true, "running", "", 0, timeout), nil
	case <-ctx.Done():
		cancelRace()
		return nil, fmt.Errorf("interrupted while waiting on %d job(s)", len(ids))
	}
}

// JobMerge returns a chronologically interleaved, job-tagged Lines snapshot
// across N jobs (`[j1] ...` / `[j2:err] ...`).
func (r *Runner) JobMerge(ids []string, tailN int, stream string) (*val.LinesVal, error) {
	switch stream {
	case "", "all", "combined", "stdout", "stderr":
	default:
		return nil, fmt.Errorf("invalid merge stream=%q; use \"all\", \"stdout\", or \"stderr\"", stream)
	}

	type mergedLine struct {
		ts   time.Time
		seq  uint64
		text string
	}
	var all []mergedLine
	for _, id := range ids {
		j, err := r.getJob(id)
		if err != nil {
			return nil, err
		}
		j.mu.RLock()
		chunks := append([]streamChunk(nil), j.chunks...)
		j.mu.RUnlock()

		var pendingOut, pendingErr string
		var tsOut, tsErr time.Time
		var seqOut, seqErr uint64

		flush := func(stName, line string, ts time.Time, seq uint64) {
			if stream == "stdout" && stName != "stdout" {
				return
			}
			if stream == "stderr" && stName != "stderr" {
				return
			}
			tag := "[" + j.ID + "]"
			if (stream == "" || stream == "all" || stream == "combined") && stName == "stderr" {
				tag = "[" + j.ID + ":err]"
			}
			all = append(all, mergedLine{ts: ts, seq: seq, text: tag + " " + line})
		}

		for _, ch := range chunks {
			if ch.stream == "stderr" {
				if pendingErr == "" {
					tsErr, seqErr = ch.ts, ch.seq
				}
				pendingErr += ch.text
				for {
					idx := strings.IndexByte(pendingErr, '\n')
					if idx < 0 {
						break
					}
					flush("stderr", strings.TrimSuffix(pendingErr[:idx], "\r"), tsErr, seqErr)
					pendingErr = pendingErr[idx+1:]
					tsErr, seqErr = ch.ts, ch.seq
				}
			} else {
				if pendingOut == "" {
					tsOut, seqOut = ch.ts, ch.seq
				}
				pendingOut += ch.text
				for {
					idx := strings.IndexByte(pendingOut, '\n')
					if idx < 0 {
						break
					}
					flush("stdout", strings.TrimSuffix(pendingOut[:idx], "\r"), tsOut, seqOut)
					pendingOut = pendingOut[idx+1:]
					tsOut, seqOut = ch.ts, ch.seq
				}
			}
		}
		if pendingOut != "" {
			flush("stdout", strings.TrimSuffix(pendingOut, "\r"), tsOut, seqOut)
		}
		if pendingErr != "" {
			flush("stderr", strings.TrimSuffix(pendingErr, "\r"), tsErr, seqErr)
		}
	}

	sort.SliceStable(all, func(i, j int) bool {
		if !all[i].ts.Equal(all[j].ts) {
			return all[i].ts.Before(all[j].ts)
		}
		return all[i].seq < all[j].seq
	})

	lines := make([]string, len(all))
	for i, m := range all {
		lines[i] = m.text
	}
	if tailN > 0 && len(lines) > tailN {
		lines = lines[len(lines)-tailN:]
	}
	return val.NewLinesFromSlice(lines), nil
}

// runRemoteStdout executes a command on a non-local target and returns stdout
// and stderr separately so SSH warnings/banners on stderr never corrupt file
// reads, edits, or structured directory/search outputs.
func (r *Runner) runRemoteStdout(ctx context.Context, target *val.TargetVal, shellCmd string, timeout time.Duration) (stdout, stderr string, exitCode int, dur time.Duration, err error) {
	start := time.Now()
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := r.buildCommand(runCtx, target, "sh", shellCmd)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	dur = time.Since(start)
	stdout = outBuf.String()
	stderr = errBuf.String()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
		return stdout, stderr, exitCode, dur, runErr
	}
	return stdout, stderr, 0, dur, nil
}

// Read reads a file from target as immutable Lines (@readonly).
func (r *Runner) Read(ctx context.Context, target *val.TargetVal, path string) (*val.LinesVal, *val.ExitVal, error) {
	start := time.Now()
	if r.isPureLocal(target) {
		fullPath := resolveLocalPath(target, path)
		data, err := os.ReadFile(fullPath)
		dur := time.Since(start)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: dur, Effect: val.EffectReadonly}, err
		}
		return val.NewLines(string(data)), &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectReadonly}, nil
	}
	stdout, stderr, code, dur, err := r.runRemoteStdout(ctx, target, "cat -- "+shellQuote(path), 30*time.Second)
	ex := &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, ex, fmt.Errorf("read %s on %s failed: %s", path, target.Describe(), msg)
	}
	return val.NewLines(stdout), ex, nil
}

// EditSpec defines one exact-substring replacement hunk.
type EditSpec struct {
	Old string
	New string
}

// Edit performs exact-match single- or multi-hunk replacement on a file across
// local or remote targets. All hunks are validated before any bytes are written.
// Returns a compact unified-diff LinesVal alongside the ExitVal.
func (r *Runner) Edit(ctx context.Context, target *val.TargetVal, path string, edits []EditSpec, replaceAll, dryRun bool) (*val.LinesVal, *val.ExitVal, error) {
	start := time.Now()
	if len(edits) == 0 {
		return nil, nil, fmt.Errorf("edit requires at least one replacement hunk")
	}

	var raw string
	var perm os.FileMode = 0o644
	if r.isPureLocal(target) {
		fullPath := resolveLocalPath(target, path)
		info, err := os.Stat(fullPath)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: time.Since(start), Effect: val.EffectReadonly}, err
		}
		perm = info.Mode().Perm()
		b, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: time.Since(start), Effect: val.EffectReadonly}, err
		}
		raw = string(b)
	} else {
		stdout, stderr, code, dur, err := r.runRemoteStdout(ctx, target, "cat -- "+shellQuote(path), 30*time.Second)
		if err != nil {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = err.Error()
			}
			return nil, &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}, fmt.Errorf("read %s failed: %s", path, msg)
		}
		raw = stdout
	}

	// Validate and apply every hunk in memory first (atomic whole-file preflight).
	updated := raw
	var diffLines []string
	diffLines = append(diffLines, "--- "+path, "+++ "+path)
	lineDelta := 0

	for i, ed := range edits {
		if ed.Old == "" {
			return nil, nil, fmt.Errorf("edit hunk %d: old string must be non-empty", i+1)
		}
		count := strings.Count(updated, ed.Old)
		if count == 0 {
			hint := closestLineHint(updated, ed.Old)
			return nil, nil, fmt.Errorf("edit hunk %d: target string not found in %s%s", i+1, path, hint)
		}
		if count > 1 && !replaceAll {
			lineNums := matchLineNumbers(updated, ed.Old)
			return nil, nil, fmt.Errorf("edit hunk %d: target string matched %d times in %s (lines %s); widen old string to make it unique or pass all=true", i+1, count, path, strings.Join(lineNums, ", "))
		}

		firstIdx := strings.Index(updated, ed.Old)
		newStart := 1 + strings.Count(updated[:firstIdx], "\n")
		oldStart := newStart - lineDelta
		if origIdx := strings.Index(raw, ed.Old); origIdx >= 0 {
			oldStart = 1 + strings.Count(raw[:origIdx], "\n")
		}
		oldSegs := strings.Split(strings.TrimSuffix(ed.Old, "\n"), "\n")
		newSegs := strings.Split(strings.TrimSuffix(ed.New, "\n"), "\n")
		if replaceAll && count > 1 {
			diffLines = append(diffLines, fmt.Sprintf("@@ -%d +%d (%d occurrences) @@", oldStart, newStart, count))
		} else {
			diffLines = append(diffLines, fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, len(oldSegs), newStart, len(newSegs)))
		}
		for _, l := range oldSegs {
			diffLines = append(diffLines, "-"+l)
		}
		for _, l := range newSegs {
			diffLines = append(diffLines, "+"+l)
		}

		if replaceAll {
			updated = strings.ReplaceAll(updated, ed.Old, ed.New)
			lineDelta += count * (len(newSegs) - len(oldSegs))
		} else {
			updated = strings.Replace(updated, ed.Old, ed.New, 1)
			lineDelta += len(newSegs) - len(oldSegs)
		}
	}

	if dryRun {
		dur := time.Since(start)
		return val.NewLinesFromSlice(diffLines), &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectReadonly}, nil
	}

	if r.isPureLocal(target) {
		fullPath := resolveLocalPath(target, path)
		// Resolve symlinks so editing through a symlink updates the target
		// file instead of replacing the symlink with a regular file.
		if resolved, err := filepath.EvalSymlinks(fullPath); err == nil {
			fullPath = resolved
		}
		tmpFile, err := os.CreateTemp(filepath.Dir(fullPath), ".seki-edit-*")
		if err != nil {
			return nil, nil, err
		}
		tmpPath := tmpFile.Name()
		if _, err := tmpFile.WriteString(updated); err != nil {
			tmpFile.Close()
			_ = os.Remove(tmpPath)
			return nil, nil, err
		}
		if err := tmpFile.Chmod(perm); err != nil {
			tmpFile.Close()
			_ = os.Remove(tmpPath)
			return nil, nil, err
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return nil, nil, err
		}
		if err := os.Rename(tmpPath, fullPath); err != nil {
			_ = os.Remove(tmpPath)
			return nil, nil, err
		}
	} else {
		if _, _, err := r.Write(ctx, target, path, updated, false); err != nil {
			return nil, nil, err
		}
	}

	dur := time.Since(start)
	return val.NewLinesFromSlice(diffLines), &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectCompensable}, nil
}

func matchLineNumbers(content, needle string) []string {
	var nums []string
	offset := 0
	for {
		idx := strings.Index(content[offset:], needle)
		if idx < 0 {
			break
		}
		abs := offset + idx
		lineNum := 1 + strings.Count(content[:abs], "\n")
		nums = append(nums, strconv.Itoa(lineNum))
		offset = abs + len(needle)
		if len(nums) >= 10 {
			nums = append(nums, "...")
			break
		}
	}
	return nums
}

func closestLineHint(content, needle string) string {
	var firstLine string
	for _, l := range strings.Split(needle, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			firstLine = t
			break
		}
	}
	if firstLine == "" {
		return ""
	}
	for i, l := range strings.Split(content, "\n") {
		if strings.TrimSpace(l) == firstLine {
			return fmt.Sprintf(" (closest trimmed line match at L%d; inspect indentation/newlines)", i+1)
		}
	}
	return ""
}

// Write writes content to a file on target (@compensable). Returns an undo
// recipe string alongside the ExitVal.
func (r *Runner) Write(ctx context.Context, target *val.TargetVal, path, content string, dryRun bool) (*val.ExitVal, string, error) {
	start := time.Now()
	undo := fmt.Sprintf("rm -f %s", shellQuote(path))
	if r.isPureLocal(target) {
		fullPath := resolveLocalPath(target, path)
		var perm os.FileMode = 0o644
		if info, err := os.Stat(fullPath); err == nil {
			undo = fmt.Sprintf("restore previous %s", path)
			perm = info.Mode().Perm()
			if resolved, err := filepath.EvalSymlinks(fullPath); err == nil {
				fullPath = resolved
			}
		}
		if dryRun {
			return &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectReadonly}, undo, nil
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return nil, undo, err
		}
		tmpFile, err := os.CreateTemp(filepath.Dir(fullPath), ".seki-write-*")
		if err != nil {
			return nil, undo, err
		}
		tmpPath := tmpFile.Name()
		if _, err := tmpFile.WriteString(content); err != nil {
			tmpFile.Close()
			_ = os.Remove(tmpPath)
			return nil, undo, err
		}
		if err := tmpFile.Chmod(perm); err != nil {
			tmpFile.Close()
			_ = os.Remove(tmpPath)
			return nil, undo, err
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return nil, undo, err
		}
		if err := os.Rename(tmpPath, fullPath); err != nil {
			_ = os.Remove(tmpPath)
			return nil, undo, err
		}
		return &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectCompensable}, undo, nil
	}
	if dryRun {
		return &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectReadonly}, undo, nil
	}
	cmd := r.buildCommand(ctx, target, "sh", "cat > "+shellQuote(path))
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
		fullPath := resolveLocalPath(target, path)
		entries, err := os.ReadDir(fullPath)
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
	stdout, stderr, code, dur, err := r.runRemoteStdout(ctx, target, "LC_ALL=C ls -la -- "+shellQuote(path), 30*time.Second)
	ex := &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, ex, fmt.Errorf("ls %s on %s failed: %s", path, target.Describe(), msg)
	}
	cols := []string{"name", "type", "size", "mode"}
	rows := parsePosixLsOutput(stdout)
	return &val.TableVal{Columns: cols, Rows: rows}, ex, nil
}

var isoDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// parsePosixLsOutput parses `LC_ALL=C ls -la` lines into the canonical
// Table(name, type, size, mode) schema matching local Ls.
func parsePosixLsOutput(stdout string) []map[string]val.Value {
	var rows []map[string]val.Value
	for _, line := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "total ") {
			continue
		}
		// Locate whitespace-delimited tokens with byte offsets so filenames
		// containing spaces are preserved verbatim.
		type tok struct {
			s     string
			start int
			end   int
		}
		var toks []tok
		i := 0
		for i < len(line) && len(toks) < 9 {
			for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			if i >= len(line) {
				break
			}
			start := i
			for i < len(line) && line[i] != ' ' && line[i] != '\t' {
				i++
			}
			toks = append(toks, tok{s: line[start:i], start: start, end: i})
		}
		if len(toks) < 8 {
			continue
		}
		mode := toks[0].s
		if len(mode) < 10 {
			continue
		}
		typ := "file"
		switch mode[0] {
		case 'd':
			typ = "dir"
		case 'l':
			typ = "symlink"
		}
		sz, err := strconv.ParseInt(toks[4].s, 10, 64)
		if err != nil {
			continue
		}
		// Standard POSIX has 3 date tokens (Mon DD HH:MM|YYYY); ISO format has 2 (YYYY-MM-DD HH:MM).
		nameTokIdx := 8
		if isoDateRe.MatchString(toks[5].s) {
			nameTokIdx = 7
		}
		if nameTokIdx >= len(toks) {
			continue
		}
		name := line[toks[nameTokIdx].start:]
		if typ == "symlink" {
			if idx := strings.Index(name, " -> "); idx >= 0 {
				name = name[:idx]
			}
		}
		if name == "." || name == ".." {
			continue
		}
		rows = append(rows, map[string]val.Value{
			"name": &val.StringVal{V: name},
			"type": &val.StringVal{V: typ},
			"size": &val.IntVal{V: sz},
			"mode": &val.StringVal{V: mode},
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		return val.ScalarString(rows[i]["name"]) < val.ScalarString(rows[j]["name"])
	})
	return rows
}

// Glob finds files matching pattern (supporting ** recursion) and returns a
// structured Table(path, type, size) (@readonly).
func (r *Runner) Glob(ctx context.Context, target *val.TargetVal, pattern string) (*val.TableVal, *val.ExitVal, error) {
	start := time.Now()
	if r.isPureLocal(target) {
		rawRoot, relPat := splitGlobRoot(pattern)
		relPats := expandBraces(relPat)
		walkRoot := resolveLocalPath(target, rawRoot)
		isAbsPat := filepath.IsAbs(pattern)
		includeGit := strings.Contains(filepath.ToSlash(pattern), ".git")
		cols := []string{"path", "type", "size"}
		var rows []map[string]val.Value
		err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil // skip unreadable subdirs
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !includeGit && d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(walkRoot, p)
			if err != nil || rel == "." {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if !matchAnyDoubleStar(relPats, relSlash) {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			typ := "file"
			if d.IsDir() {
				typ = "dir"
			} else if info.Mode()&os.ModeSymlink != 0 {
				typ = "symlink"
			}
			displayPath := filepath.ToSlash(p)
			if !isAbsPat && target.WorkDir != "" {
				if relToWork, err := filepath.Rel(target.WorkDir, p); err == nil {
					displayPath = filepath.ToSlash(relToWork)
				}
			}
			rows = append(rows, map[string]val.Value{
				"path": &val.StringVal{V: displayPath},
				"type": &val.StringVal{V: typ},
				"size": &val.IntVal{V: info.Size()},
			})
			return nil
		})
		dur := time.Since(start)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: dur, Effect: val.EffectReadonly}, err
		}
		sort.Slice(rows, func(i, j int) bool {
			return val.ScalarString(rows[i]["path"]) < val.ScalarString(rows[j]["path"])
		})
		return &val.TableVal{Columns: cols, Rows: rows}, &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectReadonly}, nil
	}

	// Remote glob: walk root on the remote host (stdout-only) and apply the
	// exact same brace-expansion and ** matcher used locally.
	root, relPat := splitGlobRoot(pattern)
	relPats := expandBraces(relPat)
	includeGit := strings.Contains(filepath.ToSlash(pattern), ".git")
	var cmd string
	if includeGit {
		cmd = fmt.Sprintf("find %s -printf '%%p\\t%%y\\t%%s\\n' 2>/dev/null || find %s", shellQuote(root), shellQuote(root))
	} else {
		cmd = fmt.Sprintf("find %s -name .git -prune -o -printf '%%p\\t%%y\\t%%s\\n' 2>/dev/null || find %s -name .git -prune -o -print", shellQuote(root), shellQuote(root))
	}
	stdout, stderr, code, dur, err := r.runRemoteStdout(ctx, target, cmd, 30*time.Second)
	ex := &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, ex, fmt.Errorf("glob %s on %s failed: %s", pattern, target.Describe(), msg)
	}
	cols := []string{"path", "type", "size"}
	var rows []map[string]val.Value
	normRoot := strings.TrimSuffix(filepath.ToSlash(root), "/")
	for _, l := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		if l == "" {
			continue
		}
		p := l
		typ := "file"
		var sz int64
		parts := strings.Split(l, "\t")
		if len(parts) == 3 {
			p = parts[0]
			switch parts[1] {
			case "d":
				typ = "dir"
			case "l":
				typ = "symlink"
			}
			fmt.Sscanf(parts[2], "%d", &sz)
		}
		pSlash := filepath.ToSlash(p)
		if pSlash == normRoot || pSlash == "." {
			continue
		}
		rel := pSlash
		if normRoot == "." {
			rel = strings.TrimPrefix(pSlash, "./")
		} else if normRoot == "/" {
			rel = strings.TrimPrefix(pSlash, "/")
		} else if strings.HasPrefix(pSlash, normRoot+"/") {
			rel = strings.TrimPrefix(pSlash, normRoot+"/")
		}
		if !includeGit && (rel == ".git" || strings.HasPrefix(rel, ".git/") || strings.Contains(rel, "/.git/")) {
			continue
		}
		if !matchAnyDoubleStar(relPats, rel) {
			continue
		}
		displayPath := pSlash
		if normRoot == "." {
			displayPath = strings.TrimPrefix(displayPath, "./")
		}
		rows = append(rows, map[string]val.Value{
			"path": &val.StringVal{V: displayPath},
			"type": &val.StringVal{V: typ},
			"size": &val.IntVal{V: sz},
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		return val.ScalarString(rows[i]["path"]) < val.ScalarString(rows[j]["path"])
	})
	return &val.TableVal{Columns: cols, Rows: rows}, ex, nil
}

// Grep searches files across target using Go regexp and returns a structured
// Table(path, line, text) (@readonly). Zero matches returns an empty table with exit=0.
func (r *Runner) Grep(ctx context.Context, target *val.TargetVal, pattern, searchPath, globPat string, before, after int) (*val.TableVal, *val.ExitVal, error) {
	start := time.Now()
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, nil, fmt.Errorf("grep invalid regex %q: %v", pattern, err)
	}
	if searchPath == "" {
		searchPath = "."
	}
	if before < 0 {
		before = 0
	}
	if after < 0 {
		after = 0
	}
	cols := []string{"path", "line", "text"}

	if r.isPureLocal(target) {
		walkRoot := resolveLocalPath(target, searchPath)
		isAbsSearch := filepath.IsAbs(searchPath)
		includeGit := strings.Contains(filepath.ToSlash(searchPath), ".git") || strings.Contains(filepath.ToSlash(globPat), ".git")
		var rows []map[string]val.Value

		searchFile := func(fullPath string) error {
			info, err := os.Stat(fullPath)
			if err != nil || info.IsDir() || info.Size() > 8*1024*1024 {
				return nil
			}
			data, err := os.ReadFile(fullPath)
			if err != nil {
				return nil
			}
			// Skip binary files (NUL byte in first 512 bytes).
			probe := data
			if len(probe) > 512 {
				probe = probe[:512]
			}
			if bytes.IndexByte(probe, 0) >= 0 {
				return nil
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if len(data) == 0 {
				return nil
			}
			var matchIdx []int
			for idx, l := range lines {
				if re.MatchString(l) {
					matchIdx = append(matchIdx, idx)
				}
			}
			if len(matchIdx) == 0 {
				return nil
			}
			displayPath := filepath.ToSlash(fullPath)
			if !isAbsSearch && target.WorkDir != "" {
				if rel, err := filepath.Rel(target.WorkDir, fullPath); err == nil {
					displayPath = filepath.ToSlash(rel)
				}
			} else if !isAbsSearch && target.WorkDir == "" {
				displayPath = filepath.ToSlash(fullPath)
			}
			included := make([]bool, len(lines))
			for _, m := range matchIdx {
				lo := m - before
				if lo < 0 {
					lo = 0
				}
				hi := m + after
				if hi >= len(lines) {
					hi = len(lines) - 1
				}
				for k := lo; k <= hi; k++ {
					included[k] = true
				}
			}
			for idx, keep := range included {
				if !keep {
					continue
				}
				rows = append(rows, map[string]val.Value{
					"path": &val.StringVal{V: displayPath},
					"line": &val.IntVal{V: int64(idx + 1)},
					"text": &val.StringVal{V: lines[idx]},
				})
			}
			return nil
		}

		info, err := os.Stat(walkRoot)
		if err != nil {
			return nil, &val.ExitVal{Code: 1, Duration: time.Since(start), Effect: val.EffectReadonly}, err
		}
		if !info.IsDir() {
			_ = searchFile(walkRoot)
		} else {
			globPats := expandBraces(globPat)
			err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if d.IsDir() {
					if !includeGit && d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				if globPat != "" {
					rel, relErr := filepath.Rel(walkRoot, p)
					relSlash := filepath.ToSlash(rel)
					if relErr != nil || !matchAnyGlobOrBase(globPats, d.Name(), relSlash) {
						return nil
					}
				}
				return searchFile(p)
			})
			if err != nil {
				return nil, &val.ExitVal{Code: 1, Duration: time.Since(start), Effect: val.EffectReadonly}, err
			}
		}
		dur := time.Since(start)
		return &val.TableVal{Columns: cols, Rows: rows}, &val.ExitVal{Code: 0, Duration: dur, Effect: val.EffectReadonly}, nil
	}

	// Remote grep: portable across GNU, BSD, and BusyBox/Alpine (avoids GNU-only
	// --exclude-dir / --include flags), stdout-only so SSH warnings never pollute rows.
	erePat := goRegexToERE(pattern)
	var gFlags []string
	gFlags = append(gFlags, "-nE", "-I")
	if before > 0 {
		gFlags = append(gFlags, fmt.Sprintf("-B%d", before))
	}
	if after > 0 {
		gFlags = append(gFlags, fmt.Sprintf("-A%d", after))
	}
	includeGit := strings.Contains(filepath.ToSlash(searchPath), ".git") || strings.Contains(filepath.ToSlash(globPat), ".git")
	var findCmd string
	if includeGit {
		findCmd = fmt.Sprintf("find %s -type f -print", shellQuote(searchPath))
	} else {
		findCmd = fmt.Sprintf("find %s -name .git -prune -o -type f -print", shellQuote(searchPath))
	}
	grepLine := fmt.Sprintf("grep %s -- %s \"$f\" /dev/null 2>/dev/null || true", strings.Join(gFlags, " "), shellQuote(erePat))
	var loopBody string
	if globPat != "" {
		pats := expandBraces(globPat)
		var conds []string
		for _, gp := range pats {
			// Match against basename or full relative path without shell injection.
			conds = append(conds, fmt.Sprintf("%s|*/%s", shellGlobCasePattern(gp), shellGlobCasePattern(gp)))
		}
		loopBody = fmt.Sprintf("case \"$f\" in %s) %s ;; esac", strings.Join(conds, "|"), grepLine)
	} else {
		loopBody = grepLine
	}
	cmd := fmt.Sprintf("%s | while IFS= read -r f; do %s; done", findCmd, loopBody)
	stdout, stderr, code, dur, err := r.runRemoteStdout(ctx, target, cmd, 30*time.Second)
	ex := &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, ex, fmt.Errorf("grep on %s failed: %s", target.Describe(), msg)
	}
	var rows []map[string]val.Value
	for _, l := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		if l == "" || l == "--" {
			continue
		}
		// Match `path:line:text` or context `path-line-text`.
		sep := ":"
		if !strings.Contains(l, ":") {
			sep = "-"
		}
		parts := strings.SplitN(l, sep, 3)
		if len(parts) == 3 {
			ln, err := strconv.Atoi(parts[1])
			if err == nil {
				p := strings.TrimPrefix(parts[0], "./")
				rows = append(rows, map[string]val.Value{
					"path": &val.StringVal{V: p},
					"line": &val.IntVal{V: int64(ln)},
					"text": &val.StringVal{V: parts[2]},
				})
				continue
			}
		}
		rows = append(rows, map[string]val.Value{
			"path": &val.StringVal{V: searchPath},
			"line": &val.IntVal{V: 0},
			"text": &val.StringVal{V: l},
		})
	}
	ex.Code = 0
	return &val.TableVal{Columns: cols, Rows: rows}, ex, nil
}

// goRegexToERE translates common Go/PCRE character class shorthands (\d, \w, \s)
// into POSIX ERE classes so remote `grep -E` behaves closer to local Go regexp.
func goRegexToERE(pat string) string {
	var sb strings.Builder
	inClass := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '\\' && i+1 < len(pat) {
			nxt := pat[i+1]
			switch nxt {
			case 'd':
				if inClass {
					sb.WriteString("[:digit:]")
				} else {
					sb.WriteString("[0-9]")
				}
				i++
				continue
			case 'w':
				if inClass {
					sb.WriteString("[:alnum:]_")
				} else {
					sb.WriteString("[[:alnum:]_]")
				}
				i++
				continue
			case 's':
				if inClass {
					sb.WriteString("[:space:]")
				} else {
					sb.WriteString("[[:space:]]")
				}
				i++
				continue
			}
			sb.WriteByte(c)
			sb.WriteByte(nxt)
			i++
			continue
		}
		if c == '[' && !inClass {
			inClass = true
		} else if c == ']' && inClass {
			inClass = false
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// shellGlobCasePattern quotes literal characters for POSIX sh `case` while
// preserving `*` and `?` glob wildcards.
func shellGlobCasePattern(pat string) string {
	var sb strings.Builder
	for i := 0; i < len(pat); i++ {
		switch pat[i] {
		case '*', '?':
			sb.WriteByte(pat[i])
		case '\'':
			sb.WriteString(`'\''`)
		default:
			sb.WriteByte('\'')
			sb.WriteByte(pat[i])
			sb.WriteByte('\'')
		}
	}
	return sb.String()
}

// splitGlobRoot splits a pattern into the longest non-wildcard directory prefix
// and the remaining relative pattern.
func splitGlobRoot(pattern string) (string, string) {
	clean := filepath.ToSlash(pattern)
	parts := strings.Split(clean, "/")
	i := 0
	for i < len(parts) && !strings.ContainsAny(parts[i], "*?[{") {
		i++
	}
	if i == 0 {
		return ".", clean
	}
	root := strings.Join(parts[:i], "/")
	if root == "" {
		root = "/"
	}
	if i >= len(parts) {
		return root, "*"
	}
	return root, strings.Join(parts[i:], "/")
}

// expandBraces expands shell-style `{a,b,c}` brace groups (e.g. `*.{py,md,txt}`)
// into individual glob patterns, capped at 64 combinations.
func expandBraces(pattern string) []string {
	if pattern == "" || !strings.Contains(pattern, "{") {
		return []string{pattern}
	}
	const maxExpanded = 64
	out := []string{pattern}
	for {
		expanded := false
		var next []string
		for _, p := range out {
			openIdx := strings.IndexByte(p, '{')
			if openIdx < 0 {
				next = append(next, p)
				continue
			}
			closeIdx := -1
			depth := 0
			for i := openIdx; i < len(p); i++ {
				if p[i] == '{' {
					depth++
				} else if p[i] == '}' {
					depth--
					if depth == 0 {
						closeIdx = i
						break
					}
				}
			}
			if closeIdx < 0 {
				next = append(next, p)
				continue
			}
			inner := p[openIdx+1 : closeIdx]
			alts := splitTopLevelCommas(inner)
			if len(alts) <= 1 {
				next = append(next, p)
				continue
			}
			expanded = true
			prefix := p[:openIdx]
			suffix := p[closeIdx+1:]
			for _, alt := range alts {
				if len(next) >= maxExpanded {
					break
				}
				next = append(next, prefix+alt+suffix)
			}
		}
		out = next
		if !expanded || len(out) >= maxExpanded {
			break
		}
	}
	return out
}

func splitTopLevelCommas(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func matchAnyDoubleStar(patterns []string, path string) bool {
	for _, pat := range patterns {
		if matchDoubleStar(pat, path) {
			return true
		}
	}
	return false
}

func matchAnyGlobOrBase(patterns []string, base, relSlash string) bool {
	for _, pat := range patterns {
		if ok, _ := filepath.Match(pat, base); ok {
			return true
		}
		if matchDoubleStar(pat, relSlash) {
			return true
		}
	}
	return false
}

// matchDoubleStar matches slash-separated paths against a pattern supporting `**`.
func matchDoubleStar(pattern, path string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

func matchSegs(pat, path []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Skip consecutive ** segments.
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(path); i++ {
				if matchSegs(pat[1:], path[i:]) {
					return true
				}
			}
			return false
		}
		if len(path) == 0 {
			return false
		}
		ok, err := filepath.Match(pat[0], path[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		path = path[1:]
	}
	return len(path) == 0
}

// Keep io referenced cleanly if needed later; avoid unused import.
var _ = io.EOF
