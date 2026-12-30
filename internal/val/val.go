package val

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind identifies the immutable runtime type of a seki value.
type Kind string

const (
	KindBlob          Kind = "Blob"
	KindLines         Kind = "Lines"
	KindTable         Kind = "Table"
	KindRecord        Kind = "Record"
	KindJson          Kind = "Json"
	KindExit          Kind = "Exit"
	KindRunningHandle Kind = "RunningHandle"
	KindAgent         Kind = "Agent"
	KindTarget        Kind = "Target"
	KindString        Kind = "String"
	KindInt           Kind = "Int"
	KindFloat         Kind = "Float"
	KindBool          Kind = "Bool"
	KindDuration      Kind = "Duration"
	KindList          Kind = "List"
	KindNull          Kind = "Null"
)

// EffectClass is the honest side-effect classification of every callable.
type EffectClass string

const (
	EffectReadonly     EffectClass = "@readonly"
	EffectCompensable  EffectClass = "@compensable"
	EffectIrreversible EffectClass = "@irreversible"
)

// HandleMeta is the lightweight static summary of an L2 handle used by preflight.
type HandleMeta struct {
	Kind     Kind
	ByteSize int
}

// Value is the sealed interface for all immutable seki values.
type Value interface {
	Kind() Kind
	Summary() string
	Project() []byte
	isValue()
}

// --- Core handle types ---

type BlobVal struct {
	Data []byte
}

func (b *BlobVal) Kind() Kind { return KindBlob }
func (b *BlobVal) Summary() string {
	return fmt.Sprintf("Blob(%s)", FormatBytes(len(b.Data)))
}
func (b *BlobVal) Project() []byte { return b.Data }
func (*BlobVal) isValue()          {}

type LinesVal struct {
	Lines           []string
	Bytes           int
	StartLine       int // 1-based origin line number; 0 or 1 means line 1
	TrailingNewline bool
	HasStreams      bool
	Stdout          []string
	Stderr          []string
}

func splitRawLines(raw string) []string {
	if raw == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(raw, "\n")
	return strings.Split(trimmed, "\n")
}

func NewLines(raw string) *LinesVal {
	if raw == "" {
		return &LinesVal{Lines: nil, Bytes: 0}
	}
	return &LinesVal{
		Lines:           splitRawLines(raw),
		Bytes:           len(raw),
		TrailingNewline: strings.HasSuffix(raw, "\n"),
	}
}

// NewExecLines creates a LinesVal preserving combined arrival-order output
// alongside separate stdout and stderr views for `.stdout` / `.stderr` access.
func NewExecLines(combined, stdout, stderr string) *LinesVal {
	return &LinesVal{
		Lines:           splitRawLines(combined),
		Bytes:           len(combined),
		TrailingNewline: strings.HasSuffix(combined, "\n"),
		HasStreams:      true,
		Stdout:          splitRawLines(stdout),
		Stderr:          splitRawLines(stderr),
	}
}

func NewLinesFromSlice(lines []string) *LinesVal {
	return NewLinesFromSliceAt(lines, 1)
}

func NewLinesFromSliceAt(lines []string, startLine int) *LinesVal {
	n := 0
	for i, l := range lines {
		n += len(l)
		if i < len(lines)-1 {
			n++
		}
	}
	cp := make([]string, len(lines))
	copy(cp, lines)
	if startLine < 1 {
		startLine = 1
	}
	return &LinesVal{Lines: cp, Bytes: n, StartLine: startLine}
}

func (l *LinesVal) BaseLine() int {
	if l != nil && l.StartLine > 1 {
		return l.StartLine
	}
	return 1
}

func (l *LinesVal) Kind() Kind { return KindLines }
func (l *LinesVal) Summary() string {
	if l.HasStreams && len(l.Stderr) > 0 {
		return fmt.Sprintf("Lines(%s lines, %s, stderr=%s)", FormatComma(len(l.Lines)), FormatBytes(l.Bytes), FormatComma(len(l.Stderr)))
	}
	return fmt.Sprintf("Lines(%s lines, %s)", FormatComma(len(l.Lines)), FormatBytes(l.Bytes))
}
func (l *LinesVal) Project() []byte {
	return []byte(strings.Join(l.Lines, "\n"))
}

// RawBytes returns the byte-faithful file/stream content, preserving a trailing
// newline when present so `local.write("g", local.read("f"))` does not alter f.
func (l *LinesVal) RawBytes() []byte {
	if len(l.Lines) == 0 {
		return nil
	}
	s := strings.Join(l.Lines, "\n")
	if l.TrailingNewline {
		s += "\n"
	}
	return []byte(s)
}
func (*LinesVal) isValue() {}

type TableVal struct {
	Columns []string
	Rows    []map[string]Value
}

func (t *TableVal) Kind() Kind { return KindTable }
func (t *TableVal) Summary() string {
	if len(t.Columns) == 0 {
		return fmt.Sprintf("Table(%s rows, 0 cols)", FormatComma(len(t.Rows)))
	}
	const maxCols = 8
	cols := t.Columns
	suffix := ""
	if len(cols) > maxCols {
		suffix = fmt.Sprintf(", +%d more", len(cols)-maxCols)
		cols = cols[:maxCols]
	}
	return fmt.Sprintf("Table(%s rows: %s%s)", FormatComma(len(t.Rows)), strings.Join(cols, ", "), suffix)
}
func (t *TableVal) Project() []byte {
	var buf bytes.Buffer
	if len(t.Columns) == 0 {
		return []byte("(empty table)")
	}
	// Render compact TSV-like aligned columns for L1 projection.
	widths := make([]int, len(t.Columns))
	for i, col := range t.Columns {
		widths[i] = len(col)
	}
	rendered := make([][]string, len(t.Rows))
	for rIdx, row := range t.Rows {
		cells := make([]string, len(t.Columns))
		for cIdx, col := range t.Columns {
			s := ""
			if v, ok := row[col]; ok && v != nil {
				s = strings.ReplaceAll(strings.ReplaceAll(ScalarString(v), "\r\n", " ↵ "), "\n", " ↵ ")
			}
			cells[cIdx] = s
			if len(s) > widths[cIdx] {
				widths[cIdx] = len(s)
			}
		}
		rendered[rIdx] = cells
	}
	writeRow := func(cells []string) {
		for i, c := range cells {
			if i > 0 {
				buf.WriteString("  ")
			}
			buf.WriteString(c)
			if i < len(cells)-1 && len(c) < widths[i] {
				buf.WriteString(strings.Repeat(" ", widths[i]-len(c)))
			}
		}
		buf.WriteByte('\n')
	}
	writeRow(t.Columns)
	sep := make([]string, len(t.Columns))
	for i, w := range widths {
		sep[i] = strings.Repeat("-", w)
	}
	writeRow(sep)
	for _, r := range rendered {
		writeRow(r)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
func (*TableVal) isValue() {}

type RecordVal struct {
	Fields map[string]Value
	Order  []string
}

func NewRecord(order []string, fields map[string]Value) *RecordVal {
	if len(order) == 0 && len(fields) > 0 {
		order = make([]string, 0, len(fields))
		for k := range fields {
			order = append(order, k)
		}
		sort.Strings(order)
	}
	cpFields := make(map[string]Value, len(fields))
	for k, v := range fields {
		cpFields[k] = v
	}
	cpOrder := make([]string, len(order))
	copy(cpOrder, order)
	return &RecordVal{Fields: cpFields, Order: cpOrder}
}

func (r *RecordVal) Kind() Kind { return KindRecord }
func (r *RecordVal) Summary() string {
	if len(r.Order) == 0 {
		return fmt.Sprintf("Record(%d fields)", len(r.Fields))
	}
	const maxKeys = 8
	keys := r.Order
	suffix := ""
	if len(keys) > maxKeys {
		suffix = fmt.Sprintf(", +%d more", len(keys)-maxKeys)
		keys = keys[:maxKeys]
	}
	return fmt.Sprintf("Record(%d fields: %s%s)", len(r.Fields), strings.Join(keys, ", "), suffix)
}
func (r *RecordVal) Project() []byte {
	return []byte(projectStructured(r, 0))
}
func (*RecordVal) isValue() {}

type JsonVal struct {
	Raw    []byte
	Parsed any
}

func NewJson(raw []byte) (*JsonVal, error) {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if sanitized, changed := SanitizeNonStandardJSON(raw); changed {
			if err2 := json.Unmarshal(sanitized, &parsed); err2 == nil {
				return &JsonVal{Raw: sanitized, Parsed: parsed}, nil
			}
		}
		return nil, err
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return &JsonVal{Raw: cp, Parsed: parsed}, nil
}

// SanitizeNonStandardJSON replaces unquoted Python/JS numeric tokens (NaN,
// Infinity, -Infinity, +Infinity) outside JSON string literals with `null` so
// Go's strict encoding/json parser and disk persistence handle ML outputs cleanly.
func SanitizeNonStandardJSON(raw []byte) ([]byte, bool) {
	out := make([]byte, 0, len(raw))
	inStr := false
	esc := false
	changed := false
	i := 0
	n := len(raw)

	isTokBoundary := func(b byte) bool {
		switch b {
		case ' ', '\t', '\r', '\n', ',', ':', '[', ']', '{', '}':
			return true
		}
		return false
	}

	matchBare := func(pos int, tok string) bool {
		if pos+len(tok) > n || string(raw[pos:pos+len(tok)]) != tok {
			return false
		}
		if pos > 0 && !isTokBoundary(raw[pos-1]) {
			return false
		}
		if pos+len(tok) < n && !isTokBoundary(raw[pos+len(tok)]) {
			return false
		}
		return true
	}

	for i < n {
		b := raw[i]
		if inStr {
			out = append(out, b)
			if esc {
				esc = false
			} else if b == '\\' {
				esc = true
			} else if b == '"' {
				inStr = false
			}
			i++
			continue
		}
		if b == '"' {
			inStr = true
			out = append(out, b)
			i++
			continue
		}
		if matchBare(i, "-Infinity") {
			out = append(out, "null"...)
			i += len("-Infinity")
			changed = true
			continue
		}
		if matchBare(i, "+Infinity") {
			out = append(out, "null"...)
			i += len("+Infinity")
			changed = true
			continue
		}
		if matchBare(i, "Infinity") {
			out = append(out, "null"...)
			i += len("Infinity")
			changed = true
			continue
		}
		if matchBare(i, "NaN") {
			out = append(out, "null"...)
			i += len("NaN")
			changed = true
			continue
		}
		out = append(out, b)
		i++
	}
	return out, changed
}

func (j *JsonVal) Kind() Kind { return KindJson }
func (j *JsonVal) Summary() string {
	return fmt.Sprintf("Json(%s)", FormatBytes(len(j.Raw)))
}
func (j *JsonVal) Project() []byte {
	var buf bytes.Buffer
	if err := json.Indent(&buf, j.Raw, "", "  "); err != nil {
		return j.Raw
	}
	return buf.Bytes()
}
func (*JsonVal) isValue() {}

type ExitVal struct {
	Code     int
	Duration time.Duration
	Effect   EffectClass
	TimedOut bool
}

func (e *ExitVal) Kind() Kind { return KindExit }
func (e *ExitVal) Summary() string {
	if e.TimedOut {
		return fmt.Sprintf("Exit(timed_out, %s, %s)", FormatDuration(e.Duration), e.Effect)
	}
	return fmt.Sprintf("Exit(%d, %s, %s)", e.Code, FormatDuration(e.Duration), e.Effect)
}
func (e *ExitVal) Project() []byte { return []byte(e.Summary()) }
func (*ExitVal) isValue()          {}

type RunningHandleVal struct {
	ID         string
	Cmd        string
	TargetDesc string
	Status     string
}

func (r *RunningHandleVal) Kind() Kind { return KindRunningHandle }
func (r *RunningHandleVal) Summary() string {
	return fmt.Sprintf("RunningHandle(%s, %s)", r.ID, r.Status)
}
func (r *RunningHandleVal) Project() []byte { return []byte(r.Summary()) }
func (*RunningHandleVal) isValue()          {}

// AgentVal is an immutable L2 handle referring to an asynchronous sub-agent run
// (fork, creature, or recall). Each recall spawns a fresh AgentVal with its own
// ID and persisted transcript while preserving full L1+L2 continuity.
type AgentVal struct {
	ID           string
	KindName     string // "fork", "creature", "recall"
	ChildSession string
	Goal         string
	Model        string
	ParentAgent  string
	Transcript   string
}

func (a *AgentVal) Kind() Kind { return KindAgent }
func (a *AgentVal) Summary() string {
	if a.Model != "" {
		return fmt.Sprintf("Agent(%s, %s, model=%s)", a.ID, a.KindName, a.Model)
	}
	return fmt.Sprintf("Agent(%s, %s)", a.ID, a.KindName)
}
func (a *AgentVal) Project() []byte { return []byte(a.Summary()) }
func (*AgentVal) isValue()          {}

// TargetHop represents one composable execution boundary (local, ssh, ct, docker).
type TargetHop struct {
	Kind string // "local", "ssh", "ct", "docker"
	Arg  string // host, container id, docker container name
}

type TargetVal struct {
	Hops    []TargetHop
	WorkDir string
}

func LocalTarget() *TargetVal {
	return &TargetVal{Hops: []TargetHop{{Kind: "local"}}}
}

func LocalTargetAt(dir string) *TargetVal {
	return &TargetVal{Hops: []TargetHop{{Kind: "local"}}, WorkDir: dir}
}

func (t *TargetVal) IsPureLocal() bool {
	return len(t.Hops) == 1 && t.Hops[0].Kind == "local"
}

func (t *TargetVal) WithHop(kind, arg string) *TargetVal {
	hops := make([]TargetHop, len(t.Hops)+1)
	copy(hops, t.Hops)
	hops[len(t.Hops)] = TargetHop{Kind: kind, Arg: arg}
	return &TargetVal{Hops: hops}
}

func (t *TargetVal) WithDir(dir string) *TargetVal {
	hops := make([]TargetHop, len(t.Hops))
	copy(hops, t.Hops)
	nextDir := dir
	if t.IsPureLocal() {
		if !filepath.IsAbs(dir) && t.WorkDir != "" {
			nextDir = filepath.Join(t.WorkDir, dir)
		}
		nextDir = filepath.Clean(nextDir)
	} else {
		if !strings.HasPrefix(dir, "/") && t.WorkDir != "" {
			nextDir = path.Join(t.WorkDir, dir)
		}
		nextDir = path.Clean(nextDir)
	}
	return &TargetVal{Hops: hops, WorkDir: nextDir}
}

func (t *TargetVal) Describe() string {
	parts := make([]string, len(t.Hops))
	for i, h := range t.Hops {
		if h.Arg == "" {
			parts[i] = h.Kind
		} else {
			parts[i] = h.Kind + ":" + h.Arg
		}
	}
	desc := strings.Join(parts, " -> ")
	if t.WorkDir != "" {
		desc += " @ " + t.WorkDir
	}
	return desc
}

func (t *TargetVal) Kind() Kind      { return KindTarget }
func (t *TargetVal) Summary() string { return fmt.Sprintf("Target(%s)", t.Describe()) }
func (t *TargetVal) Project() []byte { return []byte(t.Summary()) }
func (*TargetVal) isValue()          {}

// --- Scalar & helper values ---

type StringVal struct{ V string }

func (s *StringVal) Kind() Kind { return KindString }
func (s *StringVal) Summary() string {
	if len(s.V) > 0 && len(s.V) <= 120 {
		inline := strings.ReplaceAll(strings.ReplaceAll(s.V, "\r\n", "\\n"), "\n", "\\n")
		return fmt.Sprintf("String(%d B: %q)", len(s.V), inline)
	}
	return fmt.Sprintf("String(%d B)", len(s.V))
}
func (s *StringVal) Project() []byte { return []byte(s.V) }
func (*StringVal) isValue()          {}

type IntVal struct{ V int64 }

func (i *IntVal) Kind() Kind      { return KindInt }
func (i *IntVal) Summary() string { return fmt.Sprintf("Int(%d)", i.V) }
func (i *IntVal) Project() []byte { return []byte(strconv.FormatInt(i.V, 10)) }
func (*IntVal) isValue()          {}

type FloatVal struct{ V float64 }

func (f *FloatVal) Kind() Kind      { return KindFloat }
func (f *FloatVal) Summary() string { return fmt.Sprintf("Float(%g)", f.V) }
func (f *FloatVal) Project() []byte { return []byte(strconv.FormatFloat(f.V, 'f', -1, 64)) }
func (*FloatVal) isValue()          {}

type BoolVal struct{ V bool }

func (b *BoolVal) Kind() Kind      { return KindBool }
func (b *BoolVal) Summary() string { return fmt.Sprintf("Bool(%t)", b.V) }
func (b *BoolVal) Project() []byte { return []byte(strconv.FormatBool(b.V)) }
func (*BoolVal) isValue()          {}

type DurationVal struct{ V time.Duration }

func (d *DurationVal) Kind() Kind      { return KindDuration }
func (d *DurationVal) Summary() string { return fmt.Sprintf("Duration(%s)", d.V.String()) }
func (d *DurationVal) Project() []byte { return []byte(d.V.String()) }
func (*DurationVal) isValue()          {}

type ListVal struct{ Items []Value }

func (l *ListVal) Kind() Kind      { return KindList }
func (l *ListVal) Summary() string { return fmt.Sprintf("List(%d items)", len(l.Items)) }
func (l *ListVal) Project() []byte {
	return []byte(projectStructured(l, 0))
}
func (*ListVal) isValue() {}

const maxProjectDepth = 6

func hasNestedContainer(v Value) bool {
	switch x := v.(type) {
	case *RecordVal:
		for _, k := range x.Order {
			switch x.Fields[k].(type) {
			case *RecordVal, *ListVal:
				return true
			}
		}
	case *ListVal:
		for _, it := range x.Items {
			switch it.(type) {
			case *RecordVal, *ListVal:
				return true
			}
		}
	}
	return false
}

func projectStructured(v Value, depth int) string {
	if v == nil {
		return "null"
	}
	if depth >= maxProjectDepth {
		return ScalarString(v)
	}
	pad := strings.Repeat("  ", depth)
	childPad := strings.Repeat("  ", depth+1)
	switch x := v.(type) {
	case *RecordVal:
		if len(x.Order) == 0 {
			return "{}"
		}
		if !hasNestedContainer(x) {
			var buf strings.Builder
			buf.WriteString("{ ")
			for i, k := range x.Order {
				if i > 0 {
					buf.WriteString(", ")
				}
				buf.WriteString(k)
				buf.WriteString(": ")
				buf.WriteString(ScalarString(x.Fields[k]))
			}
			buf.WriteString(" }")
			return buf.String()
		}
		var buf strings.Builder
		buf.WriteString("{\n")
		for i, k := range x.Order {
			buf.WriteString(childPad)
			buf.WriteString(k)
			buf.WriteString(": ")
			buf.WriteString(projectStructured(x.Fields[k], depth+1))
			if i < len(x.Order)-1 {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		buf.WriteString(pad)
		buf.WriteByte('}')
		return buf.String()

	case *ListVal:
		if len(x.Items) == 0 {
			return "[]"
		}
		if !hasNestedContainer(x) {
			parts := make([]string, len(x.Items))
			for i, it := range x.Items {
				parts[i] = ScalarString(it)
			}
			return "[" + strings.Join(parts, ", ") + "]"
		}
		var buf strings.Builder
		buf.WriteString("[\n")
		for i, it := range x.Items {
			buf.WriteString(childPad)
			buf.WriteString(projectStructured(it, depth+1))
			if i < len(x.Items)-1 {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		buf.WriteString(pad)
		buf.WriteByte(']')
		return buf.String()

	default:
		return ScalarString(v)
	}
}

type NullVal struct{}

func (*NullVal) Kind() Kind      { return KindNull }
func (*NullVal) Summary() string { return "null" }
func (*NullVal) Project() []byte { return []byte("null") }
func (*NullVal) isValue()        {}

// --- Formatting helpers ---

func ScalarString(v Value) string {
	if v == nil {
		return "null"
	}
	switch x := v.(type) {
	case *StringVal:
		return x.V
	case *IntVal:
		return strconv.FormatInt(x.V, 10)
	case *FloatVal:
		return strconv.FormatFloat(x.V, 'f', -1, 64)
	case *BoolVal:
		return strconv.FormatBool(x.V)
	case *DurationVal:
		return x.V.String()
	case *NullVal:
		return "null"
	default:
		return v.Summary()
	}
}

// FormatReceipt renders the canonical 1-line L1 receipt per SPEC.md §3.
func FormatReceipt(name string, v Value, exit *ExitVal, dur time.Duration, effect EffectClass) string {
	if effect == "" {
		effect = EffectReadonly
	}
	exitPart := "exit=0"
	if exit != nil {
		if exit.TimedOut {
			exitPart = "exit=timed_out"
		} else {
			exitPart = fmt.Sprintf("exit=%d", exit.Code)
		}
		if exit.Duration > 0 {
			dur = exit.Duration
		}
		if exit.Effect != "" {
			effect = exit.Effect
		}
	}
	return fmt.Sprintf("%s: %s | %s | %s | %s", name, v.Summary(), exitPart, FormatDuration(dur), effect)
}

func FormatBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%d KB", (n+512)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

func FormatDuration(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%dus", d.Microseconds())
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

func FormatComma(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
	}
	for i := rem; i < len(s); i += 3 {
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, s[i:i+3]...)
	}
	return string(out)
}

// FromJSONValue converts a Go json.Unmarshal value into a seki Value.
func FromJSONValue(x any) Value {
	switch v := x.(type) {
	case nil:
		return &NullVal{}
	case bool:
		return &BoolVal{V: v}
	case float64:
		if float64(int64(v)) == v {
			return &IntVal{V: int64(v)}
		}
		return &FloatVal{V: v}
	case string:
		return &StringVal{V: v}
	case []any:
		// If it's a homogeneous array of objects, promote to TableVal.
		if len(v) > 0 {
			allObj := true
			colSet := make(map[string]struct{})
			var cols []string
			rows := make([]map[string]Value, 0, len(v))
			for _, elem := range v {
				m, ok := elem.(map[string]any)
				if !ok {
					allObj = false
					break
				}
				row := make(map[string]Value, len(m))
				for k, mv := range m {
					if _, seen := colSet[k]; !seen {
						colSet[k] = struct{}{}
						cols = append(cols, k)
					}
					row[k] = FromJSONValue(mv)
				}
				rows = append(rows, row)
			}
			if allObj {
				sort.Strings(cols)
				return &TableVal{Columns: cols, Rows: rows}
			}
		}
		items := make([]Value, len(v))
		for i, elem := range v {
			items[i] = FromJSONValue(elem)
		}
		return &ListVal{Items: items}
	case map[string]any:
		fields := make(map[string]Value, len(v))
		order := make([]string, 0, len(v))
		for k, mv := range v {
			order = append(order, k)
			fields[k] = FromJSONValue(mv)
		}
		sort.Strings(order)
		return NewRecord(order, fields)
	default:
		return &StringVal{V: fmt.Sprintf("%v", v)}
	}
}
