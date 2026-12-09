package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// notPostedToEvent lists hook_event_name literals in non-test code that are NOT
// in hookdOwnEventKinds, each with the reason it never reaches observeWake. An
// entry here is a decision someone made and wrote down; a literal in neither
// place is a new self-posted record nobody has looked at.
var notPostedToEvent = map[string]string{
	"WMSCloseOutWarning": "emitCloseOutWarning writes the JSONL and publishes to SSE directly and never POSTs to /event (the NOTE at that function says what to do if that changes)",
}

type kindSite struct {
	file string
	line int
}

// scanHookEventNames parses every non-test Go file under root and returns each
// hook_event_name string literal assigned in code, in one of three shapes: a map
// composite-literal key ("hook_event_name": "X"), an index assignment
// (m["hook_event_name"] = "X"), or a struct-literal field (HookEventName: "X",
// the typed hook.HookEvent). Reads and comparisons are not assignments and are
// ignored, as are comments.
//
// WHAT A GREEN HERE DOES NOT PROVE. The scanner needs the kind as a string
// literal at the assignment site. It is blind to: a const or variable on the
// right-hand side (m["hook_event_name"] = kindFoo); a kind computed or
// concatenated; a record built by any other route (a different struct field or
// tag, reflection, json built from a string, a non-Go poster); and kinds posted
// by non-Go code (the Python hook clients send the real Claude Code kinds and
// are not hookd's own records). A new self-posting observer written in one of
// those styles passes this test unguarded; write it with a literal, or extend
// the scanner in the same change. The typed-record shape is natural, not
// exotic: hook.HookEvent declares the field with a json:"hook_event_name" tag,
// so a typed record is the obvious way to write a new observer, and that tag is
// also the one occurrence showing the shape is unexercised, since nothing
// constructs and posts that struct today. This is pre-emptive, not a live hole: every
// other hook_event_name in non-test code today is a read, a struct tag or a
// comment, and no current writer uses a blind shape.
func scanHookEventNames(t *testing.T, root string) map[string][]kindSite {
	t.Helper()
	out := map[string][]kindSite{}
	fset := token.NewFileSet()
	lit := func(e ast.Expr) (string, bool) {
		b, ok := e.(*ast.BasicLit)
		if !ok || b.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(b.Value)
		return s, err == nil
	}
	add := func(file string, pos token.Pos, kind string) {
		out[kind] = append(out[kind], kindSite{file, fset.Position(pos).Line})
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, p, nil, 0)
		if perr != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.KeyValueExpr:
				k, isLit := lit(x.Key)
				id, isIdent := x.Key.(*ast.Ident)
				if (isLit && k == "hook_event_name") || (isIdent && id.Name == "HookEventName") {
					if v, ok := lit(x.Value); ok {
						add(rel, x.Pos(), v)
					}
				}
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					ix, ok := l.(*ast.IndexExpr)
					if !ok || i >= len(x.Rhs) {
						continue
					}
					if k, ok := lit(ix.Index); ok && k == "hook_event_name" {
						if v, ok := lit(x.Rhs[i]); ok {
							add(rel, x.Pos(), v)
						}
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func checkHookEventKinds(found map[string][]kindSite, own map[string]bool, notPosted map[string]string) []string {
	var problems []string
	kinds := make([]string, 0, len(found))
	for k := range found {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		if !own[k] && notPosted[k] == "" {
			s := found[k][0]
			problems = append(problems, "hook_event_name "+strconv.Quote(k)+" is assigned at "+s.file+":"+strconv.Itoa(s.line)+
				" but is neither in hookdOwnEventKinds nor recorded in notPostedToEvent: a self-posted record that reaches /event will register wake targets for the session it names")
		}
	}
	for k := range own {
		if _, ok := found[k]; !ok {
			problems = append(problems, "hookdOwnEventKinds lists "+strconv.Quote(k)+" but no non-test code assigns it: renamed or removed, so the guard no longer covers the real record")
		}
	}
	for k := range notPosted {
		if _, ok := found[k]; !ok {
			problems = append(problems, "notPostedToEvent lists "+strconv.Quote(k)+" but no non-test code assigns it: stale entry")
		}
	}
	return problems
}

// A red here is not a lint. It means a record hookd posts about itself may reach
// wake registration again, which is a MEASURED defect (chunk, 2026-11-10): a
// remote lead's hub_not_local row was overwritten with a hub-local no_pid one,
// host = the hub, by hookd's own WMSStatusChange records, and mail 23's wake_log
// row described a remote lead as hub-local. Fix it by adding the kind to
// hookdOwnEventKinds (mailbox_wake.go), or to notPostedToEvent with the reason
// it never reaches /event.
//
// TestHookdOwnEventKindsAreEnumerated closes the failure mode the guard has:
// if it stops covering a kind, nothing makes a noise, the next real event heals
// the row, and the cheapest health check stays green because a wrong reason is
// still a well-formed reason. It catches a NEW observer (a literal in neither
// list) as well as a rename (a listed kind nothing assigns any more).
func TestHookdOwnEventKindsAreEnumerated(t *testing.T) {
	found := scanHookEventNames(t, filepath.Join("..", ".."))
	if len(found) == 0 {
		t.Fatal("scanner found no hook_event_name assignments at all; it is not looking at src/")
	}
	for _, p := range checkHookEventKinds(found, hookdOwnEventKinds, notPostedToEvent) {
		t.Error(p)
	}
}

// Keeps the check honest: it flags a new observer's kind, a stale entry, and
// ignores comments, reads and comparisons.
func TestHookdOwnEventKindsAreEnumerated_Detects(t *testing.T) {
	root := t.TempDir()
	if err := mkdirAllWrite(filepath.Join(root, "internal", "x", "obs.go"), `package x
// "hook_event_name": "InCommentOnly"
func f(m map[string]interface{}, ev struct{ HookEventName string }) {
	_ = m["hook_event_name"]
	_ = ev.HookEventName == "ComparedNotAssigned"
	m["hook_event_name"] = "NewSelfPosted"
	_ = map[string]interface{}{"hook_event_name": "ListedKind"}
	_ = struct{ HookEventName string }{HookEventName: "StructLiteralKind"}
}
`); err != nil {
		t.Fatal(err)
	}
	found := scanHookEventNames(t, root)
	got := strings.Join(checkHookEventKinds(found, map[string]bool{"ListedKind": true, "Renamed": true}, map[string]string{"Gone": "r"}), "\n")
	for _, want := range []string{`"NewSelfPosted" is assigned`, `"StructLiteralKind" is assigned`, `lists "Renamed"`, `lists "Gone"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing finding %q in:\n%s", want, got)
		}
	}
	for _, not := range []string{"InCommentOnly", "ComparedNotAssigned", `"ListedKind" is assigned`} {
		if strings.Contains(got, not) {
			t.Errorf("unexpected finding %q in:\n%s", not, got)
		}
	}
}
