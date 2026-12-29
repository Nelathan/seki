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
	"sync"
	"syscall"
	"time"

	"github.com/Nelathan/seki/internal/eval"
	"github.com/Nelathan/seki/internal/exec"
	"github.com/Nelathan/seki/internal/store"
)

// Request is a newline-delimited JSON-RPC request over the daemon Unix socket.
type Request struct {
	Method  string `json:"method"`            // "ping", "eval", "sessions", "shutdown"
	Session string `json:"session,omitempty"` // defaults to "default"
	Cell    string `json:"cell,omitempty"`
	Cwd     string `json:"cwd,omitempty"` // caller working directory for local()
}

// Response is a newline-delimited JSON-RPC response.
type Response struct {
	OK          bool                     `json:"ok"`
	Error       string                   `json:"error,omitempty"`
	Turn        int                      `json:"turn,omitempty"`
	Receipts    []string                 `json:"receipts,omitempty"`
	Emits       []eval.EmitOutput        `json:"emits,omitempty"`
	Compactions []store.CompactionRecord `json:"compactions,omitempty"`
	Failure     *FailurePayload          `json:"failure,omitempty"`
	Sessions    []SessionInfo            `json:"sessions,omitempty"`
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
		}
	}
	if st == nil {
		st = store.NewSessionStore(id)
	}
	sess := &session{
		store: st,
		eval:  eval.New(st, s.runner),
	}
	s.sessions[id] = sess
	return sess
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
	})
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	// Allow large cells (up to 4 MB).
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(conn)

	for scanner.Scan() {
		var req Request
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = enc.Encode(Response{OK: false, Error: "invalid JSON request: " + err.Error()})
			continue
		}
		resp := s.dispatch(ctx, &req)
		_ = enc.Encode(resp)
		if req.Method == "shutdown" {
			s.Close()
			return
		}
	}
}

func (s *Server) dispatch(ctx context.Context, req *Request) Response {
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
		res := sess.eval.EvalCellWithCwd(ctx, req.Cell, req.Cwd)
		_ = sess.store.Save()
		sess.mu.Unlock()

		resp := Response{
			OK:          res.Failure == nil,
			Turn:        res.Turn,
			Receipts:    res.Receipts,
			Emits:       res.Emits,
			Compactions: res.Compactions,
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
	default:
		return Response{OK: false, Error: fmt.Sprintf("unknown method %q", req.Method)}
	}
}

// Send sends one request to a running daemon at sockPath.
func Send(sockPath string, req Request) (*Response, error) {
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	if !scanner.Scan() {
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
