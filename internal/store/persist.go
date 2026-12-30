package store

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Nelathan/seki/internal/lang"
	"github.com/Nelathan/seki/internal/val"
)

const DefaultSpillBytes = 8 * 1024 // 8 KB: keeps session.json small in long sessions
const DefaultSessionTTL = 7 * 24 * time.Hour

var safeIDRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// SafeSessionDirName maps an arbitrary session ID to a collision-free,
// filesystem-safe directory name by combining a sanitized prefix with a short
// SHA-256 hash of the original ID.
func SafeSessionDirName(id string) string {
	if id == "" {
		id = "default"
	}
	clean := safeIDRe.ReplaceAllString(id, "_")
	if clean == "" || clean == "." || clean == ".." {
		clean = "session"
	}
	if len(clean) > 48 {
		clean = clean[:48]
	}
	sum := sha256.Sum256([]byte(id))
	return clean + "-" + hex.EncodeToString(sum[:4])
}

type sessionSnapshot struct {
	Version       int                `json:"version"`
	ID            string             `json:"id"`
	UpdatedAt     time.Time          `json:"updated_at"`
	NextAutoID    int                `json:"next_auto_id"`
	IsSubAgent    bool               `json:"is_sub_agent,omitempty"`
	ParentSession string             `json:"parent_session,omitempty"`
	AgentID       string             `json:"agent_id,omitempty"`
	NextAgentID   int                `json:"next_agent_id,omitempty"`
	Handles       []persistedHandle  `json:"handles"`
	Recipes       []persistedRecipe  `json:"recipes,omitempty"`
	Effects       []EffectEntry      `json:"effects,omitempty"`
	Turns         []TurnRecord       `json:"turns,omitempty"`
	Compactions   []CompactionRecord `json:"compactions,omitempty"`
	Agents        []persistedAgent   `json:"agents,omitempty"`
}

type persistedAgent struct {
	ID               string        `json:"id"`
	HandleName       string        `json:"handle_name,omitempty"`
	Kind             string        `json:"kind"`
	OriginKind       string        `json:"origin_kind,omitempty"`
	ChildSession     string        `json:"child_session"`
	ParentAgent      string        `json:"parent_agent,omitempty"`
	Goal             string        `json:"goal"`
	Model            string        `json:"model,omitempty"`
	Prompt           string        `json:"prompt,omitempty"`
	TimeoutMs        int64         `json:"timeout_ms,omitempty"`
	MaxTokens        int64         `json:"max_tokens,omitempty"`
	Status           string        `json:"status"`
	Narrative        string        `json:"narrative,omitempty"`
	Rendered         string        `json:"rendered,omitempty"`
	Export           *encodedValue `json:"export,omitempty"`
	Salvage          *encodedValue `json:"salvage,omitempty"`
	EffectsCommitted []EffectEntry `json:"effects_committed,omitempty"`
	Transcript       string        `json:"transcript,omitempty"`
	Tokens           int64         `json:"tokens,omitempty"`
	Error            string        `json:"error,omitempty"`
	Notified         bool          `json:"notified,omitempty"`
	StartedAt        time.Time     `json:"started_at"`
	FinishedAt       time.Time     `json:"finished_at,omitempty"`
}

type persistedHandle struct {
	Name       string          `json:"name"`
	Value      encodedValue    `json:"value"`
	Exit       *persistedExit  `json:"exit,omitempty"`
	DurationNs int64           `json:"duration_ns"`
	Effect     val.EffectClass `json:"effect"`
	CreatedAt  time.Time       `json:"created_at"`
}

type persistedExit struct {
	Code       int             `json:"code"`
	DurationNs int64           `json:"duration_ns"`
	Effect     val.EffectClass `json:"effect"`
	TimedOut   bool            `json:"timed_out,omitempty"`
}

type persistedRecipe struct {
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

type spilledLinesPayload struct {
	Lines           []string `json:"lines"`
	Bytes           int      `json:"bytes"`
	StartLine       int      `json:"start_line,omitempty"`
	TrailingNewline bool     `json:"trailing_newline,omitempty"`
	HasStreams      bool     `json:"has_streams,omitempty"`
	Stdout          []string `json:"stdout,omitempty"`
	Stderr          []string `json:"stderr,omitempty"`
}

type encodedValue struct {
	Kind            val.Kind                  `json:"kind"`
	SpillFile       string                    `json:"spill_file,omitempty"`
	DataB64         string                    `json:"data_b64,omitempty"`
	Lines           []string                  `json:"lines,omitempty"`
	Bytes           int                       `json:"bytes,omitempty"`
	StartLine       int                       `json:"start_line,omitempty"`
	TrailingNewline bool                      `json:"trailing_newline,omitempty"`
	HasStreams      bool                      `json:"has_streams,omitempty"`
	Stdout          []string                  `json:"stdout,omitempty"`
	Stderr          []string                  `json:"stderr,omitempty"`
	Columns         []string                  `json:"columns,omitempty"`
	Rows            []map[string]encodedValue `json:"rows,omitempty"`
	Order           []string                  `json:"order,omitempty"`
	Fields          map[string]encodedValue   `json:"fields,omitempty"`
	RawJson         string                    `json:"raw_json,omitempty"`
	Exit            *persistedExit            `json:"exit,omitempty"`
	JobID           string                    `json:"job_id,omitempty"`
	JobCmd          string                    `json:"job_cmd,omitempty"`
	JobTarget       string                    `json:"job_target,omitempty"`
	JobStatus       string                    `json:"job_status,omitempty"`
	AgentID         string                    `json:"agent_id,omitempty"`
	AgentKind       string                    `json:"agent_kind,omitempty"`
	ChildSession    string                    `json:"child_session,omitempty"`
	AgentGoal       string                    `json:"agent_goal,omitempty"`
	AgentModel      string                    `json:"agent_model,omitempty"`
	ParentAgent     string                    `json:"parent_agent,omitempty"`
	AgentTranscript string                    `json:"agent_transcript,omitempty"`
	Hops            []val.TargetHop           `json:"hops,omitempty"`
	WorkDir         string                    `json:"work_dir,omitempty"`
	Str             string                    `json:"str,omitempty"`
	Int             int64                     `json:"int,omitempty"`
	Float           float64                   `json:"float,omitempty"`
	Bool            bool                      `json:"bool,omitempty"`
	DurationNs      int64                     `json:"duration_ns,omitempty"`
	Items           []encodedValue            `json:"items,omitempty"`
}

// OpenSessionStore creates or reloads a disk-backed SessionStore under dir.
// Large Lines/Blob handles (>= spillBytes) are content-addressed under dir/blobs/.
func OpenSessionStore(id, dir string, spillBytes int) (*SessionStore, error) {
	if spillBytes <= 0 {
		spillBytes = DefaultSpillBytes
	}
	st := NewSessionStore(id)
	st.dir = dir
	st.spillBytes = spillBytes

	snapPath := filepath.Join(dir, "session.json")
	raw, err := os.ReadFile(snapPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Even if session.json was never written (e.g. daemon crashed on
			// turn 1 mid-cell), replay any durable pre-execution effects.jsonl.
			if walEffects, walErr := readEffectLog(dir); walErr == nil && len(walEffects) > 0 {
				st.effects = walEffects
			}
			return st, nil
		}
		return nil, err
	}

	var snap sessionSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		// Preserve the damaged snapshot for inspection and keep disk-backed
		// persistence enabled so subsequent handles are NOT silently lost.
		backup := fmt.Sprintf("%s.corrupt.%d", snapPath, time.Now().UTC().UnixNano())
		_ = os.Rename(snapPath, backup)
		if walEffects, walErr := readEffectLog(dir); walErr == nil && len(walEffects) > 0 {
			st.effects = walEffects
		}
		st.AddWarning(fmt.Sprintf("warning: corrupt session snapshot %s moved to %s (%v); started fresh persistent session", snapPath, filepath.Base(backup), err))
		return st, nil
	}
	st.nextAutoID = snap.NextAutoID
	st.IsSubAgent = snap.IsSubAgent
	st.ParentSession = snap.ParentSession
	st.AgentID = snap.AgentID
	st.nextAgentID = snap.NextAgentID
	st.effects = append([]EffectEntry(nil), snap.Effects...)
	if walEffects, walErr := readEffectLog(dir); walErr == nil && len(walEffects) > 0 {
		maxSeq := 0
		for _, e := range st.effects {
			if e.Seq > maxSeq {
				maxSeq = e.Seq
			}
		}
		for _, e := range walEffects {
			if e.Seq > maxSeq {
				st.effects = append(st.effects, e)
				maxSeq = e.Seq
			}
		}
	}
	st.turns = append([]TurnRecord(nil), snap.Turns...)
	st.compactions = append([]CompactionRecord(nil), snap.Compactions...)

	blobsDir := filepath.Join(dir, "blobs")
	for _, ph := range snap.Handles {
		v, err := decodeValue(ph.Value, blobsDir)
		if err != nil {
			st.AddWarning(fmt.Sprintf("warning: skipped handle %q during restore: %v", ph.Name, err))
			continue
		}
		var ex *val.ExitVal
		if ph.Exit != nil {
			ex = &val.ExitVal{
				Code:     ph.Exit.Code,
				Duration: time.Duration(ph.Exit.DurationNs),
				Effect:   ph.Exit.Effect,
				TimedOut: ph.Exit.TimedOut,
			}
		}
		st.handles[ph.Name] = &HandleEntry{
			Name:      ph.Name,
			Value:     v,
			Exit:      ex,
			Duration:  time.Duration(ph.DurationNs),
			Effect:    ph.Effect,
			CreatedAt: ph.CreatedAt,
		}
		st.handleOrder = append(st.handleOrder, ph.Name)
		if ph.Value.SpillFile != "" {
			st.spillRefs[ph.Name] = ph.Value.SpillFile
		}
	}

	for _, pr := range snap.Recipes {
		cell, err := lang.ParseCell(pr.Source)
		if err != nil || len(cell.Stmts) != 1 {
			st.AddWarning(fmt.Sprintf("warning: skipped recipe %q during restore: invalid stored source", pr.Name))
			continue
		}
		fnStmt, ok := cell.Stmts[0].(*lang.FnStmt)
		if !ok {
			st.AddWarning(fmt.Sprintf("warning: skipped recipe %q during restore: expected fn statement", pr.Name))
			continue
		}
		st.recipes[pr.Name] = &RecipeEntry{
			Name:      fnStmt.Name,
			Params:    fnStmt.Params,
			Body:      fnStmt.Body,
			Source:    pr.Source,
			CreatedAt: pr.CreatedAt,
		}
		st.recipeOrder = append(st.recipeOrder, pr.Name)
	}

	for _, pa := range snap.Agents {
		status := pa.Status
		notified := pa.Notified
		if status == "running" {
			status = "aborted"
			notified = false
		}
		var expRec, salvRec *val.RecordVal
		if pa.Export != nil {
			if dv, err := decodeValue(*pa.Export, blobsDir); err == nil {
				if rv, ok := dv.(*val.RecordVal); ok {
					expRec = rv
				}
			}
		}
		if pa.Salvage != nil {
			if dv, err := decodeValue(*pa.Salvage, blobsDir); err == nil {
				if rv, ok := dv.(*val.RecordVal); ok {
					salvRec = rv
				}
			}
		}
		doneCh := make(chan struct{})
		close(doneCh)
		st.agents[pa.ID] = &AgentRecord{
			ID:               pa.ID,
			HandleName:       pa.HandleName,
			Kind:             pa.Kind,
			OriginKind:       pa.OriginKind,
			ChildSession:     pa.ChildSession,
			ParentAgent:      pa.ParentAgent,
			Goal:             pa.Goal,
			Model:            pa.Model,
			Prompt:           pa.Prompt,
			TimeoutMs:        pa.TimeoutMs,
			MaxTokens:        pa.MaxTokens,
			Status:           status,
			Narrative:        pa.Narrative,
			Rendered:         pa.Rendered,
			Export:           expRec,
			Salvage:          salvRec,
			EffectsCommitted: append([]EffectEntry(nil), pa.EffectsCommitted...),
			Transcript:       pa.Transcript,
			Tokens:           pa.Tokens,
			Error:            pa.Error,
			Notified:         notified,
			StartedAt:        pa.StartedAt,
			FinishedAt:       pa.FinishedAt,
			done:             doneCh,
		}
		st.agentOrder = append(st.agentOrder, pa.ID)
	}

	return st, nil
}

// Save atomically persists the session snapshot and spills large handles to blobs/.
func (s *SessionStore) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	blobsDir := filepath.Join(s.dir, "blobs")

	snap := sessionSnapshot{
		Version:       1,
		ID:            s.ID,
		UpdatedAt:     time.Now().UTC(),
		NextAutoID:    s.nextAutoID,
		IsSubAgent:    s.IsSubAgent,
		ParentSession: s.ParentSession,
		AgentID:       s.AgentID,
		NextAgentID:   s.nextAgentID,
		Handles:       make([]persistedHandle, 0, len(s.handleOrder)),
		Recipes:       make([]persistedRecipe, 0, len(s.recipeOrder)),
		Effects:       s.effects,
		Turns:         s.turns,
		Compactions:   s.compactions,
		Agents:        make([]persistedAgent, 0, len(s.agentOrder)),
	}

	for _, name := range s.handleOrder {
		h := s.handles[name]
		ev, spillFile, err := encodeValue(h.Value, blobsDir, s.spillBytes, s.spillRefs[name])
		if err != nil {
			return fmt.Errorf("persist handle %q: %w", name, err)
		}
		if spillFile != "" {
			s.spillRefs[name] = spillFile
		}
		var ex *persistedExit
		if h.Exit != nil {
			ex = &persistedExit{
				Code:       h.Exit.Code,
				DurationNs: int64(h.Exit.Duration),
				Effect:     h.Exit.Effect,
				TimedOut:   h.Exit.TimedOut,
			}
		}
		snap.Handles = append(snap.Handles, persistedHandle{
			Name:       h.Name,
			Value:      ev,
			Exit:       ex,
			DurationNs: int64(h.Duration),
			Effect:     h.Effect,
			CreatedAt:  h.CreatedAt,
		})
	}

	for _, name := range s.recipeOrder {
		r := s.recipes[name]
		snap.Recipes = append(snap.Recipes, persistedRecipe{
			Name:      r.Name,
			Source:    r.Source,
			CreatedAt: r.CreatedAt,
		})
	}

	for _, id := range s.agentOrder {
		a := s.agents[id]
		var expEnc, salvEnc *encodedValue
		if a.Export != nil {
			if ev, _, err := encodeValue(a.Export, blobsDir, s.spillBytes, ""); err == nil {
				expEnc = &ev
			}
		}
		if a.Salvage != nil {
			if ev, _, err := encodeValue(a.Salvage, blobsDir, s.spillBytes, ""); err == nil {
				salvEnc = &ev
			}
		}
		snap.Agents = append(snap.Agents, persistedAgent{
			ID:               a.ID,
			HandleName:       a.HandleName,
			Kind:             a.Kind,
			OriginKind:       a.OriginKind,
			ChildSession:     a.ChildSession,
			ParentAgent:      a.ParentAgent,
			Goal:             a.Goal,
			Model:            a.Model,
			Prompt:           a.Prompt,
			TimeoutMs:        a.TimeoutMs,
			MaxTokens:        a.MaxTokens,
			Status:           a.Status,
			Narrative:        a.Narrative,
			Rendered:         a.Rendered,
			Export:           expEnc,
			Salvage:          salvEnc,
			EffectsCommitted: a.EffectsCommitted,
			Transcript:       a.Transcript,
			Tokens:           a.Tokens,
			Error:            a.Error,
			Notified:         a.Notified,
			StartedAt:        a.StartedAt,
			FinishedAt:       a.FinishedAt,
		})
	}

	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}

	tmpPath := filepath.Join(s.dir, "session.json.tmp")
	finalPath := filepath.Join(s.dir, "session.json")
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, finalPath)
}

func appendEffectLog(dir string, e EffectEntry) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(filepath.Join(dir, "effects.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func readEffectLog(dir string) ([]EffectEntry, error) {
	f, err := os.Open(filepath.Join(dir, "effects.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []EffectEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 16*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e EffectEntry
		if err := json.Unmarshal([]byte(line), &e); err == nil {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

func writeSpillBlob(blobsDir, ext string, payload []byte) (string, error) {
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	fileName := hex.EncodeToString(sum[:16]) + ext
	fullPath := filepath.Join(blobsDir, fileName)
	if _, err := os.Stat(fullPath); err == nil {
		return fileName, nil
	}
	tmpPath := fullPath + ".tmp"
	if err := os.WriteFile(tmpPath, payload, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, fullPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return fileName, nil
}

func encodeValue(v val.Value, blobsDir string, spillBytes int, existingSpill string) (encodedValue, string, error) {
	if v == nil {
		return encodedValue{Kind: val.KindNull}, "", nil
	}
	switch x := v.(type) {
	case *val.BlobVal:
		if spillBytes > 0 && len(x.Data) >= spillBytes && blobsDir != "" {
			if existingSpill != "" {
				if _, err := os.Stat(filepath.Join(blobsDir, existingSpill)); err == nil {
					return encodedValue{Kind: val.KindBlob, SpillFile: existingSpill, Bytes: len(x.Data)}, existingSpill, nil
				}
			}
			sf, err := writeSpillBlob(blobsDir, ".bin", x.Data)
			if err != nil {
				return encodedValue{}, "", err
			}
			return encodedValue{Kind: val.KindBlob, SpillFile: sf, Bytes: len(x.Data)}, sf, nil
		}
		return encodedValue{Kind: val.KindBlob, DataB64: base64.StdEncoding.EncodeToString(x.Data), Bytes: len(x.Data)}, "", nil

	case *val.LinesVal:
		if spillBytes > 0 && x.Bytes >= spillBytes && blobsDir != "" {
			if existingSpill != "" {
				if _, err := os.Stat(filepath.Join(blobsDir, existingSpill)); err == nil {
					return encodedValue{Kind: val.KindLines, SpillFile: existingSpill, Bytes: x.Bytes}, existingSpill, nil
				}
			}
			raw, err := json.Marshal(spilledLinesPayload{
				Lines:           x.Lines,
				Bytes:           x.Bytes,
				StartLine:       x.StartLine,
				TrailingNewline: x.TrailingNewline,
				HasStreams:      x.HasStreams,
				Stdout:          x.Stdout,
				Stderr:          x.Stderr,
			})
			if err != nil {
				return encodedValue{}, "", err
			}
			sf, err := writeSpillBlob(blobsDir, ".lines.json", raw)
			if err != nil {
				return encodedValue{}, "", err
			}
			return encodedValue{Kind: val.KindLines, SpillFile: sf, Bytes: x.Bytes, StartLine: x.StartLine, TrailingNewline: x.TrailingNewline}, sf, nil
		}
		return encodedValue{
			Kind:            val.KindLines,
			Lines:           x.Lines,
			Bytes:           x.Bytes,
			StartLine:       x.StartLine,
			TrailingNewline: x.TrailingNewline,
			HasStreams:      x.HasStreams,
			Stdout:          x.Stdout,
			Stderr:          x.Stderr,
		}, "", nil

	case *val.TableVal:
		rows := make([]map[string]encodedValue, len(x.Rows))
		for i, r := range x.Rows {
			er := make(map[string]encodedValue, len(r))
			for k, cell := range r {
				ev, _, err := encodeValue(cell, "", 0, "")
				if err != nil {
					return encodedValue{}, "", err
				}
				er[k] = ev
			}
			rows[i] = er
		}
		return encodedValue{Kind: val.KindTable, Columns: x.Columns, Rows: rows}, "", nil

	case *val.RecordVal:
		fields := make(map[string]encodedValue, len(x.Fields))
		for k, fv := range x.Fields {
			ev, _, err := encodeValue(fv, blobsDir, spillBytes, "")
			if err != nil {
				return encodedValue{}, "", err
			}
			fields[k] = ev
		}
		return encodedValue{Kind: val.KindRecord, Order: x.Order, Fields: fields}, "", nil

	case *val.JsonVal:
		if spillBytes > 0 && len(x.Raw) >= spillBytes && blobsDir != "" {
			if existingSpill != "" {
				if _, err := os.Stat(filepath.Join(blobsDir, existingSpill)); err == nil {
					return encodedValue{Kind: val.KindJson, SpillFile: existingSpill, Bytes: len(x.Raw)}, existingSpill, nil
				}
			}
			sf, err := writeSpillBlob(blobsDir, ".json", x.Raw)
			if err != nil {
				return encodedValue{}, "", err
			}
			return encodedValue{Kind: val.KindJson, SpillFile: sf, Bytes: len(x.Raw)}, sf, nil
		}
		return encodedValue{Kind: val.KindJson, RawJson: string(x.Raw)}, "", nil

	case *val.ExitVal:
		return encodedValue{
			Kind: val.KindExit,
			Exit: &persistedExit{
				Code:       x.Code,
				DurationNs: int64(x.Duration),
				Effect:     x.Effect,
				TimedOut:   x.TimedOut,
			},
		}, "", nil

	case *val.RunningHandleVal:
		return encodedValue{
			Kind:      val.KindRunningHandle,
			JobID:     x.ID,
			JobCmd:    x.Cmd,
			JobTarget: x.TargetDesc,
			JobStatus: x.Status,
		}, "", nil

	case *val.AgentVal:
		return encodedValue{
			Kind:            val.KindAgent,
			AgentID:         x.ID,
			AgentKind:       x.KindName,
			ChildSession:    x.ChildSession,
			AgentGoal:       x.Goal,
			AgentModel:      x.Model,
			ParentAgent:     x.ParentAgent,
			AgentTranscript: x.Transcript,
		}, "", nil

	case *val.TargetVal:
		return encodedValue{Kind: val.KindTarget, Hops: x.Hops, WorkDir: x.WorkDir}, "", nil

	case *val.StringVal:
		return encodedValue{Kind: val.KindString, Str: x.V}, "", nil
	case *val.IntVal:
		return encodedValue{Kind: val.KindInt, Int: x.V}, "", nil
	case *val.FloatVal:
		return encodedValue{Kind: val.KindFloat, Float: x.V}, "", nil
	case *val.BoolVal:
		return encodedValue{Kind: val.KindBool, Bool: x.V}, "", nil
	case *val.DurationVal:
		return encodedValue{Kind: val.KindDuration, DurationNs: int64(x.V)}, "", nil
	case *val.ListVal:
		items := make([]encodedValue, len(x.Items))
		for i, it := range x.Items {
			ev, _, err := encodeValue(it, "", 0, "")
			if err != nil {
				return encodedValue{}, "", err
			}
			items[i] = ev
		}
		return encodedValue{Kind: val.KindList, Items: items}, "", nil
	case *val.NullVal:
		return encodedValue{Kind: val.KindNull}, "", nil
	default:
		return encodedValue{}, "", fmt.Errorf("unsupported value kind %s", v.Kind())
	}
}

func decodeValue(ev encodedValue, blobsDir string) (val.Value, error) {
	switch ev.Kind {
	case val.KindBlob:
		if ev.SpillFile != "" {
			data, err := os.ReadFile(filepath.Join(blobsDir, filepath.Base(ev.SpillFile)))
			if err != nil {
				return nil, err
			}
			return &val.BlobVal{Data: data}, nil
		}
		data, err := base64.StdEncoding.DecodeString(ev.DataB64)
		if err != nil {
			return nil, err
		}
		return &val.BlobVal{Data: data}, nil

	case val.KindLines:
		if ev.SpillFile != "" {
			raw, err := os.ReadFile(filepath.Join(blobsDir, filepath.Base(ev.SpillFile)))
			if err != nil {
				return nil, err
			}
			var p spilledLinesPayload
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			return &val.LinesVal{
				Lines:           p.Lines,
				Bytes:           p.Bytes,
				StartLine:       p.StartLine,
				TrailingNewline: p.TrailingNewline,
				HasStreams:      p.HasStreams,
				Stdout:          p.Stdout,
				Stderr:          p.Stderr,
			}, nil
		}
		return &val.LinesVal{
			Lines:           ev.Lines,
			Bytes:           ev.Bytes,
			StartLine:       ev.StartLine,
			TrailingNewline: ev.TrailingNewline,
			HasStreams:      ev.HasStreams,
			Stdout:          ev.Stdout,
			Stderr:          ev.Stderr,
		}, nil

	case val.KindTable:
		rows := make([]map[string]val.Value, len(ev.Rows))
		for i, er := range ev.Rows {
			r := make(map[string]val.Value, len(er))
			for k, cell := range er {
				dv, err := decodeValue(cell, blobsDir)
				if err != nil {
					return nil, err
				}
				r[k] = dv
			}
			rows[i] = r
		}
		return &val.TableVal{Columns: ev.Columns, Rows: rows}, nil

	case val.KindRecord:
		fields := make(map[string]val.Value, len(ev.Fields))
		for k, fv := range ev.Fields {
			dv, err := decodeValue(fv, blobsDir)
			if err != nil {
				return nil, err
			}
			fields[k] = dv
		}
		return val.NewRecord(ev.Order, fields), nil

	case val.KindJson:
		if ev.SpillFile != "" {
			raw, err := os.ReadFile(filepath.Join(blobsDir, filepath.Base(ev.SpillFile)))
			if err != nil {
				return nil, err
			}
			return val.NewJson(raw)
		}
		return val.NewJson([]byte(ev.RawJson))

	case val.KindExit:
		if ev.Exit == nil {
			return &val.ExitVal{}, nil
		}
		return &val.ExitVal{
			Code:     ev.Exit.Code,
			Duration: time.Duration(ev.Exit.DurationNs),
			Effect:   ev.Exit.Effect,
			TimedOut: ev.Exit.TimedOut,
		}, nil

	case val.KindRunningHandle:
		status := ev.JobStatus
		if status == "running" {
			status = "lost_on_restart"
		}
		return &val.RunningHandleVal{
			ID:         ev.JobID,
			Cmd:        ev.JobCmd,
			TargetDesc: ev.JobTarget,
			Status:     status,
		}, nil

	case val.KindAgent:
		return &val.AgentVal{
			ID:           ev.AgentID,
			KindName:     ev.AgentKind,
			ChildSession: ev.ChildSession,
			Goal:         ev.AgentGoal,
			Model:        ev.AgentModel,
			ParentAgent:  ev.ParentAgent,
			Transcript:   ev.AgentTranscript,
		}, nil

	case val.KindTarget:
		return &val.TargetVal{Hops: ev.Hops, WorkDir: ev.WorkDir}, nil

	case val.KindString:
		return &val.StringVal{V: ev.Str}, nil
	case val.KindInt:
		return &val.IntVal{V: ev.Int}, nil
	case val.KindFloat:
		return &val.FloatVal{V: ev.Float}, nil
	case val.KindBool:
		return &val.BoolVal{V: ev.Bool}, nil
	case val.KindDuration:
		return &val.DurationVal{V: time.Duration(ev.DurationNs)}, nil
	case val.KindList:
		items := make([]val.Value, len(ev.Items))
		for i, it := range ev.Items {
			dv, err := decodeValue(it, blobsDir)
			if err != nil {
				return nil, err
			}
			items[i] = dv
		}
		return &val.ListVal{Items: items}, nil
	case val.KindNull, "None", "":
		return &val.NullVal{}, nil
	default:
		return nil, fmt.Errorf("unknown persisted value kind %q", ev.Kind)
	}
}

// PruneExpiredSessions removes persisted session directories whose last update
// is older than ttl. A non-positive ttl disables pruning.
func PruneExpiredSessions(sessionsRoot string, ttl time.Duration) (int, error) {
	if ttl <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().UTC().Add(-ttl)
	removed := 0
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		sessDir := filepath.Join(sessionsRoot, ent.Name())
		snapPath := filepath.Join(sessDir, "session.json")
		updatedAt := time.Time{}
		if raw, err := os.ReadFile(snapPath); err == nil {
			var header struct {
				UpdatedAt time.Time `json:"updated_at"`
			}
			if json.Unmarshal(raw, &header) == nil && !header.UpdatedAt.IsZero() {
				updatedAt = header.UpdatedAt
			}
		}
		if updatedAt.IsZero() {
			if info, err := ent.Info(); err == nil {
				updatedAt = info.ModTime().UTC()
			}
		}
		if !updatedAt.IsZero() && updatedAt.Before(cutoff) {
			if err := os.RemoveAll(sessDir); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}
