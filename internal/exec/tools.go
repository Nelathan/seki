package exec

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Nelathan/seki/internal/val"
)

// SupportedShells are the explicit target shell methods (`t.sh`, `t.bash`, `t.zsh`).
var SupportedShells = []string{"sh", "bash", "zsh"}

// CuratedTools lists high-leverage CLI binaries (and shells) probed by
// `t.tools()` and `seki tools --brief`. Uses `ast-grep` explicitly so Linux
// shadow-utils `/usr/bin/sg` never triggers a false positive.
var CuratedTools = []string{
	"sh",
	"bash",
	"zsh",
	"rg",
	"fd",
	"jq",
	"yq",
	"ast-grep",
	"duckdb",
	"sqlite3",
	"jc",
	"tokei",
	"mlr",
	"difft",
	"hyperfine",
	"ctags",
	"gh",
	"git",
	"docker",
	"python3",
	"uv",
}

// ToolInfo is one discovered executable on a Target.
type ToolInfo struct {
	Name string
	Path string
}

// lookPathInEnv resolves a binary name using PATH from env (falling back to the
// process environment when env is nil).
func lookPathInEnv(name string, env []string) (string, bool) {
	if env == nil {
		p, err := osexec.LookPath(name)
		return p, err == nil
	}
	pathVal := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			pathVal = kv[len("PATH="):]
			break
		}
	}
	if pathVal == "" {
		return "", false
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, name)
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, true
		}
	}
	return "", false
}

// AvailableLocalShells returns the subset of SupportedShells present in env's PATH.
func AvailableLocalShells(env []string) []string {
	var out []string
	for _, sh := range SupportedShells {
		if _, ok := lookPathInEnv(sh, env); ok {
			out = append(out, sh)
		}
	}
	return out
}

// ProbeLocalTools checks CuratedTools against the local PATH without spawning a shell.
func ProbeLocalTools() []ToolInfo {
	return ProbeLocalToolsInEnv(nil)
}

// ProbeLocalToolsInEnv checks CuratedTools against env's PATH without spawning a shell.
func ProbeLocalToolsInEnv(env []string) []ToolInfo {
	out := make([]ToolInfo, 0, len(CuratedTools))
	for _, name := range CuratedTools {
		if p, ok := lookPathInEnv(name, env); ok {
			out = append(out, ToolInfo{Name: name, Path: p})
		}
	}
	return out
}

// FormatToolsBrief renders a single compact static line of available tool names.
func FormatToolsBrief(tools []ToolInfo) string {
	if len(tools) == 0 {
		return ""
	}
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	return "Local tools: " + strings.Join(names, ", ")
}

func toolsTable(tools []ToolInfo) *val.TableVal {
	rows := make([]map[string]val.Value, 0, len(tools))
	for _, t := range tools {
		rows = append(rows, map[string]val.Value{
			"name": &val.StringVal{V: t.Name},
			"path": &val.StringVal{V: t.Path},
		})
	}
	return &val.TableVal{
		Columns: []string{"name", "path"},
		Rows:    rows,
	}
}

// Tools probes CuratedTools on a local or remote Target and returns Table(name, path).
func (r *Runner) Tools(ctx context.Context, target *val.TargetVal) (*val.TableVal, *val.ExitVal, error) {
	start := time.Now()
	if target.IsPureLocal() {
		tbl := toolsTable(ProbeLocalToolsInEnv(envFromContext(ctx)))
		return tbl, &val.ExitVal{Code: 0, Duration: time.Since(start), Effect: val.EffectReadonly}, nil
	}

	probe := "for t in " + strings.Join(CuratedTools, " ") + `; do p=$(command -v "$t" 2>/dev/null) && printf '%s\t%s\n' "$t" "$p"; done; true`
	stdout, stderr, code, dur, err := r.runRemoteStdout(ctx, target, probe, 15*time.Second)
	ex := &val.ExitVal{Code: code, Duration: dur, Effect: val.EffectReadonly}
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, ex, fmt.Errorf("tools probe on %s failed: %s", target.Describe(), msg)
	}
	var found []ToolInfo
	for _, line := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		name, path, ok := strings.Cut(line, "\t")
		if ok && name != "" && path != "" {
			found = append(found, ToolInfo{Name: name, Path: path})
		}
	}
	return toolsTable(found), ex, nil
}
