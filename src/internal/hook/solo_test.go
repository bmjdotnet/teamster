package hook

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// discardServer returns an httptest server that accepts and drops POSTs, so
// ProcessEvent's fire-and-forget postEvent succeeds without touching a real hub.
func discardServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
}

// additionalContext decodes ProcessEvent's stdout JSON and returns the
// hookSpecificOutput.additionalContext string.
func additionalContext(t *testing.T, out string) string {
	t.Helper()
	if out == "" {
		return ""
	}
	var m struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
			Decision          string `json:"decision"`
			Reason            string `json:"reason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("unmarshal ProcessEvent output: %v\noutput=%q", err, out)
	}
	return m.HookSpecificOutput.AdditionalContext
}

func decision(t *testing.T, out string) (decision, reason string) {
	t.Helper()
	if out == "" {
		return "", ""
	}
	var m struct {
		HookSpecificOutput struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("unmarshal ProcessEvent output: %v\noutput=%q", err, out)
	}
	return m.HookSpecificOutput.Decision, m.HookSpecificOutput.Reason
}

// bootstrapMarker must match the nudge ProcessEvent actually emits (hook.go's
// UserPromptSubmit case), not the slash command it once named. This asserted
// v0.2.0's "/teamster:bootstrap" until 2026-11-02 while production emitted
// "/teamster:start".
const bootstrapMarker = "Run /teamster:start"

// setHome points os.UserHomeDir (and so hasTeam) at a scratch directory, with or
// without a team config in it. This is what makes the two hasTeam() branches
// below testable at all: the previous version of this test branched on whatever
// the ambient $HOME happened to contain, so on any dev host — all of which have a
// ~/.claude/teams/*/config.json — the no-team branch never ran and its assertion
// was never evaluated. That is how a wrong marker string survived three releases
// while the suite stayed green here and red in every hermetic gate. Fixing the
// string alone would have left the structure that hid it.
//
// It also stops the suite writing to the developer's real home: ProcessEvent
// records the session id under $HOME, so before this fixture every `go test ./...`
// on a dev host overwrote the live ~/.claude/current-session-id with this test's
// fake ids. Nobody was looking for that; the scratch $HOME closes it.
//
// Do NOT add t.Parallel() to any test that calls this: t.Setenv panics in a
// parallel test, and the parent's cross-subtest reads below would become a data
// race.
func setHome(t *testing.T, withTeam bool) {
	t.Helper()
	home := t.TempDir()
	// .claude unconditionally, matching TestMain's scratch $HOME and for the same
	// reason: writeSessionID does no MkdirAll and discards its error, so without
	// the directory the write silently no-ops and the exercised path stops
	// resembling production. Creating it only in the withTeam branch left
	// solo/withTeam=false and team/noTeamDir hitting exactly the no-op TestMain's
	// comment warns about — two adjacent files cross-referencing each other and
	// disagreeing. hasTeam() reads .claude/teams, so an empty .claude still
	// yields false and the fixture self-check below is unaffected.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatalf("mkdir scratch .claude: %v", err)
	}
	if withTeam {
		dir := filepath.Join(home, ".claude", "teams", "someteam")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir team dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o644); err != nil {
			t.Fatalf("write team config: %v", err)
		}
	}
	t.Setenv("HOME", home)
	if got := hasTeam(); got != withTeam {
		t.Fatalf("hasTeam() = %v under a $HOME built with withTeam=%v — the fixture does not control what it is meant to control", got, withTeam)
	}
}

// promptContext runs one UserPromptSubmit through ProcessEvent and returns its
// additionalContext.
func promptContext(t *testing.T, serverURL, sessionID string, solo bool) string {
	t.Helper()
	ev := HookEvent{HookEventName: "UserPromptSubmit", SessionID: sessionID}
	raw := map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": sessionID}
	return additionalContext(t, ProcessEvent(ev, raw, serverURL, t.TempDir(), solo))
}

// TestSolo_UserPromptSubmit_TeamHalfSuppressed covers gates (a) and (b): in solo
// mode the additionalContext is exactly the activity half — no team-dispatch
// mandate and no bootstrap nudge. In team mode it begins with the full
// activity+dispatch string (byte-identical to pre-solo), and the bootstrap nudge
// appears iff no team dir exists. Both hasTeam() branches are exercised
// deterministically via setHome, so neither assertion can go unevaluated.
func TestSolo_UserPromptSubmit_TeamHalfSuppressed(t *testing.T) {
	srv := discardServer(t)
	defer srv.Close()

	wantPrefix := ACTIVITY_INSTRUCTION + TEAM_DISPATCH_INSTRUCTION

	// Solo suppresses both the dispatch mandate and the nudge, and must do so
	// regardless of whether a team dir exists — the nudge is gated on solo first.
	for _, withTeam := range []bool{false, true} {
		t.Run(fmt.Sprintf("solo/withTeam=%v", withTeam), func(t *testing.T) {
			setHome(t, withTeam)
			got := promptContext(t, srv.URL, "solosess0001", true)
			if got != ACTIVITY_INSTRUCTION {
				t.Errorf("solo additionalContext != ACTIVITY_INSTRUCTION\n got=%q\nwant=%q", got, ACTIVITY_INSTRUCTION)
			}
			if strings.Contains(got, "Agent Teams") {
				t.Error("solo additionalContext must not contain the team-dispatch mandate")
			}
			if strings.Contains(got, bootstrapMarker) {
				t.Error("solo additionalContext must not contain the bootstrap nudge")
			}
		})
	}

	// Team mode, no team dir: activity+dispatch followed by the bootstrap nudge.
	var noTeamCtx string
	t.Run("team/noTeamDir", func(t *testing.T) {
		setHome(t, false)
		noTeamCtx = promptContext(t, srv.URL, "teamsess0001", false)
		if !strings.HasPrefix(noTeamCtx, wantPrefix) {
			t.Errorf("team additionalContext missing activity+dispatch prefix\n got=%q\nwant prefix=%q", noTeamCtx, wantPrefix)
		}
		if !strings.Contains(noTeamCtx, bootstrapMarker) {
			t.Errorf("team additionalContext without a team must contain the bootstrap nudge %q\n got=%q", bootstrapMarker, noTeamCtx)
		}
		// The nudge is the ONLY permitted suffix. Asserted as a suffix on the
		// prefix rather than against a copy of the sentence, so the test does not
		// duplicate production text that could drift independently.
		if !strings.HasPrefix(strings.TrimPrefix(noTeamCtx, wantPrefix), "\n\n") {
			t.Errorf("the nudge must be appended to activity+dispatch, not interleaved\n got=%q", noTeamCtx)
		}
	})

	// Team mode, team dir present: activity+dispatch exactly, no nudge.
	var withTeamCtx string
	t.Run("team/withTeamDir", func(t *testing.T) {
		setHome(t, true)
		withTeamCtx = promptContext(t, srv.URL, "teamsess0001", false)
		if withTeamCtx != wantPrefix {
			t.Errorf("team additionalContext with a team present must be exactly activity+dispatch\n got=%q\nwant=%q", withTeamCtx, wantPrefix)
		}
	})

	// Non-degeneracy: the two team-mode outputs must actually differ. Without
	// this, a hasTeam() that always returned the same answer — or a nudge that
	// stopped being appended — would satisfy every assertion above that still ran.
	if noTeamCtx != "" && withTeamCtx != "" && noTeamCtx == withTeamCtx {
		t.Error("team-mode context is identical with and without a team dir — the nudge gate is no longer observable, so the branches above prove nothing")
	}
}

// TestSolo_PreToolUse_BareAgentAllowed covers gate (c): a bare Agent (no
// name field) is silently allowed in all modes — the bare-Agent block was
// removed in the implicit-teams migration.
func TestSolo_PreToolUse_BareAgentAllowed(t *testing.T) {
	srv := discardServer(t)
	defer srv.Close()

	bareInput := map[string]interface{}{"description": "do a thing", "name": "scout"}

	// Solo: no block, silent allow — ProcessEvent returns "".
	soloEvent := HookEvent{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "solosess0002", ToolInput: bareInput}
	soloRaw := map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Agent", "session_id": "solosess0002", "tool_input": bareInput,
	}
	soloOut := ProcessEvent(soloEvent, soloRaw, srv.URL, t.TempDir(), true)
	if soloOut != "" {
		t.Errorf("solo bare-Agent must produce no output (silent allow), got %q", soloOut)
	}

	// Team: also silently allowed — bare-Agent blocking was removed.
	teamEvent := HookEvent{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "teamsess0002", ToolInput: bareInput}
	teamRaw := map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Agent", "session_id": "teamsess0002", "tool_input": bareInput,
	}
	teamOut := ProcessEvent(teamEvent, teamRaw, srv.URL, t.TempDir(), false)
	if dec, _ := decision(t, teamOut); dec == "block" {
		t.Errorf("team bare-Agent must not be blocked (implicit-teams migration), got output=%q", teamOut)
	}
}

// TestSolo_TeamMode_ContextByteIdentical asserts the !solo composition is exactly
// the strings that existed before the const split — guarding the invariant that
// solo mode is a pure suppression and team mode is unchanged.
func TestSolo_TeamMode_ContextByteIdentical(t *testing.T) {
	want := "Before starting work this turn, call reportActivity(type, message) " +
		"and setOverallIntent(message) if not already set. " +
		"Types: thought, reading, writing, executing, planning, reviewing. " +
		"Keep messages under 8 words, imperative: 'inspect host health', 'fix auth bug'. " +
		"Call completeActivity(message) when you finish a task or turn's objective. " +
		"If working on a WMS-tracked entity and you haven't called wms_setFocus yet this session, " +
		"do so now — it's the cost-bearing focus (reportActivity is cosmetic only).\n\n" +
		"When dispatching parallel work, spawn named teammates, giving each a `name` for addressability drawn from the code or component it owns, not a role. " +
		"Route follow-up work by affinity: prefer an existing idle teammate that already holds the context, and spawn a new one only when none does. " +
		"Content for a teammate goes in `mailbox_queue(to, body)`, which stores it but cannot always wake the recipient: send a SendMessage only when the result returns a `poke`, and then only that poke, copied verbatim (a decorated poke is not recognised), never content; otherwise send nothing, and the mail arrives by a wake or at the recipient's next check-in. Keep substance in the mailbox, not in your turn result: Claude Code truncates long turn results, while a mailbox body holds 32768 bytes, so end a turn that queued mail with a short result that points at it. " +
		"Teammates message each other the same way, and the lead monitors but does not relay. " +
		"Idle teammates keep their context and resume when woken, on their next turn, not instantly. " +
		"Keep all teammates alive until the human operator reviews and accepts the work. " +
		"Verify autonomously: build, test and exercise the result before presenting it as done."
	if got := ACTIVITY_INSTRUCTION + TEAM_DISPATCH_INSTRUCTION; got != want {
		t.Errorf("activity+dispatch composition drifted from pre-split bytes\n got=%q\nwant=%q", got, want)
	}
}
