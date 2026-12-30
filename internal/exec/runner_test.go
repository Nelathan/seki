package exec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Nelathan/seki/internal/val"
)

func installFakeSSH(t *testing.T, banner string) {
	t.Helper()
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo " + shellQuote(banner) + " >&2\n" +
		// Skip ssh -o <opt> pairs and host argument; last arg is the remote command.
		"while [ \"$#\" -gt 1 ]; do shift; done\n" +
		"exec sh -c \"$1\"\n"
	sshPath := filepath.Join(binDir, "ssh")
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestReadWritePreservesTrailingNewlineAndMode(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(t.TempDir())
	target := val.LocalTargetAt(dir)
	ctx := context.Background()

	withNL := filepath.Join(dir, "with_nl.txt")
	noNL := filepath.Join(dir, "no_nl.txt")
	_ = os.WriteFile(withNL, []byte("a = 1\nb = 2\n"), 0o750)
	_ = os.WriteFile(noNL, []byte("a = 1\nb = 2"), 0o644)

	lines1, _, err := r.Read(ctx, target, "with_nl.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Write(ctx, target, "copy_with_nl.txt", string(lines1.RawBytes()), false); err != nil {
		t.Fatal(err)
	}
	got1, _ := os.ReadFile(filepath.Join(dir, "copy_with_nl.txt"))
	if string(got1) != "a = 1\nb = 2\n" {
		t.Fatalf("trailing newline lost: got %q", string(got1))
	}

	// Overwriting existing executable preserves its mode.
	if _, _, err := r.Write(ctx, target, "with_nl.txt", "updated\n", false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(withNL)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("expected preserved mode 0750, got %o", info.Mode().Perm())
	}

	lines2, _, err := r.Read(ctx, target, "no_nl.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Write(ctx, target, "copy_no_nl.txt", string(lines2.RawBytes()), false); err != nil {
		t.Fatal(err)
	}
	got2, _ := os.ReadFile(filepath.Join(dir, "copy_no_nl.txt"))
	if string(got2) != "a = 1\nb = 2" {
		t.Fatalf("unexpected newline added: got %q", string(got2))
	}
}

func TestLocalEditThroughSymlinkPreservesSymlink(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(t.TempDir())
	target := val.LocalTargetAt(dir)
	ctx := context.Background()

	realFile := filepath.Join(dir, "real.sh")
	linkFile := filepath.Join(dir, "link.sh")
	if err := os.WriteFile(realFile, []byte("x = 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatal(err)
	}

	if _, _, err := r.Edit(ctx, target, "link.sh", []EditSpec{{Old: "x = 1", New: "x = 2"}}, false, false); err != nil {
		t.Fatal(err)
	}

	linfo, err := os.Lstat(linkFile)
	if err != nil {
		t.Fatal(err)
	}
	if linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected link.sh to remain a symlink, got mode %s", linfo.Mode())
	}
	got, _ := os.ReadFile(realFile)
	if string(got) != "x = 2\n" {
		t.Fatalf("expected real.sh updated to 'x = 2\\n', got %q", string(got))
	}
}

func TestRemoteStderrSeparationAndParityWithFakeSSH(t *testing.T) {
	installFakeSSH(t, "Warning: noisy SSH banner")

	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "sub", "keep"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "sub", "skip"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "editme.txt"), []byte("x = 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "sub", "keep", "k.go"), []byte("package keep\n// code 42\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "sub", "keep", "z.py"), []byte("val = 99\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "sub", "skip", "k.go"), []byte("package skip\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ".git", "hidden.go"), []byte("package git\n"), 0o644)

	r := NewRunner(t.TempDir())
	remote := (&val.TargetVal{Hops: []val.TargetHop{{Kind: "ssh", Arg: "fakehost"}}}).WithDir(dir)
	ctx := context.Background()

	// 2.2: Remote Read & Edit must NOT mix stderr banner into file content.
	readLines, _, err := r.Read(ctx, remote, "editme.txt")
	if err != nil {
		t.Fatalf("remote Read failed: %v", err)
	}
	if string(readLines.RawBytes()) != "x = 1\n" {
		t.Fatalf("remote Read polluted by stderr: %q", string(readLines.RawBytes()))
	}

	if _, _, err := r.Edit(ctx, remote, "editme.txt", []EditSpec{{Old: "x = 1", New: "x = 2"}}, false, false); err != nil {
		t.Fatalf("remote Edit failed: %v", err)
	}
	afterEdit, _ := os.ReadFile(filepath.Join(dir, "editme.txt"))
	if string(afterEdit) != "x = 2\n" {
		t.Fatalf("remote Edit wrote stderr into file: %q", string(afterEdit))
	}

	// 2.6: Remote Ls returns canonical Table(name, type, size, mode).
	lsTbl, _, err := r.Ls(ctx, remote, ".")
	if err != nil {
		t.Fatalf("remote Ls failed: %v", err)
	}
	wantCols := []string{"name", "type", "size", "mode"}
	if strings.Join(lsTbl.Columns, ",") != strings.Join(wantCols, ",") {
		t.Fatalf("remote Ls columns mismatch: got %v want %v", lsTbl.Columns, wantCols)
	}
	foundEditme := false
	for _, row := range lsTbl.Rows {
		if val.ScalarString(row["name"]) == "editme.txt" && val.ScalarString(row["type"]) == "file" {
			foundEditme = true
		}
		if strings.Contains(val.ScalarString(row["name"]), "Warning:") {
			t.Fatalf("remote Ls polluted by stderr: %+v", row)
		}
	}
	if !foundEditme {
		t.Fatalf("remote Ls missing editme.txt: %+v", lsTbl.Rows)
	}

	// 2.6: Remote Glob respects directory constraints after wildcards + {a,b} braces + skips .git.
	globTbl, _, err := r.Glob(ctx, remote, "**/keep/{k.go,z.py}")
	if err != nil {
		t.Fatalf("remote Glob failed: %v", err)
	}
	var gotPaths []string
	for _, row := range globTbl.Rows {
		gotPaths = append(gotPaths, val.ScalarString(row["path"]))
	}
	if strings.Join(gotPaths, ",") != "sub/keep/k.go,sub/keep/z.py" {
		t.Fatalf("remote Glob mismatch: got %v", gotPaths)
	}

	// 2.6: Remote Grep translates \d, supports brace globs, and excludes stderr + .git.
	grepTbl, _, err := r.Grep(ctx, remote, `code \d+`, ".", "{*.go,*.py}", 0, 0)
	if err != nil {
		t.Fatalf("remote Grep failed: %v", err)
	}
	if len(grepTbl.Rows) != 1 || val.ScalarString(grepTbl.Rows[0]["path"]) != "sub/keep/k.go" {
		t.Fatalf("remote Grep mismatch: %+v", grepTbl.Rows)
	}
}

func TestSyncExecDropsJobAndCapsOutput(t *testing.T) {
	t.Setenv("SEKI_MAX_OUTPUT_BYTES", "1024")
	r := NewRunner(t.TempDir())
	target := val.LocalTargetAt(t.TempDir())
	ctx := context.Background()

	v, _, err := r.Exec(ctx, target, "seq 1 5000", 5*0+10_000_000_000, "kill", val.EffectReadonly, false)
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	lv := v.(*val.LinesVal)
	if lv.Bytes > 1024 {
		t.Fatalf("expected output capped at 1024 B, got %d B", lv.Bytes)
	}
	r.mu.RLock()
	remaining := len(r.jobs)
	r.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected completed sync Exec job to be removed from runner, found %d", remaining)
	}
}
