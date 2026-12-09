package hook

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// sessionFileAllowed lists the non-test Go files that may name
// ~/.claude/current-session-id, each with its reason. Every Claude process on
// a host rewrites that file on each hook event, so a reader takes whichever
// session wrote last; under concurrent sessions that misattributed WMS claims
// (2026-11-03), roster registrations and health scoping. Identity comes from
// each call instead: hookd's tool_use_id injection, Codex turn metadata, or
// the statusline payload.
var sessionFileAllowed = map[string]string{
	"internal/hook/hook.go": "the writer, kept for operator tooling and binaries not yet upgraded; nothing in Teamster reads it",
}

func TestNoNewSessionFileReaders(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	src := filepath.Clean(filepath.Join(filepath.Dir(self), "..", ".."))
	fset := token.NewFileSet()
	found := 0
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(src, path)
		rel = filepath.ToSlash(rel)
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || !strings.Contains(lit.Value, "current-session-id") {
				return true
			}
			found++
			if _, ok := sessionFileAllowed[rel]; !ok {
				t.Errorf("%s: names ~/.claude/current-session-id (%s); derive the session from the call itself", fset.Position(lit.Pos()), lit.Value)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("found no reference at all, not even the writer; the scan is not looking where it should")
	}
}

// scriptSessionFileAllowed lists the shipped scripts that may mention the file
// outside a comment line, each with its reason.
var scriptSessionFileAllowed = map[string]string{
	"skel/lib/hook/codex-hook.py": "docstring stating the Codex hook never writes it",
}

// TestNoSessionFileReadersInScripts extends the Go check to the shell and
// Python that ship under skel/lib: a non-comment line naming the file is a
// reader (the status line used to be one).
func TestNoSessionFileReadersInScripts(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	repo := filepath.Clean(filepath.Join(filepath.Dir(self), "..", "..", ".."))
	root := filepath.Join(repo, "skel", "lib")
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("skel/lib not found at %s: %v", root, err)
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		base := d.Name()
		if d.IsDir() || strings.HasPrefix(base, "test_") || !(strings.HasSuffix(base, ".sh") || strings.HasSuffix(base, ".py")) {
			return nil
		}
		rel, _ := filepath.Rel(repo, path)
		rel = filepath.ToSlash(rel)
		if _, ok := scriptSessionFileAllowed[rel]; ok {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for n := 1; sc.Scan(); n++ {
			line := strings.TrimSpace(sc.Text())
			if strings.Contains(line, "current-session-id") && !strings.HasPrefix(line, "#") {
				t.Errorf("%s:%d names ~/.claude/current-session-id outside a comment: %s", rel, n, line)
			}
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}
