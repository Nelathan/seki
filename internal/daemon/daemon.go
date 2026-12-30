package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	osExec "os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Nelathan/seki/internal/eval"
	"github.com/Nelathan/seki/internal/exec"
	"github.com/Nelathan/seki/internal/lang"
	"github.com/Nelathan/seki/internal/preflight"
	"github.com/Nelathan/seki/internal/store"
	"github.com/Nelathan/seki/internal/val"
)

// Request is a newline-delimited JSON-RPC request over the daemon Unix socket.
type Request struct {
	Method        string               `json:"method"`            // "ping", "eval", "check_irreversible", "agent_complete", "agent_reconcile", "sessions", "shutdown"
	Session       string               `json:"session,omitempty"` // defaults to "default"
	Cell          string               `json:"cell,omitempty"`
	Cwd           string               `json:"cwd,omitempty"` // caller working directory for local()
	Env           []string             `json:"env,omitempty"` // caller environment ("KEY=VALUE") for local commands & shell preflight
	StreamSpawns  bool                 `json:"stream_spawns,omitempty"`
	AgentComplete *AgentCompleteParams `json:"agent_complete,omitempty"`
}

// StreamEvent is an optional mid-eval NDJSON frame emitted before the final
// Response when Request.StreamSpawns is true so hosts dispatch async branches
// immediately even if the same cell also waits on them.
type StreamEvent struct {
	Event string              `json:"event"` // "spawn"
	Spawn *store.SpawnRequest `json:"spawn,omitempty"`
}

// AgentCompleteParams reports completion of an async sub-agent run from the
// host client back to the parent session in the daemon.
type AgentCompleteParams struct {
	AgentID    string `json:"agent_id"`
	Status     string `json:"status"` // "completed", "bailed", "blocked", "needs_input", "stopped", "timed_out", "failed", "aborted"
	LastText   string `json:"last_text,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	Tokens     int64  `json:"tokens,omitempty"`
	Error      string `json:"error,omitempty"`
	Delivered  *bool  `json:"delivered,omitempty"` // nil defaults to true; set false during parent shutdown so resume notifies trunk
}

// Response is a newline-delimited JSON-RPC response.
type Response struct {
	OK                  bool                     `json:"ok"`
	Error               string                   `json:"error,omitempty"`
	Turn                int                      `json:"turn,omitempty"`
	Receipts            []string                 `json:"receipts,omitempty"`
	Emits               []eval.EmitOutput        `json:"emits,omitempty"`
	Compactions         []store.CompactionRecord `json:"compactions,omitempty"`
	Spawns              []store.SpawnRequest     `json:"spawns,omitempty"`
	Returned            bool                     `json:"returned,omitempty"`
	ReturnStatus        string                   `json:"return_status,omitempty"`
	Notification        string                   `json:"notification,omitempty"`
	AlreadyNotified     bool                     `json:"already_notified,omitempty"`
	Irreversible        bool                     `json:"irreversible,omitempty"`
	IrreversibleReasons []string                 `json:"irreversible_reasons,omitempty"`
	Failure             *FailurePayload          `json:"failure,omitempty"`
	Sessions            []SessionInfo            `json:"sessions,omitempty"`
}

type FailurePayload struct {
	Step             int                 `json:"step"`
	Error            string              `json:"error"`
	SalvagedHandles  map[string]string   `json:"salvaged_handles"`
	EffectsCommitted []store.EffectEntry `json:"effects_committed"`
	Formatted        string              `json:"formatted"`
}

type SessionInfo struct {
	ID      string `json:"id"`
	Handles int    `json:"handles"`
	Effects int    `json:"effects"`
	Turns   int    `json:"turns"`
}

type session struct {
	store *store.SessionStore
	eval  *eval.Evaluator
	mu    sync.Mutex // serializes cells within one session
}

// Server is the persistent seki daemon owning sessions, L2/L3 stores, and jobs.
type Server struct {
	SockPath   string
	StateDir   string
	SpillBytes int
	SessionTTL time.Duration
	runner     *exec.Runner

	mu       sync.Mutex
	sessions map[string]*session
	ln       net.Listener
	shutdown chan struct{}
	once     sync.Once
}

func DefaultStateDir() string {
	if d := os.Getenv("SEKI_STATE_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "seki")
	}
	return filepath.Join(home, ".seki")
}

func DefaultSockPath() string {
	if s := os.Getenv("SEKI_SOCK"); s != "" {
		return s
	}
	return filepath.Join(DefaultStateDir(), "daemon.sock")
}

func NewServer(sockPath, stateDir string) *Server {
	spill := store.DefaultSpillBytes
	if v := os.Getenv("SEKI_SPILL_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			spill = n
		}
	}
	ttl := store.DefaultSessionTTL
	if v := os.Getenv("SEKI_SESSION_TTL"); v != "" {
		if v == "0" {
			ttl = 0
		} else if d, err := time.ParseDuration(v); err == nil {
			ttl = d
		}
	}
	return &Server{
		SockPath:   sockPath,
		StateDir:   stateDir,
		SpillBytes: spill,
		SessionTTL: ttl,
		runner:     exec.NewRunner(stateDir),
		sessions:   make(map[string]*session),
		shutdown:   make(chan struct{}),
	}
}

func (s *Server) sessionsRoot() string {
	return filepath.Join(s.StateDir, "sessions")
}

func (s *Server) getOrCreateSession(id string) *session {
	if id == "" {
		id = "default"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		return sess
	}
	var st *store.SessionStore
	if s.StateDir != "" {
		sessDir := filepath.Join(s.sessionsRoot(), store.SafeSessionDirName(id))
		loaded, err := store.OpenSessionStore(id, sessDir, s.SpillBytes)
		if err == nil {
			st = loaded
		} else {
			st = store.NewSessionStore(id)
			st.AddWarning(fmt.Sprintf("warning: failed to open session store %s: %v (running in-memory)", sessDir, err))
		}
	}
	if st == nil {
		st = store.NewSessionStore(id)
	}
	ev := eval.New(st, s.runner)
	ev.Sessions = s
	sess := &session{
		store: st,
		eval:  ev,
	}
	s.sessions[id] = sess
	return sess
}

// GetOrCreateChildStore implements eval.SessionProvider.
func (s *Server) GetOrCreateChildStore(childSessionID string) *store.SessionStore {
	return s.getOrCreateSession(childSessionID).store
}

// GetExistingStore implements eval.SessionProvider.
func (s *Server) GetExistingStore(sessionID string) (*store.SessionStore, bool) {
	s.mu.Lock()
	sess, ok := s.sessions[sessionID]
	s.mu.Unlock()
	if ok {
		return sess.store, true
	}
	if s.StateDir != "" {
		sessDir := filepath.Join(s.sessionsRoot(), store.SafeSessionDirName(sessionID))
		if _, err := os.Stat(filepath.Join(sessDir, "session.json")); err == nil {
			return s.getOrCreateSession(sessionID).store, true
		}
	}
	return nil, false
}

// SaveStore implements eval.SessionProvider.
func (s *Server) SaveStore(st *store.SessionStore) error {
	return st.Save()
}

func (s *Server) Serve(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(s.SockPath), 0o700); err != nil {
		return err
	}
	if s.StateDir != "" && s.SessionTTL > 0 {
		_, _ = store.PruneExpiredSessions(s.sessionsRoot(), s.SessionTTL)
	}
	// Remove stale socket if no live daemon answers.
	if _, err := os.Stat(s.SockPath); err == nil {
		if conn, dialErr := net.DialTimeout("unix", s.SockPath, 200*time.Millisecond); dialErr == nil {
			conn.Close()
			return fmt.Errorf("seki daemon already running at %s", s.SockPath)
		}
		_ = os.Remove(s.SockPath)
	}

	ln, err := net.Listen("unix", s.SockPath)
	if err != nil {
		return err
	}
	s.ln = ln
	defer func() {
		ln.Close()
		_ = os.Remove(s.SockPath)
	}()

	go func() {
		select {
		case <-ctx.Done():
			s.Close()
		case <-s.shutdown:
		}
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.shutdown:
				return nil
			default:
				if errors.Is(err, net.ErrClosed) {
					return nil
				}
				continue
			}
		}
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) Close() {
	s.once.Do(func() {
		close(s.shutdown)
		if s.ln != nil {
			_ = s.ln.Close()
		}
		if s.runner != nil {
			s.runner.Close()
		}
	})
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	type rawMsg struct {
		data []byte
	}
	msgCh := make(chan rawMsg, 4)

	// Read frames in a dedicated goroutine so client disconnect / SIGINT /
	// socket destroy cancels connCtx immediately while dispatch is running.
	go func() {
		defer close(msgCh)
		scanner := bufio.NewScanner(conn)
		// Allow large cells (up to 4 MB).
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			cp := append([]byte(nil), scanner.Bytes()...)
			select {
			case msgCh <- rawMsg{data: cp}:
			case <-connCtx.Done():
				return
			}
		}
		cancelConn()
	}()

	enc := json.NewEncoder(conn)
	var writeMu sync.Mutex
	writeFrame := func(v any) {
		writeMu.Lock()
		_ = enc.Encode(v)
		writeMu.Unlock()
	}

	for msg := range msgCh {
		var req Request
		if err := json.Unmarshal(msg.data, &req); err != nil {
			writeFrame(Response{OK: false, Error: "invalid JSON request: " + err.Error()})
			continue
		}
		resp := s.dispatch(connCtx, &req, writeFrame)
		writeFrame(resp)
		if req.Method == "shutdown" {
			s.Close()
			return
		}
	}
}

func (s *Server) dispatch(ctx context.Context, req *Request, writeFrame func(any)) Response {
	switch req.Method {
	case "ping":
		return Response{OK: true}
	case "shutdown":
		return Response{OK: true}
	case "sessions":
		s.mu.Lock()
		names := make([]string, 0, len(s.sessions))
		for k := range s.sessions {
			names = append(names, k)
		}
		sort.Strings(names)
		infos := make([]SessionInfo, 0, len(names))
		for _, k := range names {
			st := s.sessions[k].store
			infos = append(infos, SessionInfo{
				ID:      k,
				Handles: len(st.ListHandles()),
				Effects: len(st.ListEffects()),
				Turns:   st.NextTurn() - 1,
			})
		}
		s.mu.Unlock()
		return Response{OK: true, Sessions: infos}
	case "eval":
		sess := s.getOrCreateSession(req.Session)
		sess.mu.Lock()
		if req.StreamSpawns && writeFrame != nil {
			sess.eval.OnSpawn = func(sp store.SpawnRequest) {
				spCopy := sp
				writeFrame(StreamEvent{Event: "spawn", Spawn: &spCopy})
			}
		}
		res := sess.eval.EvalCellWithOptions(ctx, req.Cell, req.Cwd, req.Env)
		sess.eval.OnSpawn = nil
		if err := sess.store.Save(); err != nil {
			sess.store.AddWarning(fmt.Sprintf("warning: failed to persist session %q: %v", sess.store.ID, err))
		}
		warnings := sess.store.DrainWarnings()
		sess.mu.Unlock()

		receipts := res.Receipts
		if len(warnings) > 0 {
			receipts = append(warnings, receipts...)
		}

		spawns := res.Spawns
		if req.StreamSpawns && writeFrame != nil {
			// Spawns were already streamed mid-cell via StreamEvent frames.
			spawns = nil
		}
		resp := Response{
			OK:           res.Failure == nil,
			Turn:         res.Turn,
			Receipts:     receipts,
			Emits:        res.Emits,
			Compactions:  res.Compactions,
			Spawns:       spawns,
			Returned:     res.Returned,
			ReturnStatus: res.ReturnStatus,
		}
		if res.Failure != nil {
			resp.Error = res.Failure.Error
			resp.Failure = &FailurePayload{
				Step:             res.Failure.Step,
				Error:            res.Failure.Error,
				SalvagedHandles:  res.Failure.SalvagedHandles,
				EffectsCommitted: res.Failure.EffectsCommitted,
				Formatted:        res.Failure.Format(),
			}
		}
		return resp
	case "check_irreversible":
		cell, err := lang.ParseCell(req.Cell)
		if err != nil {
			// Let normal eval/preflight report the syntax error cleanly.
			return Response{OK: true, Irreversible: false}
		}
		var bodies map[string][]lang.Stmt
		if st, ok := s.GetExistingStore(req.Session); ok {
			bodies = st.RecipeBodies()
		}
		reasons := preflight.DetectIrreversible(cell, bodies)
		return Response{
			OK:                  true,
			Irreversible:        len(reasons) > 0,
			IrreversibleReasons: reasons,
		}
	case "agent_complete":
		return s.handleAgentComplete(req)
	case "agent_reconcile":
		return s.handleAgentReconcile(req)
	default:
		return Response{OK: false, Error: fmt.Sprintf("unknown method %q", req.Method)}
	}
}

// handleAgentComplete finalizes a child agent on its parent session without
// locking parent sess.mu so any concurrent a1.wait() / wait_all() call wakes
// immediately without deadlock.
func (s *Server) handleAgentComplete(req *Request) Response {
	p := req.AgentComplete
	if p == nil || p.AgentID == "" {
		return Response{OK: false, Error: "agent_complete requires agent_complete.agent_id"}
	}
	parent := s.getOrCreateSession(req.Session)
	snap, ok := parent.store.SnapshotAgent(p.AgentID)
	if !ok {
		return Response{OK: false, Error: fmt.Sprintf("unknown agent %q in session %q", p.AgentID, req.Session)}
	}

	child := s.getOrCreateSession(snap.ChildSession)
	ret := child.store.GetReturn()
	salvage := child.store.SnapshotHandlesAsRecord()
	effects := child.store.ListEffects()

	status := p.Status
	narrative := p.LastText
	var rendered string
	var export *val.RecordVal
	if ret != nil {
		status = ret.Status
		narrative = ret.Narrative
		rendered = ret.Rendered
		export = ret.Export
	} else {
		if status == "" {
			status = "stopped"
		}
		if narrative == "" && p.Error != "" {
			narrative = p.Error
		}
	}

	delivered := true
	if p.Delivered != nil {
		delivered = *p.Delivered
	}
	completed, alreadyNotified, err := parent.store.CompleteAgent(
		p.AgentID,
		status,
		narrative,
		rendered,
		export,
		salvage,
		effects,
		p.Transcript,
		p.Tokens,
		p.Error,
		delivered,
	)
	if err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	_ = parent.store.Save()
	_ = child.store.Save()
	notif := ""
	if !alreadyNotified {
		notif = store.FormatAgentNotification(completed)
	}
	return Response{
		OK:              true,
		Notification:    notif,
		AlreadyNotified: alreadyNotified,
	}
}

// handleAgentReconcile runs on host session_start (e.g. `pi --resume`). Any
// orphaned "running" agents from a prior exited/crashed host process are
// finalized as "aborted" with their child L2 salvage + effect_log, and any
// terminal agents not yet delivered to trunk's L1 are returned once and marked
// notified.
func (s *Server) handleAgentReconcile(req *Request) Response {
	st, ok := s.GetExistingStore(req.Session)
	if !ok {
		return Response{OK: true}
	}
	agents := st.ListAgents()
	var notices []string
	dirty := false
	for _, a := range agents {
		if !a.IsTerminal() {
			var salvage *val.RecordVal
			var effects []store.EffectEntry
			status := "aborted"
			narrative := "aborted when the previous host session exited"
			var rendered string
			var export *val.RecordVal
			if child, ok := s.GetExistingStore(a.ChildSession); ok {
				salvage = child.SnapshotHandlesAsRecord()
				effects = child.ListEffects()
				if ret := child.GetReturn(); ret != nil {
					status = ret.Status
					narrative = ret.Narrative
					rendered = ret.Rendered
					export = ret.Export
				}
			}
			completed, _, err := st.CompleteAgent(
				a.ID,
				status,
				narrative,
				rendered,
				export,
				salvage,
				effects,
				a.Transcript,
				a.Tokens,
				a.Error,
				true,
			)
			if err == nil {
				notices = append(notices, store.FormatAgentNotification(completed))
				dirty = true
			}
			continue
		}
		if !a.Notified {
			if a.Salvage == nil {
				if child, ok := s.GetExistingStore(a.ChildSession); ok {
					a.Salvage = child.SnapshotHandlesAsRecord()
					if len(a.EffectsCommitted) == 0 {
						a.EffectsCommitted = child.ListEffects()
					}
				}
			}
			st.MarkAgentNotified(a.ID)
			notices = append(notices, store.FormatAgentNotification(a))
			dirty = true
		}
	}
	if dirty {
		_ = st.Save()
	}
	return Response{
		OK:           true,
		Notification: strings.Join(notices, "\n\n"),
	}
}

// Send sends one request to a running daemon at sockPath.
func Send(sockPath string, req Request) (*Response, error) {
	return SendContext(context.Background(), sockPath, req)
}

// SendContext sends one request and closes the connection immediately if ctx
// is canceled (e.g. SIGINT), interrupting the active statement in the daemon.
func SendContext(ctx context.Context, sockPath string, req Request) (*Response, error) {
	var d net.Dialer
	d.Timeout = 2 * time.Second
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	if !scanner.Scan() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("daemon closed connection without response")
	}
	var resp Response
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EnsureRunning pings the daemon and auto-spawns `seki daemon` in the
// background if it isn't listening yet.
func EnsureRunning(sockPath string) error {
	if _, err := Send(sockPath, Request{Method: "ping"}); err == nil {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := osExec.Command(exe, "daemon", "--sock", sockPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start seki daemon: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Send(sockPath, Request{Method: "ping"}); err == nil {
			return nil
		}
		time.Sleep(30 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for seki daemon at %s", sockPath)
}
