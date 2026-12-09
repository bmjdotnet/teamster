package codexconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHookSpec_Render(t *testing.T) {
	spec := HookSpec{Event: "PreToolUse", Matcher: ".*", Command: "/home/testuser/teamster/lib/hook/codex-hook.py", TimeoutSec: 10}
	want := `[[hooks.PreToolUse]]
matcher = ".*"
[[hooks.PreToolUse.hooks]]
type = "command"
command = "/home/testuser/teamster/lib/hook/codex-hook.py"
timeout = 10
`
	if got := spec.render(); got != want {
		t.Fatalf("render() =\n%q\nwant\n%q", got, want)
	}
}

func TestHookSpec_Render_OmitsMatcherWhenEmpty(t *testing.T) {
	spec := HookSpec{Event: "SessionStart", Command: "/x/lib/hook/codex-hook.py", TimeoutSec: 10}
	got := spec.render()
	if strings.Contains(got, "matcher") {
		t.Errorf("expected no matcher line when Matcher is empty, got:\n%s", got)
	}
}

func TestTeamsterHookSpecs(t *testing.T) {
	specs := TeamsterHookSpecs("/home/testuser/teamster", DefaultHookTimeoutSec)
	if len(specs) != 5 {
		t.Fatalf("expected 5 hook specs, got %d", len(specs))
	}
	wantMatcher := map[string]string{
		"SessionStart": ".*", "PreToolUse": ".*", "PostToolUse": ".*",
		"UserPromptSubmit": "", "Stop": "",
	}
	seen := map[string]bool{}
	for _, s := range specs {
		want, ok := wantMatcher[s.Event]
		if !ok {
			t.Errorf("unexpected event %q", s.Event)
			continue
		}
		seen[s.Event] = true
		if s.Command != "python3 /home/testuser/teamster/lib/hook/codex-hook.py" {
			t.Errorf("event %s: command = %q, want the python3-prefixed codex-hook.py invocation", s.Event, s.Command)
		}
		if s.Matcher != want {
			t.Errorf("event %s: matcher = %q, want %q", s.Event, s.Matcher, want)
		}
	}
	for event := range wantMatcher {
		if !seen[event] {
			t.Errorf("missing hook spec for event %q", event)
		}
	}
}

// The pre-existing three events must keep their trust hashes byte for byte
// (adding UserPromptSubmit/Stop must not invalidate trust for them); the new
// two are pinned too. Values for the first three equal the golden table in
// test_remote_codex_setup.py for the same inputs.
func TestTeamsterHookSpecs_TrustHashesPinned(t *testing.T) {
	want := map[string]string{
		"SessionStart":     "sha256:1aeb3b44dedca33df18e848f4e29f57a4053f3f817f5abb9116adaff2d288552",
		"PreToolUse":       "sha256:d3402508ee53768e4b03235f006d34162cf1adda6037b192122b577c8d5d514a",
		"PostToolUse":      "sha256:f6a546c4a7fb5b53abb60851b71f7c1c58d481f7b7a94f8093249cb7e0e29c11",
		"UserPromptSubmit": "sha256:063a0c49c0c7a0fe25fc1c2e6a244d0f64118e79f559e56a790c0a1dc0eddbb8",
		"Stop":             "sha256:a0888350ab42ab6dd1090991c09d64ac1e2723f163a7ee5fc46cabdae5500a56",
	}
	for _, s := range TeamsterHookSpecs("/home/alice/teamster", 10) {
		got, err := TrustedHash(s.definition())
		if err != nil {
			t.Fatalf("TrustedHash(%s): %v", s.Event, err)
		}
		if got != want[s.Event] {
			t.Errorf("%s: trust hash = %s, want %s", s.Event, got, want[s.Event])
		}
	}
}

func TestWriteHooks_FiveEventsWithTrustBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("PATH", t.TempDir())
	if _, err := WriteHooks(path, TeamsterHookSpecs("/x", DefaultHookTimeoutSec)); err != nil {
		t.Fatalf("WriteHooks: %v", err)
	}
	data, _ := os.ReadFile(path)
	content := string(data)
	for _, ev := range []string{"UserPromptSubmit", "Stop"} {
		block := "[[hooks." + ev + "]]\n[[hooks." + ev + ".hooks]]\ntype = \"command\"\n"
		if !strings.Contains(content, block) {
			t.Errorf("%s: expected registration with no matcher line, got:\n%s", ev, content)
		}
	}
	for _, snake := range []string{"session_start", "pre_tool_use", "post_tool_use", "user_prompt_submit", "stop"} {
		if !strings.Contains(content, ":"+snake+":0:0") {
			t.Errorf("missing trust state key for %s", snake)
		}
	}
	if n := strings.Count(content, "trusted_hash ="); n != 5 {
		t.Errorf("trusted_hash count = %d, want 5", n)
	}
}

func TestWriteHooks_FreshFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("PATH", t.TempDir()) // no codex on PATH — doctor gate skips

	specs := TeamsterHookSpecs("/x", DefaultHookTimeoutSec)
	result, err := WriteHooks(path, specs)
	if err != nil {
		t.Fatalf("WriteHooks: %v", err)
	}
	if !result.Sections["hooks"].Changed || !result.Sections["hooks-state"].Changed {
		t.Fatalf("expected both sections Changed on fresh write, got %+v", result.Sections)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, want := range []string{
		"[[hooks.SessionStart]]", "[[hooks.PreToolUse]]", "[[hooks.PostToolUse]]",
		"[hooks.state]",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("expected %q in written config:\n%s", want, content)
		}
	}

	// The trust-state keys must embed this exact config path.
	wantKeyFragment := path + ":pre_tool_use:0:0"
	if !strings.Contains(content, wantKeyFragment) {
		t.Errorf("expected trust-state key containing %q, got:\n%s", wantKeyFragment, content)
	}

	// The written trusted_hash must equal what TrustedHash computes
	// independently for the same definition — the write path and the
	// standalone function must never diverge.
	preToolUse := specs[1]
	if preToolUse.Event != "PreToolUse" {
		t.Fatalf("test assumption broken: specs[1] is %q, not PreToolUse", preToolUse.Event)
	}
	wantHash, err := TrustedHash(preToolUse.definition())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, wantHash) {
		t.Errorf("expected computed trusted_hash %q in written config:\n%s", wantHash, content)
	}
}

// TestWriteHooks_RerunAlwaysRewrites proves the AlwaysUpsert contract: unlike
// WriteMCPServers, a hook definition change on rerun must fully replace the
// previous block (and its now-stale trust hash), never skip because a
// marked section already exists.
func TestWriteHooks_RerunAlwaysRewrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("PATH", t.TempDir())

	first := TeamsterHookSpecs("/x", 10)
	if _, err := WriteHooks(path, first); err != nil {
		t.Fatalf("first WriteHooks: %v", err)
	}
	firstData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an upgrade: the timeout changes, which must change the
	// trusted_hash for every event (same reasoning as codex-rs's own
	// silent-invalidation behavior — see hooktrust.go).
	second := TeamsterHookSpecs("/x", 15)
	result, err := WriteHooks(path, second)
	if err != nil {
		t.Fatalf("second WriteHooks: %v", err)
	}
	if !result.Sections["hooks"].Changed || !result.Sections["hooks-state"].Changed {
		t.Fatalf("expected AlwaysUpsert to report Changed=true on rerun even with no operator edits, got %+v", result.Sections)
	}

	secondData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstData) == string(secondData) {
		t.Fatal("expected the rewritten config to differ after a timeout change")
	}
	content := string(secondData)
	if strings.Count(content, "[[hooks.PreToolUse]]") != 1 {
		t.Fatalf("expected exactly one [[hooks.PreToolUse]] after rerun (no duplication), got:\n%s", content)
	}
	if !strings.Contains(content, "timeout = 15") {
		t.Errorf("expected the new timeout in the rewritten config:\n%s", content)
	}
	if strings.Contains(content, "timeout = 10") {
		t.Errorf("expected the stale timeout=10 hooks block to be fully replaced, not left alongside the new one:\n%s", content)
	}
}

func TestWriteHooks_RealCodex_DoctorGateAcceptsValidWrite(t *testing.T) {
	if !codexAvailable(t) {
		t.Skip("codex not found in PATH — skipping real-binary integration test")
	}
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	path := filepath.Join(codexHome, "config.toml")
	if err := os.WriteFile(path, []byte("model = \"gpt-5.5\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	specs := TeamsterHookSpecs(codexHome, DefaultHookTimeoutSec)
	result, err := WriteHooks(path, specs)
	if err != nil {
		t.Fatalf("WriteHooks: %v", err)
	}
	if result.Doctor.Status != DoctorOK {
		t.Fatalf("expected DoctorOK, got %+v", result.Doctor)
	}
	if result.RolledBack {
		t.Fatal("did not expect a rollback on a valid write")
	}
}
