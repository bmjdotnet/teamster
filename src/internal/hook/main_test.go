package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain points $HOME at a scratch directory for every test in this package.
//
// It is not cosmetic isolation. ProcessEvent calls writeSessionID
// unconditionally, which writes $HOME/.claude/current-session-id — so before
// this existed, running `go test ./internal/hook/` on a developer's machine
// overwrote that developer's own live session id with a test fixture value like
// "solosess0001". That file is the fallback session identity read by
// internal/mcp/wms, internal/mcp/roster, internal/mcp/health and
// internal/wms/hookobserver when a caller supplies no session id, so clobbering
// it mis-scopes whatever those resolve next. Four test files in this package
// reach ProcessEvent (solo, marker, mcp_fallback, model) and only solo_test.go
// redirected HOME, per-subtest; the rest wrote to the real one.
//
// Two other product reads also resolve through $HOME and are now contained:
// hasTeam() (reads .claude/teams) and getModel() (reads .claude/settings.json,
// reached only when an event carries no TranscriptPath). getModel in particular
// meant tests were silently picking up whichever model the developer had
// configured. Nothing asserts on that value, so nothing was wrong — but a test
// reading developer state is a latent fixture that changes between machines.
//
// .claude is created so writeSessionID's os.WriteFile actually succeeds:
// it does no MkdirAll and discards its error, so without the directory the
// write would silently no-op and the tested path would diverge from production
// in exactly the way that hides a bug in it.
//
// Per-test overrides still work and are still needed: solo_test.go's setHome
// uses t.Setenv to choose whether .claude/teams exists, which is what makes
// hasTeam()'s two branches testable. t.Setenv restores to the value set here,
// so the two layers compose. t.Setenv is incompatible with t.Parallel, so no
// test in this package may call t.Parallel — see setHome's comment.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "teamster-hook-test-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create scratch HOME: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create scratch HOME/.claude: %v\n", err)
		_ = os.RemoveAll(home)
		os.Exit(1)
	}
	if err := os.Setenv("HOME", home); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: set HOME: %v\n", err)
		_ = os.RemoveAll(home)
		os.Exit(1)
	}

	// The test process descends from whatever claude launched `go test` — on a
	// developer's tmux teammate that is a process carrying --agent-name and
	// --parent-session-id, which would stamp every ProcessEvent fixture with the
	// developer's own identity. Tests that exercise the walk set parentIdentity
	// themselves.
	parentIdentity = func() (parentArgs, bool) { return parentArgs{}, false }
	ownerPID = func() (int, bool) { return 0, false }

	code := m.Run()

	// os.Exit skips deferred calls, so clean up explicitly before exiting.
	_ = os.RemoveAll(home)
	os.Exit(code)
}
