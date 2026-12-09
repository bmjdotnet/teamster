package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/store"
)

func TestChooseToolCounts_FreshData_Wins(t *testing.T) {
	fresh := map[string]int64{"Read": 10, "Bash": 5}
	countsJSON, total := chooseToolCounts(gauge.GaugeRow{}, false, fresh, true)
	if total != 15 {
		t.Fatalf("total = %d, want 15", total)
	}
	if countsJSON == nil {
		t.Fatal("countsJSON should not be nil")
	}
	var decoded map[string]int64
	if err := json.Unmarshal([]byte(*countsJSON), &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded["Read"] != 10 || decoded["Bash"] != 5 {
		t.Fatalf("decoded = %+v, want Read=10 Bash=5", decoded)
	}
}

func TestChooseToolCounts_NoFresh_PreservesExisting(t *testing.T) {
	prior := `{"Read":100,"Edit":20}`
	existing := gauge.GaugeRow{ToolCallCountsJSON: &prior, ToolCallsTotal: 120}

	// Prometheus down for this tick (hasFresh=false) — must not zero out a
	// previously-recorded value.
	countsJSON, total := chooseToolCounts(existing, true, nil, false)
	if total != 120 {
		t.Fatalf("total = %d, want 120 (preserved from existing row)", total)
	}
	if countsJSON == nil || *countsJSON != prior {
		t.Fatalf("countsJSON = %v, want preserved %q", countsJSON, prior)
	}
}

func TestChooseToolCounts_NoFreshNoExisting_ZeroValue(t *testing.T) {
	countsJSON, total := chooseToolCounts(gauge.GaugeRow{}, false, nil, false)
	if total != 0 {
		t.Fatalf("total = %d, want 0", total)
	}
	if countsJSON != nil {
		t.Fatalf("countsJSON = %v, want nil (nothing to preserve, nothing fresh)", countsJSON)
	}
}

func TestChooseToolCounts_AgentMissingFromFreshTick_PreservesExisting(t *testing.T) {
	// Simulates: Prometheus query succeeded this tick, but this specific
	// agent had no series in the result (hasFresh=false for this agent even
	// though prom itself is up) — must still preserve, not zero.
	prior := `{"Bash":7}`
	existing := gauge.GaugeRow{ToolCallCountsJSON: &prior, ToolCallsTotal: 7}
	countsJSON, total := chooseToolCounts(existing, true, map[string]int64{}, false)
	if total != 7 {
		t.Fatalf("total = %d, want 7 (preserved)", total)
	}
	if countsJSON == nil || *countsJSON != prior {
		t.Fatalf("countsJSON = %v, want preserved %q", countsJSON, prior)
	}
}

// toolUseLine is an assistant row carrying one tool_use block, as Claude Code
// streams them: one content block per row.
func toolUseLine(msgID, toolID, name string) string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{
		"id": msgID, "role": "assistant", "model": "claude-sonnet-5",
		"content": []any{map[string]any{"type": "tool_use", "id": toolID, "name": name, "input": map[string]any{"x": strings.Repeat("a", 50)}}},
		"usage":   map[string]any{"input_tokens": 1, "output_tokens": 1}}})
	return string(b)
}

func textLine() string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "hi"}}, "usage": map[string]any{"input_tokens": 1}}})
	return string(b)
}

func TestToolCounts_FromTranscript_DedupedByToolUseID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeSidecarTranscript(t, home, "sess-tc", "atc1", agentSidecar{Model: "sonnet"}, []string{
		toolUseLine("m1", "tu1", "Bash"),
		toolUseLine("m1", "tu2", "Read"),
		toolUseLine("m1", "tu2", "Read"), // the same block re-emitted: one call
		textLine(),
		userLine(),
		toolUseLine("m2", "tu3", "Bash"),
		toolUseLine("m3", "tu4", "mcp__wms__wms_claimWorkUnit"),
	})
	tr := newTeammateContextTracker()
	tr.Update("sess-tc", "@tc", "atc1", store.BackendInProcess, "", 0, false)
	got, ok := tr.ToolCounts("sess-tc", "@tc")
	want := map[string]int64{"Bash": 2, "Read": 1, "mcp__wms__wms_claimWorkUnit": 1}
	if !ok || len(got) != len(want) || got["Bash"] != 2 || got["Read"] != 1 || got["mcp__wms__wms_claimWorkUnit"] != 1 {
		t.Fatalf("counts = %v ok=%v, want %v", got, ok, want)
	}
	// Incremental: more calls arrive, the cursor does not recount.
	path := filepath.Join(home, ".claude", "projects", "proj", "sess-tc", "subagents", "agent-atc1.jsonl")
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(toolUseLine("m4", "tu5", "Bash") + "\n")
	f.Close()
	tr.Update("sess-tc", "@tc", "atc1", store.BackendInProcess, "", 0, false)
	if got, _ := tr.ToolCounts("sess-tc", "@tc"); got["Bash"] != 3 || got["Read"] != 1 {
		t.Errorf("incremental counts = %v", got)
	}
	// A collector restart (fresh tracker) rebuilds exactly the same counts.
	tr2 := newTeammateContextTracker()
	tr2.Update("sess-tc", "@tc", "atc1", store.BackendInProcess, "", 0, false)
	if got, _ := tr2.ToolCounts("sess-tc", "@tc"); got["Bash"] != 3 || got["Read"] != 1 || got["mcp__wms__wms_claimWorkUnit"] != 1 {
		t.Errorf("counts after restart = %v", got)
	}
	// The returned map is a copy.
	got["Bash"] = 999
	if again, _ := tr2.ToolCounts("sess-tc", "@tc"); again["Bash"] == 999 {
		t.Errorf("ToolCounts leaked internal state")
	}
}

// Counts are per (session, agent): two leads on one host and a same-named
// teammate in two sessions never merge.
func TestToolCounts_IndependentPerSessionAndAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeTopLevelTranscript(t, home, "lead-A", []string{toolUseLine("a1", "x1", "Bash"), toolUseLine("a2", "x2", "Bash")})
	writeTopLevelTranscript(t, home, "lead-B", []string{toolUseLine("b1", "y1", "Read")})
	writeSidecarTranscript(t, home, "lead-A", "agp1", agentSidecar{}, []string{toolUseLine("g1", "z1", "Grep")})
	writeSidecarTranscript(t, home, "lead-B", "agp2", agentSidecar{}, []string{toolUseLine("g2", "z2", "Edit"), toolUseLine("g3", "z3", "Edit")})
	tr := newTeammateContextTracker()
	tr.Update("lead-A", "", "", store.BackendLead, "", 0, false)
	tr.Update("lead-B", "", "", store.BackendLead, "", 0, false)
	tr.Update("lead-A", "@general-purpose", "agp1", store.BackendSubagent, "", 0, false)
	tr.Update("lead-B", "@general-purpose", "agp2", store.BackendSubagent, "", 0, false)
	check := func(sess, name string, want map[string]int64) {
		t.Helper()
		got, ok := tr.ToolCounts(sess, name)
		if !ok || len(got) != len(want) {
			t.Fatalf("%s|%s: %v ok=%v, want %v", sess, name, got, ok, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%s|%s: %v, want %v", sess, name, got, want)
			}
		}
	}
	check("lead-A", "", map[string]int64{"Bash": 2})
	check("lead-B", "", map[string]int64{"Read": 1})
	check("lead-A", "@general-purpose", map[string]int64{"Grep": 1})
	check("lead-B", "@general-purpose", map[string]int64{"Edit": 2})
}

func TestToolCounts_NoTranscriptHasNone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tr := newTeammateContextTracker()
	tr.Update("remote-sess", "", "", store.BackendLead, "", 0, false)
	if _, ok := tr.ToolCounts("remote-sess", ""); ok {
		t.Errorf("counts reported for an agent with no local transcript")
	}
	if _, ok := tr.ToolCounts("never-seen", "@x"); ok {
		t.Errorf("counts for an unknown agent")
	}
}

func TestChooseToolCountsScoped(t *testing.T) {
	prom := map[string]int64{"Read": 40}
	local := map[string]int64{"Read": 3}
	// Local transcript counts win, scope agent, even over fresh Prometheus data.
	js, total, scope := chooseToolCountsScoped(gauge.GaugeRow{}, false, prom, true, local, true)
	if scope != gauge.ToolCountsScopeAgent || total != 3 || js == nil || !strings.Contains(*js, `"Read":3`) {
		t.Errorf("local: %v %d %q", js, total, scope)
	}
	// An agent with a transcript but no calls yet is still "agent" with zero.
	js, total, scope = chooseToolCountsScoped(gauge.GaugeRow{}, false, prom, true, map[string]int64{}, true)
	if scope != gauge.ToolCountsScopeAgent || total != 0 || js == nil || *js != "{}" {
		t.Errorf("empty local: %v %d %q", js, total, scope)
	}
	// No transcript: Prometheus aggregate, scope host.
	js, total, scope = chooseToolCountsScoped(gauge.GaugeRow{}, false, prom, true, nil, false)
	if scope != gauge.ToolCountsScopeHost || total != 40 || js == nil {
		t.Errorf("fallback: %v %d %q", js, total, scope)
	}
	// Nothing fresh: existing counts carried with their scope; legacy rows
	// (scope "") held Prometheus counts, so they read as host.
	prior := `{"Bash":7}`
	existing := gauge.GaugeRow{ToolCallCountsJSON: &prior, ToolCallsTotal: 7, ToolCountsScope: gauge.ToolCountsScopeAgent}
	if js, total, scope = chooseToolCountsScoped(existing, true, nil, false, nil, false); *js != prior || total != 7 || scope != gauge.ToolCountsScopeAgent {
		t.Errorf("carry agent: %v %d %q", js, total, scope)
	}
	existing.ToolCountsScope = ""
	if _, _, scope = chooseToolCountsScoped(existing, true, nil, false, nil, false); scope != gauge.ToolCountsScopeHost {
		t.Errorf("legacy row scope = %q, want host", scope)
	}
	if js, _, scope = chooseToolCountsScoped(gauge.GaugeRow{}, false, nil, false, nil, false); js != nil || scope != gauge.ToolCountsScopeHost {
		t.Errorf("nothing: %v %q (the collector never writes an empty scope)", js, scope)
	}
}

// End to end through collectTick: two leads on one host do not merge even though
// Prometheus would have given them one (host, "") bucket.
func TestCollectTick_ToolCountsPerSessionNotHostBucket(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	st, gs := newCollectTickHarness(t)
	for _, sess := range []string{"tc-lead-1", "tc-lead-2"} {
		insertSession(t, st, sess, "")
		insertLedgerRowWithTotalInput(t, st, sess, "", "m-"+sess, "claude-opus-4-6", 10, 5, 100, time.Now().UTC().Add(-time.Hour))
	}
	writeTopLevelTranscript(t, home, "tc-lead-1", []string{toolUseLine("a1", "u1", "Bash"), toolUseLine("a2", "u2", "Bash"), toolUseLine("a3", "u3", "Read")})
	writeTopLevelTranscript(t, home, "tc-lead-2", []string{toolUseLine("b1", "v1", "Grep")})
	runOneTick(t, st, gs)
	r1, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "test-host", SessionID: "tc-lead-1"})
	r2, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "test-host", SessionID: "tc-lead-2"})
	if r1.ToolCallsTotal != 3 || r2.ToolCallsTotal != 1 || r1.ToolCountsScope != gauge.ToolCountsScopeAgent || r2.ToolCountsScope != gauge.ToolCountsScopeAgent {
		t.Fatalf("lead1 total=%d scope=%q, lead2 total=%d scope=%q", r1.ToolCallsTotal, r1.ToolCountsScope, r2.ToolCallsTotal, r2.ToolCountsScope)
	}
	if r1.ToolCallCountsJSON == nil || !strings.Contains(*r1.ToolCallCountsJSON, `"Bash":2`) {
		t.Errorf("lead1 counts = %v", r1.ToolCallCountsJSON)
	}
}
