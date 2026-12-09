package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/store"
)

func TestContextWindowForModel(t *testing.T) {
	cases := []struct {
		model      string
		wantWindow int64
		wantOK     bool
	}{
		{"claude-sonnet-5", 1_000_000, true},
		{"sonnet", 1_000_000, true},
		{"claude-opus-4-6", 1_000_000, true},
		{"claude-haiku-4-5", 1_000_000, true},
		{"fable", 1_000_000, true},
		{"gpt-5.5", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		window, ok := contextWindowForModel(c.model)
		if window != c.wantWindow || ok != c.wantOK {
			t.Errorf("contextWindowForModel(%q) = (%d, %v), want (%d, %v)", c.model, window, ok, c.wantWindow, c.wantOK)
		}
	}
}

// writeSidecarTranscript materializes a teammate transcript + .meta.json
// sidecar under a fake $HOME, matching the real
// ~/.claude/projects/<proj>/<sessionID>/subagents/agent-<id>.{jsonl,meta.json}
// layout findTeammateTranscript globs against.
func writeSidecarTranscript(t *testing.T, home, sessionID, agentID string, meta agentSidecar, lines []string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", "proj", sessionID, "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	jsonlPath := filepath.Join(dir, "agent-"+agentID+".jsonl")
	content := ""
	for _, l := range lines {
		content += l + "\n"
	}
	if err := os.WriteFile(jsonlPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}
	metaData, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	metaPath := filepath.Join(dir, "agent-"+agentID+".meta.json")
	if err := os.WriteFile(metaPath, metaData, 0o644); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	return jsonlPath
}

func assistantLine(inputTokens, cacheRead, cacheCreation, outputTokens int64) string {
	line := map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"role": "assistant",
			"usage": map[string]any{
				"input_tokens":                inputTokens,
				"cache_read_input_tokens":     cacheRead,
				"cache_creation_input_tokens": cacheCreation,
				"output_tokens":               outputTokens,
			},
		},
	}
	b, _ := json.Marshal(line)
	return string(b)
}

func userLine() string {
	line := map[string]any{"type": "user", "message": map[string]any{"role": "user"}}
	b, _ := json.Marshal(line)
	return string(b)
}

func TestTeammateContextState_Walk_UsesMostRecentUsage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	path := writeSidecarTranscript(t, home, "sess-1", "acollector1",
		agentSidecar{Model: "sonnet"},
		[]string{
			assistantLine(2, 50_000, 1_000, 500),
			userLine(),
			assistantLine(2, 117_000, 1_500, 300), // most recent — must win
		})

	st := &teammateContextState{transcriptPath: path}
	if err := st.walk(); err != nil {
		t.Fatalf("walk: %v", err)
	}
	if !st.haveUsage {
		t.Fatal("expected haveUsage = true")
	}
	if st.lastUsage.CacheReadInputTokens != 117_000 {
		t.Errorf("lastUsage.CacheReadInputTokens = %d, want 117000 (most recent row, not cumulative)", st.lastUsage.CacheReadInputTokens)
	}
}

func TestTeammateContextState_Walk_IncrementalAcrossTicks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dir := filepath.Join(home, ".claude", "projects", "proj", "sess-1", "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "agent-acollector1.jsonl")
	if err := os.WriteFile(path, []byte(assistantLine(2, 10_000, 100, 50)+"\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	st := &teammateContextState{transcriptPath: path}
	if err := st.walk(); err != nil {
		t.Fatalf("walk 1: %v", err)
	}
	if st.lastUsage.CacheReadInputTokens != 10_000 {
		t.Fatalf("after first walk, CacheReadInputTokens = %d, want 10000", st.lastUsage.CacheReadInputTokens)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString(assistantLine(2, 20_000, 200, 60) + "\n"); err != nil {
		t.Fatalf("append: %v", err)
	}
	f.Close()

	if err := st.walk(); err != nil {
		t.Fatalf("walk 2: %v", err)
	}
	if st.lastUsage.CacheReadInputTokens != 20_000 {
		t.Errorf("after second walk, CacheReadInputTokens = %d, want 20000 (only new bytes scanned, cursor advanced)", st.lastUsage.CacheReadInputTokens)
	}
}

func TestTeammateContextTracker_Update_Transcript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	writeSidecarTranscript(t, home, "sess-1", "acollector1",
		agentSidecar{Model: "claude-sonnet-5"},
		[]string{assistantLine(2, 117_000, 1_500, 300)})

	tr := newTeammateContextTracker()
	result := tr.Update("sess-1", "@collector", "acollector1", store.BackendInProcess, "", 0, false)

	if result.Source != gauge.ContextSourceTranscript {
		t.Fatalf("Source = %q, want transcript", result.Source)
	}
	if result.Window != 1_000_000 {
		t.Errorf("Window = %d, want 1000000", result.Window)
	}
	wantUsed := int64(2 + 117_000 + 1_500)
	if result.Used != wantUsed {
		t.Errorf("Used = %d, want %d", result.Used, wantUsed)
	}
	if !result.LongCtx {
		t.Error("LongCtx = false, want true (window above 200k threshold)")
	}
	wantFillPct := float64(wantUsed) / 1_000_000.0
	if result.FillPct != wantFillPct {
		t.Errorf("FillPct = %v, want %v", result.FillPct, wantFillPct)
	}
}

func TestTeammateContextTracker_Update_NoTranscript_Unavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	tr := newTeammateContextTracker()
	result := tr.Update("sess-1", "@ghost", "aghost1", store.BackendInProcess, "claude-opus-4-6", 1_000_000, true)

	if result.Source != gauge.ContextSourceUnavailable {
		t.Fatalf("Source = %q, want unavailable", result.Source)
	}
	if result.Window != 0 || result.Used != 0 || result.FillPct != 0 || result.LongCtx {
		t.Errorf("expected all-zero result for unavailable, got %+v", result)
	}
}

func TestTeammateContextTracker_Update_SameModelLeadFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// A model string that resolves to no known class (contextWindowForModel
	// fails), but matches the lead's own model exactly.
	writeSidecarTranscript(t, home, "sess-1", "acollector1",
		agentSidecar{Model: "some-future-model"},
		[]string{assistantLine(2, 50_000, 1_000, 300)})

	tr := newTeammateContextTracker()
	result := tr.Update("sess-1", "@collector", "acollector1", store.BackendInProcess, "some-future-model", 900_000, true)

	if result.Source != gauge.ContextSourceFallback {
		t.Fatalf("Source = %q, want fallback", result.Source)
	}
	if result.Window != 900_000 {
		t.Errorf("Window = %d, want 900000 (borrowed from lead)", result.Window)
	}
}

func TestTeammateContextFromLedger(t *testing.T) {
	cases := []struct {
		name         string
		model        string
		totalInput   int64
		leadModel    string
		leadWindow   int64
		leadWindowOK bool
		wantSource   string
		wantWindow   int64
		wantUsed     int64
	}{
		{
			name:       "known model class",
			model:      "claude-sonnet-5",
			totalInput: 50_000,
			wantSource: gauge.ContextSourceTokenLedger,
			wantWindow: 1_000_000,
			wantUsed:   50_000,
		},
		{
			name:         "unknown model, same as lead",
			model:        "some-future-model",
			totalInput:   30_000,
			leadModel:    "some-future-model",
			leadWindow:   900_000,
			leadWindowOK: true,
			wantSource:   gauge.ContextSourceTokenLedger,
			wantWindow:   900_000,
			wantUsed:     30_000,
		},
		{
			name:         "unknown model, different from lead",
			model:        "some-future-model",
			totalInput:   30_000,
			leadModel:    "claude-opus-4-6",
			leadWindow:   1_000_000,
			leadWindowOK: true,
			wantSource:   gauge.ContextSourceUnavailable,
		},
		{
			name:       "empty model",
			model:      "",
			totalInput: 30_000,
			wantSource: gauge.ContextSourceUnavailable,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result := teammateContextFromLedger(c.model, c.totalInput, c.leadModel, c.leadWindow, c.leadWindowOK)
			if result.Source != c.wantSource {
				t.Errorf("Source = %q, want %q", result.Source, c.wantSource)
			}
			if result.Source == gauge.ContextSourceTokenLedger {
				if result.Window != c.wantWindow {
					t.Errorf("Window = %d, want %d", result.Window, c.wantWindow)
				}
				if result.Used != c.wantUsed {
					t.Errorf("Used = %d, want %d", result.Used, c.wantUsed)
				}
			}
		})
	}
}

func TestTeammateContextTracker_Update_DifferentModel_NoFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	writeSidecarTranscript(t, home, "sess-1", "acollector1",
		agentSidecar{Model: "some-future-model"},
		[]string{assistantLine(2, 50_000, 1_000, 300)})

	tr := newTeammateContextTracker()
	// Lead is on a different, known model — fallback must not apply since
	// the models don't match.
	result := tr.Update("sess-1", "@collector", "acollector1", store.BackendInProcess, "claude-opus-4-6", 1_000_000, true)

	if result.Source != gauge.ContextSourceUnavailable {
		t.Fatalf("Source = %q, want unavailable (models differ, no fallback)", result.Source)
	}
}

func TestFindTeammateTranscript_ByRosterAgentID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := writeSidecarTranscript(t, home, "sess-1", "alive1", agentSidecar{Model: "sonnet"},
		[]string{assistantLine(2, 1, 0, 1)})
	writeSidecarTranscript(t, home, "sess-1", "adead1", agentSidecar{Model: "opus"},
		[]string{assistantLine(2, 1, 0, 1)})

	path, meta, ok := findTeammateTranscript("sess-1", "alive1")
	if !ok || path != want || meta.Model != "sonnet" {
		t.Fatalf("findTeammateTranscript = %q %+v %v, want %q sonnet true", path, meta, ok, want)
	}
	for _, id := range []string{"", "a*", "missing"} {
		if _, _, ok := findTeammateTranscript("sess-1", id); ok {
			t.Errorf("findTeammateTranscript(%q) found a transcript, want none", id)
		}
	}
}

func TestFindTeammateTranscript_MissingSidecarStillFindsTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := writeSidecarTranscript(t, home, "sess-1", "alive1", agentSidecar{}, []string{assistantLine(2, 1, 0, 1)})
	if err := os.Remove(filepath.Join(filepath.Dir(want), "agent-alive1.meta.json")); err != nil {
		t.Fatal(err)
	}
	path, meta, ok := findTeammateTranscript("sess-1", "alive1")
	if !ok || path != want || meta.Model != "" {
		t.Fatalf("findTeammateTranscript = %q %+v %v, want %q with empty model", path, meta, ok, want)
	}
}

// In-process teammates and Agent-tool subagents are located by agent_id under
// <session>/subagents/; pane teammates and the lead by their own session id at
// the top level; an unclassified backend is never guessed at.
func TestTeammateContextTracker_Update_BackendCoverage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeSidecarTranscript(t, home, "sess-1", "ax1", agentSidecar{Model: "claude-sonnet-5"},
		[]string{assistantLine(2, 10_000, 0, 1)})
	for _, backend := range []string{store.BackendInProcess, store.BackendSubagent} {
		tr := newTeammateContextTracker()
		if r := tr.Update("sess-1", "@x", "ax1", backend, "", 0, false); r.Source != gauge.ContextSourceTranscript || r.Used != 10_002 {
			t.Errorf("backend %q: %+v, want transcript Used 10002", backend, r)
		}
	}
	for _, backend := range []string{store.BackendPane, store.BackendLead, store.BackendUnknown, ""} {
		tr := newTeammateContextTracker()
		if r := tr.Update("sess-1", "@x", "ax1", backend, "", 0, false); r.Source != gauge.ContextSourceUnavailable {
			t.Errorf("backend %q with only a subagents file: Source = %q, want unavailable", backend, r.Source)
		}
	}
	// A subagent sidecar has no taskKind and may have no model at all.
	tr := newTeammateContextTracker()
	if r := tr.Update("sess-1", "@y", "", store.BackendSubagent, "", 0, false); r.Source != gauge.ContextSourceUnavailable {
		t.Errorf("subagent with no agent_id must not be located: %+v", r)
	}
}

func writeTopLevelTranscript(t *testing.T, home, sessionID string, lines []string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func assistantLineModel(model string, in, cr, cc, out int64) string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{
		"role": "assistant", "model": model,
		"usage": map[string]any{"input_tokens": in, "cache_read_input_tokens": cr, "cache_creation_input_tokens": cc, "output_tokens": out}}})
	return string(b)
}

// A pane teammate is its own top-level session: located by its own session id
// (not the lead's), model taken from the transcript since there is no sidecar.
func TestTeammateContextTracker_Update_PaneTeammateTopLevelSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeTopLevelTranscript(t, home, "pane-sess", []string{
		assistantLineModel("claude-sonnet-5", 3, 40_000, 100, 9),
		userLine(),
		assistantLineModel("claude-sonnet-5", 3, 61_000, 0, 9),
	})
	tr := newTeammateContextTracker()
	r := tr.Update("pane-sess", "@pane", "", store.BackendPane, "", 0, false)
	if r.Source != gauge.ContextSourceTranscript || r.Used != 61_003 || r.Window != 1_000_000 {
		t.Fatalf("pane teammate: %+v", r)
	}
	// The lead's session id with the pane teammate's name finds the lead file only if it exists.
	if r := tr.Update("other-sess", "@pane", "", store.BackendPane, "", 0, false); r.Source != gauge.ContextSourceUnavailable {
		t.Errorf("unknown session must not borrow another transcript: %+v", r)
	}
}

func TestTeammateContextTracker_Update_LeadTopLevelSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeTopLevelTranscript(t, home, "lead-sess", []string{assistantLineModel("claude-opus-4-6", 1, 5_000, 0, 1)})
	tr := newTeammateContextTracker()
	if r := tr.Update("lead-sess", "", "", store.BackendLead, "", 0, false); r.Used != 5_001 {
		t.Fatalf("lead: %+v", r)
	}
}

func TestTeammateContextTracker_Evict(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeSidecarTranscript(t, home, "s", "a1", agentSidecar{Model: "sonnet"}, []string{assistantLine(1, 1, 0, 1)})
	tr := newTeammateContextTracker()
	tr.Update("s", "@a", "a1", store.BackendInProcess, "", 0, false)
	tr.Evict(time.Now())
	if len(tr.states) != 1 {
		t.Fatalf("fresh state evicted")
	}
	tr.Evict(time.Now().Add(teammateStateIdleTTL + time.Minute))
	if len(tr.states) != 0 {
		t.Fatalf("idle state kept: %d", len(tr.states))
	}
}

// A respawn under the same name gets a new agent_id: the tracker follows the
// roster to the new transcript and restarts the walk, and keeps the cursor
// while the agent_id is unchanged.
func TestTeammateContextTracker_Update_FollowsRosterAgentID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeSidecarTranscript(t, home, "sess-1", "adead1", agentSidecar{Model: "claude-sonnet-5"},
		[]string{assistantLine(2, 10_000, 0, 1)})
	tr := newTeammateContextTracker()
	if r := tr.Update("sess-1", "@redteam", "adead1", store.BackendInProcess, "", 0, false); r.Used != 10_002 {
		t.Fatalf("first instance Used = %d, want 10002", r.Used)
	}
	st := tr.states["sess-1|@redteam"]
	cur := st.cursorOffset
	if r := tr.Update("sess-1", "@redteam", "adead1", store.BackendInProcess, "", 0, false); r.Used != 10_002 || st.cursorOffset != cur {
		t.Fatalf("same agent_id: Used = %d cursor = %d, want 10002 and %d", r.Used, st.cursorOffset, cur)
	}

	live := writeSidecarTranscript(t, home, "sess-1", "alive1", agentSidecar{Model: "claude-sonnet-5"},
		[]string{assistantLine(2, 50_000, 0, 1)})
	r := tr.Update("sess-1", "@redteam", "alive1", store.BackendInProcess, "", 0, false)
	if r.Used != 50_002 || st.transcriptPath != live {
		t.Fatalf("after respawn Used = %d path = %q, want 50002 %q", r.Used, st.transcriptPath, live)
	}
}
