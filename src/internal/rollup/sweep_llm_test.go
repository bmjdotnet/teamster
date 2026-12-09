package rollup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store/mysql"
	"github.com/bmjdotnet/teamster/internal/store/storetest"
	"github.com/bmjdotnet/teamster/internal/transcript"
)

func TestWriteTempMappings_RoundTrips(t *testing.T) {
	mappings := []SynthesisMapping{
		{SessionID: "s1", EntityType: "outcome", EntityID: "out-x", Confidence: "high", EvidenceExcerpt: "test"},
		{SessionID: "s2", EntityType: "outcome", EntityID: "out-y", Confidence: "medium", EvidenceExcerpt: "test2"},
	}

	path, err := writeTempMappings(mappings)
	if err != nil {
		t.Fatalf("writeTempMappings: %v", err)
	}
	defer os.Remove(path) //nolint:errcheck

	loaded, err := LoadMappings(path)
	if err != nil {
		t.Fatalf("LoadMappings: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded %d mappings, want 2", len(loaded))
	}
	if loaded[0].SessionID != "s1" || loaded[0].EntityID != "out-x" {
		t.Fatalf("loaded[0] = %+v, want s1/out-x", loaded[0])
	}
	if loaded[1].SessionID != "s2" || loaded[1].EntityID != "out-y" {
		t.Fatalf("loaded[1] = %+v, want s2/out-y", loaded[1])
	}
}

func TestWriteTempMappings_EmptySlice(t *testing.T) {
	path, err := writeTempMappings(nil)
	if err != nil {
		t.Fatalf("writeTempMappings nil: %v", err)
	}
	defer os.Remove(path) //nolint:errcheck

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var loaded []SynthesisMapping
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if loaded != nil {
		t.Fatalf("expected nil slice from null JSON, got %v", loaded)
	}
}

func TestSweepOutcomeID_IsStable(t *testing.T) {
	if mysql.SweepOutcomeID != "out-sweep" {
		t.Fatalf("mysql.SweepOutcomeID = %q, want out-sweep", mysql.SweepOutcomeID)
	}
}

func TestMaxLLMSessions_Bounded(t *testing.T) {
	if maxLLMSessions < 1 || maxLLMSessions > 50 {
		t.Fatalf("maxLLMSessions = %d, want 1-50", maxLLMSessions)
	}
}

// A dry run must not exec claude. The stub on PATH records every invocation;
// the orphan session is real (listed via a no-focus timeline) so the live path
// would have reached it.
func TestSweepLLM_DryRunMakesNoClaudeCallsAndWritesNothing(t *testing.T) {
	db := rollupTestStore(t)
	ctx := context.Background()
	seedLedgerHostUser(t, db, ctx, "llm-m1", "s-llm-orphan", "", "testhost", "", time.Now().Add(-time.Hour), 1.0, 1000)
	r := newTestRunner(db)
	if err := r.Run(ctx, false); err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "claude-called")
	stub := "#!/bin/sh\necho called >> " + marker + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	projects := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projects, "p"), 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","timestamp":"` + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339) + `","message":{"content":"fix the thing"}}` + "\n"
	if err := os.WriteFile(filepath.Join(projects, "p", "s-llm-orphan.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	noFocus := FocusTimelineSource(func(string, string) (*transcript.FocusTimeline, error) {
		return &transcript.FocusTimeline{}, nil
	})
	var before, after int
	storetest.QueryRow(t, ctx, db, `SELECT COUNT(*) FROM outcomes`, nil, &before)

	stats, err := r.SweepLLM(ctx, RecoverOptions{Source: noFocus, ProjectsDir: projects, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Skipped != 1 {
		t.Fatalf("Skipped=%d, want 1: the orphan was not seen, so the test proves nothing", stats.Skipped)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("dry-run SweepLLM executed claude")
	}
	storetest.QueryRow(t, ctx, db, `SELECT COUNT(*) FROM outcomes`, nil, &after)
	if before != after {
		t.Fatalf("dry-run SweepLLM created %d outcomes (sweep outcome included)", after-before)
	}

	// Control: the stub really is reachable, so a live run would have called it.
	if _, err := r.SweepLLM(ctx, RecoverOptions{Source: noFocus, ProjectsDir: projects}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the live run never reached claude, so the dry-run assertion above is vacuous: %v", err)
	}
}
