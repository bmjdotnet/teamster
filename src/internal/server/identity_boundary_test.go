package server

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestIdentityBoundary enforces the CLAUDE.md rule "no package outside the
// resolver may read agent_type, a sidecar, argv or transcript agentName to
// decide identity" (RECOMMENDATION §3.1-A). It parses every non-test Go file
// under src/ and flags each read of one of those signals outside the packages
// allowed to read them. Comments are not code and are not scanned.
//
// Two lists govern the result, and every entry carries its reason:
//   - identityLayers: packages that ARE the resolver or its client adapters.
//   - signalExceptions: packages allowed specific signals for a stated reason.
//
// A sidecar path alone is not an identity read (the model and usage live in
// the same file); the sidecar's identity fields are.

type identitySignal string

const (
	sigAgentType   identitySignal = "agent_type"
	sigSidecar     identitySignal = "sidecar"
	sigArgv        identitySignal = "argv"
	sigTranscriptN identitySignal = "transcript agentName"
)

var identityLayers = map[string]string{
	"internal/server/": "the resolver: resolveIdentity, the registration paths, and the lineage/mailbox identity adapters that collapse into it",
	"internal/hook/":   "client adapters: read the raw payload, sidecar and argv on the agent's host and forward them; hookd decides",
}

var signalExceptions = map[string]struct {
	signals []identitySignal
	reason  string
}{
	"internal/mcp/": {[]identitySignal{sigAgentType},
		"MCP servers see the caller only as hookd-injected _meta (injectWMSIdentity/injectMailboxIdentity); they read the injected value, they do not derive it"},
	"cmd/token-scraper/": {[]identitySignal{sigAgentType, sigSidecar},
		"transcript adapter: forwards the sidecar agentType as a hint beside the agent_id; hookd's telemetry ingest keys the ledger by the roster name (internal/server/telemetry.go)"},
	"internal/mailbox/wake/ccsock/": {[]identitySignal{sigArgv},
		"pre-write liveness/identity verification of a registered wake target (B4); never resolves identity for the roster"},
	"internal/transcript/": {[]identitySignal{sigAgentType, sigSidecar},
		"transcript adapter: SetFocusTimeline keys threads by the caller's AgentNamer (the roster) and falls back to the sidecar hint exactly as telemetry ingest does"},
}

type identityRead struct {
	file   string
	line   int
	signal identitySignal
	what   string
}

var sidecarTagKeys = []string{"taskKind", "parentAgentId", "spawnedAgentType", "agentType"}

func classifyLiteral(s string) (identitySignal, bool) {
	switch {
	case s == "agent_type":
		return sigAgentType, true
	case s == "taskKind", s == "in_process_teammate":
		return sigSidecar, true
	case strings.Contains(s, "/cmdline"), s == "--agent-name", s == "--parent-session-id", s == "--agent-id":
		return sigArgv, true
	case s == "agentName":
		return sigTranscriptN, true
	}
	return "", false
}

func jsonTagKey(tag string) string {
	v := reflectTagLookup(tag, "json")
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return v
}

// reflectTagLookup is reflect.StructTag.Lookup without importing reflect for
// an *ast.BasicLit tag string.
func reflectTagLookup(tag, key string) string {
	for tag != "" {
		tag = strings.TrimLeft(tag, " ")
		i := strings.IndexByte(tag, ':')
		if i <= 0 || i+1 >= len(tag) || tag[i+1] != '"' {
			return ""
		}
		name := tag[:i]
		rest := tag[i+1:]
		j := 1
		for j < len(rest) && rest[j] != '"' {
			if rest[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(rest) {
			return ""
		}
		val, err := strconv.Unquote(rest[:j+1])
		if err != nil {
			return ""
		}
		if name == key {
			return val
		}
		tag = rest[j+1:]
	}
	return ""
}

func scanIdentityReads(t *testing.T, srcRoot string) []identityRead {
	t.Helper()
	var reads []identityRead
	err := filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(srcRoot, p)
		rel = filepath.ToSlash(rel)
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		add := func(n ast.Node, sig identitySignal, what string) {
			reads = append(reads, identityRead{rel, fset.Position(n.Pos()).Line, sig, what})
		}
		tags := map[*ast.BasicLit]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Field:
				if x.Tag != nil {
					tags[x.Tag] = true
					tag, _ := strconv.Unquote(x.Tag.Value)
					key := jsonTagKey(tag)
					for _, k := range sidecarTagKeys {
						if key == k {
							add(x, sigSidecar, "json tag "+k)
						}
					}
					if key == "agentName" {
						add(x, sigTranscriptN, "json tag agentName")
					}
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "AgentType" {
					add(x, sigAgentType, ".AgentType")
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && !tags[x] {
					s, err := strconv.Unquote(x.Value)
					if err == nil {
						if sig, ok := classifyLiteral(s); ok {
							add(x, sig, strconv.Quote(s))
						}
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s: %v", srcRoot, err)
	}
	return reads
}

func checkIdentityBoundary(reads []identityRead) []string {
	var problems []string
	for _, r := range reads {
		allowed := false
		for prefix := range identityLayers {
			if strings.HasPrefix(r.file, prefix) {
				allowed = true
			}
		}
		for prefix, ex := range signalExceptions {
			if !strings.HasPrefix(r.file, prefix) {
				continue
			}
			for _, sig := range ex.signals {
				if r.signal == sig {
					allowed = true
				}
			}
		}
		if !allowed {
			problems = append(problems, fmt.Sprintf("%s:%d reads %s (%s) outside the identity resolver; read the roster's stored backend/name instead",
				r.file, r.line, r.signal, r.what))
		}
	}
	sort.Strings(problems)
	return problems
}

func TestIdentityBoundary(t *testing.T) {
	reads := scanIdentityReads(t, filepath.Join("..", ".."))
	if len(reads) == 0 {
		t.Fatal("scanner found no identity reads at all; it is not looking at src/")
	}
	for _, p := range checkIdentityBoundary(reads) {
		t.Error(p)
	}
}

// TestIdentityBoundary_Detects keeps the check honest: each signal shape is
// caught outside the resolver and ignored inside it, and comments are not code.
func TestIdentityBoundary_Detects(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := mkdirAllWrite(p, body); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/wms/leak.go", `package wms
// "agent_type" and agent-<id>.meta.json in a comment are not reads.
type meta struct {
	Kind string `+"`json:\"taskKind\"`"+`
}
type ev struct{ AgentType string }
func f(e ev, m map[string]any) string {
	_ = m["agent_type"]
	_ = "/proc/1/cmdline"
	_ = "agentName"
	return e.AgentType
}
`)
	write("internal/server/ok.go", `package server
type ev struct{ AgentType string }
func g(e ev) string { _ = "in_process_teammate"; return e.AgentType }
`)
	write("internal/mcp/x/ok.go", `package x
type meta struct{ AgentType string }
func h(m meta) string { return m.AgentType }
`)
	write("internal/mcp/x/bad.go", `package x
func k() string { return "in_process_teammate" }
`)
	write("internal/wms/model.go", `package wms
// Reading the model out of a sidecar is not an identity read.
type side struct {
	Model string `+"`json:\"model\"`"+`
}
func m() string { return "agent-1.meta.json" }
`)
	got := map[identitySignal]int{}
	var files []string
	for _, p := range checkIdentityBoundary(scanIdentityReads(t, root)) {
		files = append(files, p[:strings.IndexByte(p, ':')])
		for _, s := range []identitySignal{sigAgentType, sigSidecar, sigArgv, sigTranscriptN} {
			if strings.Contains(p, " reads "+string(s)+" (") {
				got[s]++
			}
		}
	}
	want := map[identitySignal]int{sigAgentType: 2, sigSidecar: 2, sigArgv: 1, sigTranscriptN: 1}
	for s, n := range want {
		if got[s] != n {
			t.Errorf("signal %q: %d violations, want %d (all: %v)", s, got[s], n, files)
		}
	}
	for _, f := range files {
		if strings.HasPrefix(f, "internal/server/") || f == "internal/mcp/x/ok.go" {
			t.Errorf("%s flagged, want allowed", f)
		}
	}
}

func mkdirAllWrite(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(body), 0o644)
}
