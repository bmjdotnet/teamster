package main

import (
	"fmt"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"testing"
)

func legacySection(t *testing.T, heading string) string {
	t.Helper()
	i := strings.Index(activityProtocol, heading)
	if i < 0 {
		t.Fatalf("heading %q not in activityProtocol", heading)
	}
	rest := activityProtocol[i:]
	if j := strings.Index(rest[3:], "\n## "); j >= 0 {
		rest = rest[:j+4]
	}
	return rest
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// legacyFile builds a pre-sentinel CLAUDE.md as old installers wrote it.
func legacyFile(t *testing.T, rulesFixture string) string {
	return "\n" + legacySection(t, "## Getting Started") + legacySection(t, "## Activity Reporting") + rulesFixture
}

func runMerge(t *testing.T, path, initial string, create bool) string {
	t.Helper()
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := mergeClaudeMD(path); err != nil {
		t.Fatalf("mergeClaudeMD: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMergeClaudeMD(t *testing.T) {
	block := managedClaudeMDBlock()
	userBefore := "# My rules\n\nAlways use tabs.\n"
	userAfter := "\n## Environment\n\nHost: hubhost\n"
	staleBlock := claudeMDBegin + "\n## The Eight Rules of Agent Teams\n\nSTALE\n" + claudeMDEnd + "\n"

	tests := []struct {
		name    string
		initial string
		check   func(t *testing.T, got string)
	}{
		{"empty file", "", func(t *testing.T, got string) {
			if got != block {
				t.Errorf("got %q", got)
			}
		}},
		{"already current is untouched", userBefore + "\n" + block + userAfter, func(t *testing.T, got string) {
			if got != userBefore+"\n"+block+userAfter {
				t.Error("current file was modified")
			}
		}},
		{"stale managed block refreshed, user content byte-identical", userBefore + "\n" + staleBlock + userAfter, func(t *testing.T, got string) {
			if got != userBefore+"\n"+block+userAfter {
				t.Errorf("got:\n%s", got)
			}
			if strings.Contains(got, "STALE") {
				t.Error("stale text survived")
			}
		}},
		{"user content only gets block appended", userBefore, func(t *testing.T, got string) {
			if !strings.HasPrefix(got, userBefore) || !strings.HasSuffix(got, block) {
				t.Errorf("got:\n%s", got)
			}
		}},
		{"legacy v0.3.x sections adopted in place", userBefore + legacyFile(t, readFixture(t, "legacy_rules_rev1.md")) + userAfter, func(t *testing.T, got string) {
			if strings.Count(got, "The Eight Rules of Agent Teams") != 1 || strings.Count(got, "## Activity Reporting") != 1 {
				t.Errorf("duplicated or missing sections:\n%s", got)
			}
			if !strings.HasPrefix(got, userBefore) || !strings.HasSuffix(got, userAfter) || !strings.Contains(got, block) {
				t.Errorf("user content or block wrong:\n%s", got)
			}
		}},
		{"legacy v0.1.0 rules adopted", userBefore + legacyFile(t, readFixture(t, "legacy_rules_rev2.md")), func(t *testing.T, got string) {
			if strings.Count(got, "The Eight Rules of Agent Teams") != 1 || !strings.HasSuffix(got, block) {
				t.Errorf("got:\n%s", got)
			}
		}},
		{"hand-edited legacy rules preserved, block appended", userBefore + legacyFile(t, readFixture(t, "legacy_rules_rev1.md")+"\nMY OWN RULE.\n"), func(t *testing.T, got string) {
			if !strings.Contains(got, "MY OWN RULE.") {
				t.Error("user's edit was destroyed")
			}
			if !strings.HasPrefix(got, userBefore) || !strings.Contains(got, block) {
				t.Errorf("got:\n%s", got)
			}
		}},
		{"hand-edited section only: unedited siblings still adopted", userBefore + legacyFile(t, "## The Eight Rules of Agent Teams\n\nMY FORK\n"), func(t *testing.T, got string) {
			if !strings.Contains(got, "MY FORK") || !strings.Contains(got, claudeMDBegin) {
				t.Errorf("got:\n%s", got)
			}
			if strings.Index(got, claudeMDBegin) < strings.Index(got, "MY FORK") {
				t.Error("managed block must come after the surviving stale fork so the current text reads last")
			}
			if !strings.Contains(got, "> Note: this file also contains an older, hand-edited copy of: `## The Eight Rules of Agent Teams`") {
				t.Error("supersession notice missing from block")
			}
			if strings.Count(got, "\n## Activity Reporting") != 1 {
				t.Errorf("legacy activity section not adopted:\n%s", got)
			}
		}},
		{"begin without end untouched", userBefore + claudeMDBegin + "\npartial\n", func(t *testing.T, got string) {
			if got != userBefore+claudeMDBegin+"\npartial\n" {
				t.Error("malformed file modified")
			}
		}},
		{"end before begin untouched", claudeMDEnd + "\nx\n" + claudeMDBegin + "\n", func(t *testing.T, got string) {
			if got != claudeMDEnd+"\nx\n"+claudeMDBegin+"\n" {
				t.Error("malformed file modified")
			}
		}},
		{"two blocks untouched", block + "\n" + block, func(t *testing.T, got string) {
			if got != block+"\n"+block {
				t.Error("malformed file modified")
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".claude", "CLAUDE.md")
			got := runMerge(t, path, tc.initial, true)
			tc.check(t, got)
			again := runMerge(t, path, "", false)
			if again != got {
				t.Error("second run not idempotent")
			}
		})
	}

	t.Run("missing parent dir and file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nope", "deeper", "CLAUDE.md")
		if got := runMerge(t, path, "", false); got != block {
			t.Errorf("got %q", got)
		}
	})

	t.Run("no rewrite when current", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		runMerge(t, path, userBefore+"\n"+block, true)
		if err := os.Chtimes(path, time.Unix(1000000, 0), time.Unix(1000000, 0)); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Stat(path)
		runMerge(t, path, "", false)
		after, _ := os.Stat(path)
		if !after.ModTime().Equal(before.ModTime()) {
			t.Error("file rewritten although unchanged")
		}
	})
}

func TestLegacyProtocolHashesCoverShippedText(t *testing.T) {
	lines := strings.SplitAfter(activityProtocol, "\n")
	secs := protocolSectionSpans(lines)
	if len(secs) != 3 {
		t.Fatalf("expected 3 teamster sections in activityProtocol, found %d", len(secs))
	}
	for _, sec := range secs {
		title := sec.title
		h := protocolSectionHash(strings.Join(lines[sec.from:sec.to], ""))
		if !legacyProtocolSections[h] {
			t.Errorf("shipped section %q changed (hash %s is not in legacyProtocolSections).\n"+
				"Teamster only replaces pre-sentinel CLAUDE.md sections whose hash it recognises, so every shipped revision must be listed.\n"+
				"Add this line to legacyProtocolSections in main.go and KEEP the existing entries:\n"+
				"\t%q: true, // %s\n"+
				"Without it, installs holding this text in a pre-sentinel CLAUDE.md are treated as hand-edited and duplicated.", title, h, h, title)
		}
	}
	// Previously shipped revisions must never be dropped.
	for _, h := range []string{
		"d21b561bae74af7949342fa602f175b10a1649f188fc0019bbd01b1ed20638d7",
		"7813c6c294c25e40139afed7a3b33bad4ead18e5a3401af4c2cad5d53ced2da5",
		"292fcf5e1ca718589e45d29a72573c9ff31717693a626824f83f857b720a6162",
		"5fe90a671b347dad4ebf304bd0521f6cfe299dfa2db381c2fbd80f653efd4110",
		"b5f9fddb2cc0f0e9e56d69366eed30ab647ac494347c7c4ef129c8b51363b10c",
		"634c32c36710d53849d181e3ada282f18c7f2d46a42b3cb0da44b45671f89ff5",
		"4ebde71816751d6b7e84805a6e5ef3dab2f6c11fd352adbcceede417ade824a1",
	} {
		if !legacyProtocolSections[h] {
			t.Errorf("historical hash %s was removed from legacyProtocolSections; superseded revisions must be kept", h)
		}
	}
}

func TestLegacyFixturesMatchHashes(t *testing.T) {
	for _, f := range []string{"legacy_rules_rev1.md", "legacy_rules_rev2.md"} {
		if !legacyProtocolSections[protocolSectionHash(readFixture(t, f))] {
			t.Errorf("%s hash not in legacyProtocolSections", f)
		}
	}
}


// converges re-runs the merge and fails if the file changes: every case that
// writes must also be proven a fixed point, since a case without this check
// cannot detect unbounded growth.
func converges(t *testing.T, path, got string) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if again := runMerge(t, path, "", false); again != got {
			t.Fatalf("run %d changed the file (not a fixed point)", i+2)
		}
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func capture(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	f()
	w.Close()
	os.Stdout = old
	return <-done
}

func TestMergeClaudeMDWarningNamesLinesNotDeleteAdvice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	out := capture(t, func() {
		runMerge(t, path, "# Mine\n\n## The Eight Rules of Agent Teams\n\nMY FORK\n", true)
	})
	converges(t, path, mustRead(t, path))
	for _, want := range []string{path, "The Eight Rules of Agent Teams", "starting at line 3", "runs to line 5"} {
		if !strings.Contains(out, want) {
			t.Errorf("warning missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Delete those lines") {
		t.Error("warning must not tell the user to delete a range that may hold their own text")
	}
}

func TestScanProtocolRange(t *testing.T) {
	content := "# Mine\n\nline\n\n## The Eight Rules of Agent Teams\n\nMY FORK\nmore\n\n## Other\nx\n"
	sc := scanProtocol(content, 0)
	if len(sc.adopt) != 0 || len(sc.unmatched) != 1 {
		t.Fatalf("adopt=%v unmatched=%v", sc.adopt, sc.unmatched)
	}
	if f, l := sc.unmatched[0].FirstLine().n, sc.unmatched[0].LastLine().n; f != 5 || l != 8 {
		t.Errorf("range = %d-%d, want 5-8", f, l)
	}
}

func TestManagedBlockFencesBalanced(t *testing.T) {
	_, ok := fenceMask(strings.SplitAfter(managedClaudeMDBlock("## X"), "\n"))
	if !ok {
		t.Fatal("shipped block has an unbalanced ``` fence; it would blind every later fence-aware scan")
	}
}

func TestFencedSentinelsAreNotSentinels(t *testing.T) {
	doc := "# Mine\n\nTeamster writes a block like:\n\n```\n" + claudeMDBegin + "\n...protocol...\n" + claudeMDEnd + "\n```\n\nKEEP ME\n"
	t.Run("fenced sentinels alone: fence intact, block appended", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		got := runMerge(t, path, doc, true)
		if !strings.HasPrefix(got, doc) {
			t.Errorf("user text (incl. fenced docs) not byte-identical:\n%s", got)
		}
		if !strings.HasSuffix(got, managedClaudeMDBlock()) {
			t.Error("block not appended after user content")
		}
		if again := runMerge(t, path, "", false); again != got {
			t.Error("not idempotent")
		}
	})
	t.Run("fenced sentinels plus a real stale block: real block refreshed, fence intact", func(t *testing.T) {
		stale := claudeMDBegin + "\nSTALE\n" + claudeMDEnd + "\n"
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		got := runMerge(t, path, doc+"\n"+stale, true)
		if !strings.HasPrefix(got, doc+"\n") || strings.Contains(got, "STALE") {
			t.Errorf("got:\n%s", got)
		}
		if !strings.HasSuffix(got, managedClaudeMDBlock()) {
			t.Error("real block not refreshed")
		}
		converges(t, path, got)
	})
	t.Run("lookalike begin prefix is not a sentinel", func(t *testing.T) {
		in := "<!-- teamster:beginner mistake -->\nmine\n" + claudeMDEnd + "\n"
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		got := runMerge(t, path, in, true)
		_ = got
		// one end with no real begin: malformed => untouched
		if got != in {
			t.Errorf("file changed:\n%s", got)
		}
		converges(t, path, got)
	})
}

func TestTrailingUserTextDoesNotBlockAdoption(t *testing.T) {
	for _, tail := range []string{
		"\n### My own addendum\n\nNEVER DELETE THIS LINE\n",
		"NEVER DELETE THIS LINE\n",
		"\nNEVER DELETE THIS LINE\n\n## Mine\nz\n",
	} {
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		var got string
		out := capture(t, func() {
			got = runMerge(t, path, "# Mine\n"+legacyFile(t, readFixture(t, "legacy_rules_rev1.md"))+tail, true)
		})
		if out != "" {
			t.Errorf("pristine section reported as hand-edited:\n%s", out)
		}
		if strings.Count(got, "## The Eight Rules of Agent Teams") != 1 {
			t.Errorf("rules duplicated or lost:\n%s", got)
		}
		if !strings.Contains(got, "NEVER DELETE THIS LINE") || !strings.Contains(got, strings.TrimSpace(strings.SplitN(tail, "\n", 2)[0])) {
			t.Errorf("user text lost:\n%s", got)
		}
		if again := runMerge(t, path, "", false); again != got {
			t.Error("not idempotent")
		}
	}
}

func TestUnbalancedFenceLeavesFileUntouchedAndNeverGrows(t *testing.T) {
	cases := map[string]string{
		"unclosed fence above legacy sections": "# Mine\n\n```\nunclosed\n" + legacyFile(t, readFixture(t, "legacy_rules_rev1.md")),
		"unclosed fence above a real block":    "# Mine\n\n```\nunclosed\n\n" + managedClaudeMDBlock(),
		"balanced fence straddling the block":  "# Mine\n\n```\nopen\n" + managedClaudeMDBlock() + "close\n```\n\ntail\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "CLAUDE.md")
			var got string
			out := capture(t, func() { got = runMerge(t, path, in, true) })
			if got != in {
				t.Errorf("file modified (would grow on every install):\n%s", got)
			}
			if !strings.Contains(out, "not refreshed") || !strings.Contains(out, "will retry") {
				t.Errorf("no actionable warning:\n%q", out)
			}
			for i := 0; i < 3; i++ {
				runMerge(t, path, "", false)
			}
			if b, _ := os.ReadFile(path); string(b) != in {
				t.Error("file changed across repeated installs")
			}
			if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
				t.Errorf("backup/temp files created for a skipped write: %v", ents)
			}
		})
	}
}

func TestCRLFLegacyAdopted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	in := strings.ReplaceAll(legacyFile(t, readFixture(t, "legacy_rules_rev1.md")), "\n", "\r\n")
	var got string
	out := capture(t, func() { got = runMerge(t, path, in, true) })
	if out != "" || strings.Count(got, "## The Eight Rules of Agent Teams") != 1 {
		t.Errorf("CRLF pristine file not adopted. out=%q", out)
	}
	converges(t, path, got)
}

func TestWarningRepeatsOnEveryInstall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	runMerge(t, path, "# Mine\n\n## The Eight Rules of Agent Teams\n\nMY FORK\n", true)
	out := capture(t, func() { runMerge(t, path, "", false) })
	if !strings.Contains(out, "The Eight Rules of Agent Teams") {
		t.Errorf("second install is silent about the surviving fork:\n%q", out)
	}
	before, _ := os.ReadFile(path)
	runMerge(t, path, "", false)
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Error("repeat install rewrote the file")
	}
}

func TestWriteIsAtomicAndKeepsSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles", "claude.md")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("# Mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "CLAUDE.md")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := mergeClaudeMD(link); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink replaced by a regular file")
	}
	converges(t, link, mustRead(t, link))
	b, _ := os.ReadFile(real)
	if !strings.Contains(string(b), claudeMDBegin) || !strings.HasPrefix(string(b), "# Mine\n") {
		t.Errorf("target not updated:\n%s", b)
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode changed to %v", fi.Mode().Perm())
	}
	for _, d := range []string{dir, filepath.Dir(real)} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".CLAUDE.md.teamster-") {
				t.Errorf("temp file left behind: %s", e.Name())
			}
		}
	}
}

// evalStringConst folds a string constant expression made of literals and +.
func evalStringConst(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(x.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, ok1 := evalStringConst(x.X)
		r, ok2 := evalStringConst(x.Y)
		return l + r, ok1 && ok2
	case *ast.ParenExpr:
		return evalStringConst(x.X)
	}
	return "", false
}

// protocolFromSource extracts activityProtocol from a historical main.go.
// present=false means the revision has no such const (fine). err != nil means
// it has one this folder cannot evaluate (or the file does not parse) — the
// guard must not skip that silently.
func protocolFromSource(src []byte) (text string, present bool, err error) {
	f, perr := parser.ParseFile(token.NewFileSet(), "main.go", src, 0)
	if perr != nil {
		return "", false, perr
	}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, sp := range g.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if ok && len(vs.Names) == 1 && vs.Names[0].Name == "activityProtocol" && len(vs.Values) == 1 {
				v, ok := evalStringConst(vs.Values[0])
				if !ok {
					return "", true, fmt.Errorf("activityProtocol is not a foldable string literal expression")
				}
				return v, true, nil
			}
		}
	}
	return "", false, nil
}

// unreleasedProtocolHashes maps a section hash that appears in git history to
// the reason it never reached any host (e.g. "commit abc123, reverted before
// any push or install"). Every entry MUST carry a non-empty justification.
// "Not on main" is not a reason: the operator installs from hub clones, and
// wt/* branches live there. Never exempt by ref pattern.
var unreleasedProtocolHashes = map[string]string{}

// unreadableProtocolRevisions maps a commit-hash PREFIX whose main.go cannot be
// parsed/folded by this test to the reason that is acceptable (same discipline
// as unreleasedProtocolHashes). An unlisted unreadable revision fails the test
// rather than being skipped.
var unreadableProtocolRevisions = map[string]string{}

// minHistoryCommits is the floor below which a non-shallow checkout's history
// is considered truncated: the guard fails instead of silently passing.
const minHistoryCommits = 50

var remoteSetupContent = regexp.MustCompile(`(?s)append_if_missing "[^"]*" '([^']*)'`)

func checkSectionHashes(t *testing.T, where, text string) {
	t.Helper()
	lines := strings.SplitAfter(text, "\n")
	for _, sec := range protocolSectionSpans(lines) {
		h := protocolSectionHash(strings.Join(lines[sec.from:sec.to], ""))
		if !legacyProtocolSections[h] && unreleasedProtocolHashes[h] == "" {
			t.Errorf("%s shipped %q with hash %s that is not in legacyProtocolSections.\n"+
				"Installs holding this text in a pre-sentinel CLAUDE.md would be treated as hand-edited and duplicated.\n"+
				"Add:  %q: true, // %s (%s)\n"+
				"or, if that revision never reached any host, add the hash to unreleasedProtocolHashes in this test WITH a one-line reason.",
				where, sec.title, h, h, sec.title, where)
		}
	}
}

// TestLegacyProtocolHashesCoverGitHistory walks every revision of both writers
// of teamster-headed CLAUDE.md text — main.go's activityProtocol and
// skel/lib/scripts/remote-setup.sh's append_if_missing blocks — on every ref in
// THIS clone and requires each section hash to be listed. NOTE: --all only
// sees refs present in this clone; a hub branch never fetched here (or since
// pruned) is invisible, so the set is much better than hand-enumeration but not
// closed.
// repoGit returns a git command builder for this repo that marks the checkout
// safe for the one call. Under an isolated $HOME git otherwise refuses a
// checkout owned by another user ("dubious ownership"), and this test used to
// read that as "not in a git checkout" and skip silently.
func repoGit(t *testing.T) func(args ...string) *exec.Cmd {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return func(args ...string) *exec.Cmd {
		return exec.Command("git", append([]string{"-c", "safe.directory=" + root}, args...)...)
	}
}

func TestLegacyProtocolHashesCoverGitHistory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	git := repoGit(t)
	var revParseErr strings.Builder
	revParse := git("rev-parse", "--show-prefix")
	revParse.Stderr = &revParseErr
	prefixOut, err := revParse.Output()
	if err != nil {
		if strings.Contains(revParseErr.String(), "not a git repository") {
			t.Skip("not in a git checkout")
		}
		t.Fatalf("git rev-parse: %v: %s", err, revParseErr.String())
	}
	if shallow, _ := git("rev-parse", "--is-shallow-repository").Output(); strings.TrimSpace(string(shallow)) == "true" {
		t.Skip("shallow clone: history incomplete")
	}
	prefix := strings.TrimSpace(string(prefixOut))
	logOut, err := git("log", "--all", "--format=%H", "--", "main.go").Output()
	if err != nil {
		t.Fatalf("git log failed: %v", err)
	}
	commits := strings.Fields(string(logOut))
	if len(commits) < minHistoryCommits {
		t.Fatalf("only %d historical revisions of main.go visible (< %d) in a non-shallow checkout: history looks truncated, so this guard would pass vacuously", len(commits), minHistoryCommits)
	}
	for h, why := range unreleasedProtocolHashes {
		if strings.TrimSpace(why) == "" {
			t.Errorf("unreleasedProtocolHashes[%s] has no justification", h)
		}
	}
	for c, why := range unreadableProtocolRevisions {
		if strings.TrimSpace(why) == "" {
			t.Errorf("unreadableProtocolRevisions[%s] has no justification", c)
		}
	}
	allowedUnreadable := func(c string) bool {
		for p := range unreadableProtocolRevisions {
			if strings.HasPrefix(c, p) {
				return true
			}
		}
		return false
	}
	parsed := 0
	for _, c := range commits {
		src, err := git("show", c+":"+prefix+"main.go").Output()
		if err != nil {
			continue // file absent at this commit
		}
		proto, present, perr := protocolFromSource(src)
		if perr != nil {
			if !allowedUnreadable(c) {
				t.Errorf("commit %.8s: main.go activityProtocol could not be read (%v). Fix protocolFromSource or add the commit to unreadableProtocolRevisions WITH a reason; it must not be skipped silently.", c, perr)
			}
			continue
		}
		if !present {
			continue
		}
		parsed++
		checkSectionHashes(t, fmt.Sprintf("commit %.8s main.go", c), proto)
	}
	if parsed == 0 {
		t.Fatal("no historical activityProtocol revision parsed")
	}

	rsLog, err := git("log", "--all", "--format=%H", "--", ":(top)skel/lib/scripts/remote-setup.sh").Output()
	if err != nil {
		t.Fatalf("git log remote-setup.sh: %v", err)
	}
	for _, c := range strings.Fields(string(rsLog)) {
		src, err := git("show", c+":skel/lib/scripts/remote-setup.sh").Output()
		if err != nil {
			continue
		}
		for _, m := range remoteSetupContent.FindAllStringSubmatch(string(src), -1) {
			checkSectionHashes(t, fmt.Sprintf("commit %.8s remote-setup.sh", c), m[1])
		}
	}
}

func TestLegacySectionCapExceedsShippedSections(t *testing.T) {
	lines := strings.SplitAfter(activityProtocol, "\n")
	longest := 0
	for _, sec := range protocolSectionSpans(lines) {
		if n := sec.to - sec.from; n > longest {
			longest = n
		}
	}
	for _, f := range []string{"legacy_rules_rev1.md", "legacy_rules_rev2.md"} {
		if n := len(strings.SplitAfter(readFixture(t, f), "\n")); n > longest {
			longest = n
		}
	}
	// 130-137 lines today vs a cap of 600. Require 2x headroom so a growing
	// rules text trips this before adoption silently stops working.
	if longest*2 > maxLegacySectionLines {
		t.Errorf("longest shipped section is %d lines; maxLegacySectionLines=%d no longer leaves 2x headroom — raise the cap", longest, maxLegacySectionLines)
	}
}

func TestDanglingSymlinkReplacedByRegularFile(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "CLAUDE.md")
	if err := os.Symlink(filepath.Join(dir, "missing", "target.md"), link); err != nil {
		t.Fatal(err)
	}
	if err := mergeClaudeMD(link); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("dangling symlink not replaced by a regular file: %v %v", fi, err)
	}
	converges(t, link, mustRead(t, link))
}

func TestBackupFailureSkipsWriteAndSucceeds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	orig := "# Mine\n\nhand-written\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	old := claudeMDBackup
	claudeMDBackup = func(string) (string, error) { return "", errors.New("disk full") }
	defer func() { claudeMDBackup = old }()
	var err error
	out := capture(t, func() { err = mergeClaudeMD(path) })
	ents, _ := os.ReadDir(filepath.Dir(path))
	if len(ents) != 1 {
		t.Errorf("stray files after skipped write: %v", ents)
	}
	if err != nil {
		t.Fatalf("mergeClaudeMD returned %v; a failed backup must not fail the install", err)
	}
	if b, _ := os.ReadFile(path); string(b) != orig {
		t.Errorf("file written without a backup:\n%s", b)
	}
	if !strings.Contains(out, "not refreshed") || !strings.Contains(out, "retried on the next install") {
		t.Errorf("warning unclear:\n%s", out)
	}
	claudeMDBackup = old
	if err := mergeClaudeMD(path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), claudeMDBegin) {
		t.Error("retry after backup recovers did not refresh")
	}
}

func TestPristineLegacyResurfacingBesideBlockIsRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	block := managedClaudeMDBlock()
	in := "# Mine\n\n" + block + "\nMIDDLE\n\n" + legacySection(t, "## Activity Reporting") + "\nKEEP TAIL\n"
	got := runMerge(t, path, in, true)
	if strings.Count(got, "## Activity Reporting") != 1 {
		t.Errorf("duplicate pristine section not removed:\n%s", got)
	}
	if !strings.Contains(got, "MIDDLE") || !strings.Contains(got, "KEEP TAIL") || !strings.HasPrefix(got, "# Mine\n\n"+block) {
		t.Errorf("user text damaged:\n%s", got)
	}
	converges(t, path, got)
}

func TestHandEditedSectionAfterBlockWarnsAndNotesInBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	in := managedClaudeMDBlock() + "\n## Activity Reporting\n\nMY OWN\n"
	var got string
	out := capture(t, func() { got = runMerge(t, path, in, true) })
	if !strings.Contains(out, "Activity Reporting") || !strings.Contains(got, "MY OWN") {
		t.Errorf("out=%q got=%q", out, got)
	}
	wantLine := 1 + strings.Count(got[:strings.Index(got, "## Activity Reporting\n\nMY OWN")], "\n")
	if want := fmt.Sprintf("starting at line %d ", wantLine); !strings.Contains(out, want) {
		t.Errorf("post-block warning must report the FILE-relative line (%d), want %q in:\n%s", wantLine, want, out)
	}
	if !strings.Contains(got, "older, hand-edited copy of: `## Activity Reporting`") {
		t.Error("block lacks supersession notice")
	}
	converges(t, path, got)
}

func TestScanProtocolLineOffset(t *testing.T) {
	sc := scanProtocol("## The Eight Rules of Agent Teams\n\nMY FORK\n", 30)
	if len(sc.unmatched) != 1 || sc.unmatched[0].FirstLine().n != 31 || sc.unmatched[0].LastLine().n != 33 {
		t.Fatalf("got %+v, want lines 31-33", sc.unmatched)
	}
	if sc.adopt != nil {
		t.Errorf("adopt ranges must stay local: %v", sc.adopt)
	}
}

func TestUnclosedFenceAfterBlockStillRefreshes(t *testing.T) {
	stale := claudeMDBegin + "\nSTALE\n" + claudeMDEnd + "\n"
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	got := runMerge(t, path, "# Mine\n\n"+stale+"```\nunclosed tail\n", true)
	if strings.Contains(got, "STALE") || !strings.HasPrefix(got, "# Mine\n\n"+managedClaudeMDBlock()) || !strings.HasSuffix(got, "```\nunclosed tail\n") {
		t.Errorf("stale block behind an unclosed fence was not refreshed in place:\n%s", got)
	}
	converges(t, path, got)
}

func TestSelfCheckRefusesOutputWhoseBlockIsHidden(t *testing.T) {
	// A stray odd fence with no block yet: appending would put the block inside
	// the open fence, where the next install could not find it (and would append
	// another copy forever). The self-check must refuse the write instead.
	in := "# Mine\n\n```\ncmd\n```\n```\n"
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	var got string
	out := capture(t, func() { got = runMerge(t, path, in, true) })
	if got != in || !strings.Contains(out, "not refreshed") {
		t.Errorf("got %q, out %q", got, out)
	}
	if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
		t.Errorf("backup/temp files for a refused write: %v", ents)
	}
	converges(t, path, got)
}

func TestTildeFenceWithStrayBacktickFenceNeverGrows(t *testing.T) {
	// The ~~~ dialect is not parsed. A ~~~ block holding one ``` line yields odd
	// parity; the self-check (not a second fence dialect) is what keeps this safe.
	stale := claudeMDBegin + "\nSTALE\n" + claudeMDEnd + "\n"
	for _, in := range []string{
		"# Mine\n\n~~~\n```\n~~~\n\n" + stale,
		"# Mine\n\n" + stale + "\n~~~\n```\n~~~\n",
		"# Mine\n\n~~~\n```\n~~~\n",
	} {
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		got := runMerge(t, path, in, true)
		if len(got) > len(in)+len(managedClaudeMDBlock()) {
			t.Errorf("grew beyond one block:\n%s", got)
		}
		converges(t, path, got)
	}
}

func TestSkippedWriteStillWarnsWithDiskRelativeLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	in := "# Mine\n\nfiller\n\n## The Eight Rules of Agent Teams\n\nMY FORK\n"
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	old := claudeMDBackup
	claudeMDBackup = func(string) (string, error) { return "", errors.New("read-only") }
	defer func() { claudeMDBackup = old }()
	out := capture(t, func() {
		if err := mergeClaudeMD(path); err != nil {
			t.Fatal(err)
		}
	})
	if got := mustRead(t, path); got != in {
		t.Fatalf("file changed on a skipped write: %q", got)
	}
	if !strings.Contains(out, "not refreshed") || !strings.Contains(out, "starting at line 5 ") {
		t.Errorf("operator must still learn about the fork, with on-disk line numbers:\n%s", out)
	}
}

func TestDiagnoseOutsideIsLoudButNeverFatal(t *testing.T) {
	out := capture(t, func() { diagnoseOutside("p", "no block here\n", true) })
	if !strings.Contains(out, "BUG IN TEAMSTER") || !strings.Contains(out, "please report") {
		t.Errorf("invariant violation must be loud:\n%q", out)
	}
	out = capture(t, func() { diagnoseOutside("p", claudeMDBegin+"\n", false) })
	if !strings.Contains(out, "BUG IN TEAMSTER") {
		t.Errorf("malformed-after-merge must be loud:\n%q", out)
	}
	if out := capture(t, func() { diagnoseOutside("p", "no block here\n", false) }); out != "" {
		t.Errorf("unwritten legacy file legitimately has no block, got %q", out)
	}
}

// TestWarnedLineNumbersNameTheirHeading is the property oracle for every line
// number this code prints: in the file on disk when mergeClaudeMD returns, the
// line it names contains the heading it names, and the range does not run
// backwards. It randomises layout (filler length, forks, pristine sections,
// current/stale blocks, fenced docs, stray fences) and backup failures, because
// a per-site assertion only protects the site already known; this class of bug
// has recurred each time a scanner was split.
func TestWarnedLineNumbersNameTheirHeading(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	re := regexp.MustCompile(`"(## [^"]+)" starting at line (\d+) \(runs to line (\d+)`)
	headings := []string{"## Getting Started with Teamster", "## Activity Reporting", "## The Eight Rules of Agent Teams"}
	stale := claudeMDBegin + "\nSTALE\n" + claudeMDEnd + "\n"
	piece := func() string {
		switch rng.Intn(9) {
		case 0:
			return strings.Repeat("filler line\n", rng.Intn(250))
		case 1, 2:
			return headings[rng.Intn(3)] + "\n\nFORK " + strconv.Itoa(rng.Intn(99)) + "\nmore\n"
		case 3:
			return legacySection(t, headings[rng.Intn(2)])
		case 4:
			return readFixture(t, "legacy_rules_rev1.md")
		case 5:
			return managedClaudeMDBlock()
		case 6:
			return stale
		case 7:
			return "```\ndoc\n```\n"
		default:
			if rng.Intn(4) == 0 {
				return "```\nstray\n"
			}
			return "text\n"
		}
	}
	old := claudeMDBackup
	defer func() { claudeMDBackup = old }()
	total := 0
	for i := 0; i < 500; i++ {
		var in strings.Builder
		for n := 1 + rng.Intn(8); n > 0; n-- {
			in.WriteString(piece() + "\n")
		}
		claudeMDBackup = old
		if rng.Intn(4) == 0 {
			claudeMDBackup = func(string) (string, error) { return "", errors.New("injected") }
		}
		path := filepath.Join(t.TempDir(), "CLAUDE.md")
		if err := os.WriteFile(path, []byte(in.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		out := capture(t, func() {
			if err := mergeClaudeMD(path); err != nil {
				t.Errorf("iteration %d: %v", i, err)
			}
		})
		disk := strings.Split(mustRead(t, path), "\n")
		for _, m := range re.FindAllStringSubmatch(out, -1) {
			total++
			first, _ := strconv.Atoi(m[2])
			last, _ := strconv.Atoi(m[3])
			if first < 1 || first > len(disk) || strings.TrimRight(disk[first-1], "\r") != m[1] {
				t.Fatalf("iteration %d: warning names %q at line %d, which on disk is %q\ninput:\n%s\noutput:\n%s", i, m[1], first, safeLine(disk, first), in.String(), out)
			}
			if last < first || last > len(disk) {
				t.Fatalf("iteration %d: bad range %d-%d for a %d-line file", i, first, last, len(disk))
			}
			if want := lastNonBlankBeforeNextHeading(disk, first); last != want {
				t.Fatalf("iteration %d: warning for %q says the section ends at line %d, but its last non-blank line before the next column-0 \"## \" heading (or EOF) is line %d\ninput:\n%s\noutput:\n%s", i, m[1], last, want, in.String(), out)
			}
		}
	}
	if total < 100 {
		t.Fatalf("oracle only exercised %d warnings; generator no longer produces forks", total)
	}
}

func safeLine(lines []string, n int) string {
	if n < 1 || n > len(lines) {
		return "<out of range>"
	}
	return lines[n-1]
}

// lastNonBlankBeforeNextHeading independently computes (1-indexed) where a
// section starting at line `first` really ends: the last non-blank line before
// the next column-0 "## " heading or managed-block begin sentinel outside a
// ``` fence, or before EOF. It does
// not use production span code, so it can disagree with it.
func lastNonBlankBeforeNextHeading(disk []string, first int) int {
	inFence := false
	for _, l := range disk[:first] { // fence state at the heading line
		if strings.HasPrefix(l, "```") {
			inFence = !inFence
		}
	}
	end := len(disk)
	for i := first; i < len(disk); i++ {
		l := disk[i]
		if strings.HasPrefix(l, "```") {
			inFence = !inFence
			continue
		}
		// A section also ends where the managed block begins: the scanner only
		// ever sees the text on each side of the block.
		if !inFence && (strings.HasPrefix(l, "## ") || strings.HasPrefix(strings.TrimSpace(l), claudeMDBeginPrefix)) {
			end = i
			break
		}
	}
	last := first
	for i := first; i < end; i++ {
		if strings.TrimSpace(disk[i]) != "" {
			last = i + 1
		}
	}
	return last
}
