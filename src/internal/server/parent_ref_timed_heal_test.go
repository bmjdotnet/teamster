package server

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// stopHealsOnCleanup gives a hand-built test server the sweepStop channel
// that New makes and Close closes, closed when the test ends. Without it the
// channel is nil, so timed heals started by the test can never be stopped:
// they run the production schedule (minutes) into later tests.
func stopHealsOnCleanup(t *testing.T, s *Server) *Server {
	t.Helper()
	if s.sweepStop == nil {
		s.sweepStop = make(chan struct{})
		t.Cleanup(func() { close(s.sweepStop) })
	}
	return s
}

func fastTimedHeal(t *testing.T) {
	t.Helper()
	old := selfHealTimedDelays
	selfHealTimedDelays = []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 120 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond}
	t.Cleanup(func() { selfHealTimedDelays = old })
}

// A short-lived in-process teammate registers before its sidecar exists, then
// produces no further event (it idles). Only the timed re-read can heal it.
func TestTimedHeal_LateSidecarHealsIdleTeammate(t *testing.T) {
	fastTimedHeal(t)
	s := newModelCaptureTestServer(t)
	leadID := registerLead(t, s, "L")
	child := filepath.Join(t.TempDir(), "L")
	spawnInProcessTeammate(s, "L", "store")

	s.dispatchObservability(hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "store", AgentID: "astore",
		TranscriptPath: child + ".jsonl",
	}, map[string]interface{}{})
	e := waitForRosterEntry(t, s.obsStore, "L", "@store")
	if e.ParentRef != nil {
		t.Fatalf("precondition: ParentRef = %q before the sidecar exists", *e.ParentRef)
	}

	time.Sleep(80 * time.Millisecond)
	writeSidecar(t, child, "astore", inProcessTeammateSidecar())

	got := waitParentRef(t, s, e.RosterID)
	if got.ParentRef == nil || *got.ParentRef != leadID {
		t.Fatalf("ParentRef = %v, want lead %q healed by the timed re-read with no further events", got.ParentRef, leadID)
	}
	s.regMu.Lock()
	inst := s.instanceRegistry["L|astore"]
	s.regMu.Unlock()
	if !inst.parentKnown {
		t.Fatal("instance must be marked parentKnown after the heal")
	}
}

// Timed passes are not charged to the event-driven budget, whether the sidecar
// is missing or not.
func TestTimedHeal_MissingSidecarDoesNotConsumeBudget(t *testing.T) {
	fastTimedHeal(t)
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	child := filepath.Join(t.TempDir(), "L")
	spawnInProcessTeammate(s, "L", "store")
	s.dispatchObservability(hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "store", AgentID: "astore",
		TranscriptPath: child + ".jsonl",
	}, map[string]interface{}{})
	waitForRosterEntry(t, s.obsStore, "L", "@store")

	time.Sleep(700 * time.Millisecond) // the whole fast schedule runs against a missing sidecar
	if n := healAttempts(s, "L|astore"); n != 0 {
		t.Fatalf("healAttempts = %d after timed passes, want 0", n)
	}
}

// An existing parent_ref is never overwritten by a timed pass, and the loop
// stops once the parent and description are known.
func TestTimedHeal_NeverOverwritesExistingParentRef(t *testing.T) {
	fastTimedHeal(t)
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	child := filepath.Join(t.TempDir(), "L")
	writeSidecar(t, child, "astore", inProcessTeammateSidecar())
	spawnInProcessTeammate(s, "L", "store")
	s.dispatchObservability(hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "store", AgentID: "astore",
		TranscriptPath: child + ".jsonl",
	}, map[string]interface{}{})
	e := waitForRosterEntry(t, s.obsStore, "L", "@store")
	if e.ParentRef == nil {
		t.Fatal("precondition: sidecar was readable at registration, ParentRef must be set")
	}
	want := *e.ParentRef

	// Force the loop to look again with a sidecar naming a different parent.
	s.regMu.Lock()
	inst := s.instanceRegistry["L|astore"]
	inst.parentKnown, inst.descKnown = false, false
	s.instanceRegistry["L|astore"] = inst
	s.regMu.Unlock()
	writeSidecar(t, child, "astore", subagentMeta{ParentAgentID: "aother", SpawnDepth: 1, TaskKind: taskKindInProcessTeammate})
	go s.healTimed(hook.HookEvent{SessionID: "L", AgentID: "astore", TranscriptPath: child + ".jsonl"}, "L|astore", selfHealTimedDelays)

	time.Sleep(700 * time.Millisecond)
	got, _ := s.obsStore.GetRosterEntry(context.Background(), e.RosterID)
	if got.ParentRef == nil || *got.ParentRef != want {
		t.Fatalf("ParentRef = %v, want unchanged %q", got.ParentRef, want)
	}
}

// The heal writes through upsertRoster, which flushes the lineage cache.
func TestTimedHeal_FlushesLineageCache(t *testing.T) {
	fastTimedHeal(t)
	s := newModelCaptureTestServer(t)
	leadID := registerLead(t, s, "L")
	child := filepath.Join(t.TempDir(), "L")
	spawnInProcessTeammate(s, "L", "store")
	s.dispatchObservability(hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "store", AgentID: "astore",
		TranscriptPath: child + ".jsonl",
	}, map[string]interface{}{})
	e := waitForRosterEntry(t, s.obsStore, "L", "@store")

	s.lineage.put("L|@store", lineageInfo{})
	writeSidecar(t, child, "astore", inProcessTeammateSidecar())
	got := waitParentRef(t, s, e.RosterID)
	if got.ParentRef == nil || *got.ParentRef != leadID {
		t.Fatalf("ParentRef = %v, want lead", got.ParentRef)
	}
	s.lineage.mu.Lock()
	n := len(s.lineage.m)
	s.lineage.mu.Unlock()
	if n != 0 {
		t.Fatalf("lineage cache holds %d entries after the heal write, want it flushed", n)
	}
}

// A missing sidecar is the expected state at registration: no WARN. Another
// read failure (bad JSON) still warns.
func TestReadSidecarForEvent_MissingIsNotAWarning(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{&buf, &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	child := filepath.Join(t.TempDir(), "L")
	ev := hook.HookEvent{SessionID: "L", AgentID: "ax", TranscriptPath: child + ".jsonl"}
	if readSidecarForEvent(ev) != nil {
		t.Fatal("missing sidecar must read as nil")
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if strings.Contains(out, "level=WARN") {
		t.Fatalf("missing sidecar logged a WARN: %s", out)
	}

	writeRawSidecar(t, child, "ax", "{not json")
	if readSidecarForEvent(ev) != nil {
		t.Fatal("corrupt sidecar must read as nil")
	}
	mu.Lock()
	out = buf.String()
	mu.Unlock()
	if !strings.Contains(out, "level=WARN") {
		t.Fatalf("corrupt sidecar must still WARN: %s", out)
	}
}

func writeRawSidecar(t *testing.T, dir, agentID, body string) {
	t.Helper()
	sub := filepath.Join(dir, "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "agent-"+agentID+".meta.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

type lockedWriter struct {
	b  *bytes.Buffer
	mu *sync.Mutex
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
