package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestClaudeMDBundleFileIsCurrent: the checked-in skel copy of the remote
// CLAUDE.md bundle (shipped by client mode, which has no Go to render it)
// must equal what the hub installer renders. Regenerate with
// TEAMSTER_UPDATE_CLAUDEMD_BUNDLE=1 go test ./cmd/teamster-install -run ClaudeMDBundle.
func TestClaudeMDBundleFileIsCurrent(t *testing.T) {
	want, err := claudeMDBundle()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "..", "..", "skel", claudeMDBundlePath)
	if os.Getenv("TEAMSTER_UPDATE_CLAUDEMD_BUNDLE") == "1" {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (regenerate with TEAMSTER_UPDATE_CLAUDEMD_BUNDLE=1)", path, err)
	}
	if string(got) != string(want) {
		t.Fatalf("skel/%s is stale against the hub's renderer; regenerate with TEAMSTER_UPDATE_CLAUDEMD_BUNDLE=1", claudeMDBundlePath)
	}

	dir := t.TempDir()
	hub := filepath.Join(dir, claudeMDBundlePath)
	if err := writeClaudeMDBundle(hub); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hub); string(b) != string(want) {
		t.Fatal("writeClaudeMDBundle wrote something other than claudeMDBundle()")
	}
}

// remoteLegacyAppend is what remote-setup.sh appended to a remote CLAUDE.md
// before the managed block existed (both sections, as printf "\n%s\n" wrote
// them). Its two hashes are in legacyProtocolSections.
const remoteLegacyAppend = "\n## Activity Reporting\n\nYou have three MCP tools from the `activity` server. Use them every turn:\n\n" +
	"1. **`reportActivity(type, message)`** — call at the start of each turn before\n" +
	"   doing work. Types: thought, reading, writing, executing, planning, reviewing.\n" +
	"   Keep messages under 8 words, imperative.\n\n" +
	"2. **`setOverallIntent(message)`** — call on your first turn to declare your\n" +
	"   mission. Update when focus shifts fundamentally.\n\n" +
	"3. **`completeActivity(message)`** — call when you finish a task or turn.\n\n" +
	"Every turn. No exceptions.\n" +
	"\n## The Eight Rules of Agent Teams\n\n" +
	"**I.** Use one persistent team per project — create once, reuse across all tasks.\n" +
	"**II.** Name agents for their domain, not their role (@store, @engine, not @builder).\n" +
	"**III.** Route work by affinity — send tasks to agents that already touched those files.\n" +
	"**IV.** Match the model to the cognitive load (haiku=search, sonnet=implement, opus=review).\n" +
	"**V.** Never kill idle agents — idle means ready, not done.\n" +
	"**VI.** Name entities consistently: @agent, #team, <model>.\n" +
	"**VII.** Let agents talk to each other directly via SendMessage — the lead does not relay.\n" +
	"**VIII.** Verify autonomously (build, test, exercise) before reporting work as done.\n"

// TestPythonClaudeMDMergeMatchesGo runs the hub's mergeClaudeMD and the
// remote port (skel/lib/scripts/claude-md-merge.py) on the same inputs, twice
// each, and requires byte-identical files after every run.
func TestPythonClaudeMDMergeMatchesGo(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	bundle := filepath.Join(t.TempDir(), "bundle.json")
	if err := writeClaudeMDBundle(bundle); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "..", "skel", "lib", "scripts", "claude-md-merge.py")
	block := managedClaudeMDBlock()
	user := "# My rules\n\nAlways use tabs.\n"
	handEdited := strings.Replace(remoteLegacyAppend, "Every turn. No exceptions.", "Most turns.", 1)
	cases := map[string]string{
		"absent":                   "\x00absent",
		"empty":                    "",
		"user only":                user,
		"remote legacy append":     user + remoteLegacyAppend,
		"remote legacy then user":  user + remoteLegacyAppend + "\n## Mine\n\nkeep me\n",
		"hub legacy rev1":          legacyFile(t, readFixture(t, "legacy_rules_rev1.md")),
		"hub legacy rev2 crlf":     strings.ReplaceAll(user+legacyFile(t, readFixture(t, "legacy_rules_rev2.md")), "\n", "\r\n"),
		"hand-edited legacy":       user + handEdited,
		"stale block between user": user + "\n" + claudeMDBegin + "\nold protocol\n" + claudeMDEnd + "\n\n# After\n\ntext\n",
		"current block":            user + "\n" + block,
		"block no trailing nl":     user + "\n" + strings.TrimSuffix(block, "\n"),
		"fenced sentinel doc":      user + "```\n" + claudeMDBegin + "\n```\n",
		"unbalanced sentinels":     user + claudeMDBegin + "\nx\n",
		"fence hides block":        "```\n" + block + "```\n",
		"legacy beside block":      user + "\n" + block + remoteLegacyAppend,
	}
	for name, initial := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			goPath := filepath.Join(dir, "go", "CLAUDE.md")
			pyPath := filepath.Join(dir, "py", "CLAUDE.md")
			for _, p := range []string{goPath, pyPath} {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if initial != "\x00absent" {
					if err := os.WriteFile(p, []byte(initial), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			for run := 1; run <= 2; run++ {
				if err := mergeClaudeMD(goPath); err != nil {
					t.Fatalf("run %d: mergeClaudeMD: %v", run, err)
				}
				if out, err := exec.Command(py, script, bundle, pyPath).CombinedOutput(); err != nil {
					t.Fatalf("run %d: claude-md-merge.py: %v\n%s", run, err, out)
				}
				g, gerr := os.ReadFile(goPath)
				p, perr := os.ReadFile(pyPath)
				if (gerr == nil) != (perr == nil) || string(g) != string(p) {
					t.Fatalf("run %d: Go and Python disagree\n--- go (err=%v)\n%q\n--- python (err=%v)\n%q", run, gerr, g, perr, p)
				}
			}
		})
	}
}
