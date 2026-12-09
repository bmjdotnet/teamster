package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

func adoptSeed(t *testing.T, s store.Store, sid, rid, name, agentID string, created time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := s.UpsertSession(ctx, store.Session{SessionID: sid, AgentName: name, Host: "h", Status: store.SessionStatusActive, Runtime: "codex"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
		RosterID: rid, SessionID: &sid, AgentName: name, Host: "h", Runtime: "codex",
		Relationship: "subagent", AgentID: agentID, CreatedAt: created, BoundAt: &created,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAdoptRosterAgentName(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)

		t.Run("renames roster and session, keeps roster_id", func(t *testing.T) {
			adoptSeed(t, s, "s-rename", "r-role", "@lan_builder", "thr-1", now)
			adopted, err := s.AdoptRosterAgentName(ctx, "s-rename", "@lan_builder", "@Pauli", "thr-1")
			if err != nil || !adopted {
				t.Fatalf("adopted=%v err=%v", adopted, err)
			}
			if name, err := s.ResolveByAgentID(ctx, "s-rename", "thr-1"); err != nil || name != "@Pauli" {
				t.Fatalf("ResolveByAgentID = %q, %v", name, err)
			}
			if rid, err := s.ResolveRosterID(ctx, "s-rename", "@Pauli"); err != nil || rid != "r-role" {
				t.Fatalf("roster_id after rename = %q, %v", rid, err)
			}
			if _, err := s.ResolveRosterID(ctx, "s-rename", "@lan_builder"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("old roster name still resolves: %v", err)
			}
			if _, err := s.GetSession(ctx, store.SessionKey{SessionID: "s-rename", AgentName: "@Pauli"}); err != nil {
				t.Fatalf("renamed session row missing: %v", err)
			}
			if _, err := s.GetSession(ctx, store.SessionKey{SessionID: "s-rename", AgentName: "@lan_builder"}); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("old session row still present: %v", err)
			}
		})

		t.Run("existing nickname row: role row is released and deleted", func(t *testing.T) {
			adoptSeed(t, s, "s-both", "r-role2", "@lan_test", "thr-2", now)
			adoptSeed(t, s, "s-both", "r-nick2", "@McClintock", "thr-2", now.Add(time.Second))
			adopted, err := s.AdoptRosterAgentName(ctx, "s-both", "@lan_test", "@McClintock", "thr-2")
			if err != nil || adopted {
				t.Fatalf("adopted=%v err=%v, want false/nil", adopted, err)
			}
			if name, err := s.ResolveByAgentID(ctx, "s-both", "thr-2"); err != nil || name != "@McClintock" {
				t.Fatalf("ResolveByAgentID = %q, %v", name, err)
			}
			if _, err := s.ResolveRosterID(ctx, "s-both", "@lan_test"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("ledger-free released role row must be deleted: %v", err)
			}
			if _, err := s.GetSession(ctx, store.SessionKey{SessionID: "s-both", AgentName: "@lan_test"}); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("released role sessions row must be deleted: %v", err)
			}
		})

		t.Run("another agent_id's row is never touched", func(t *testing.T) {
			adoptSeed(t, s, "s-other", "r-other", "@lan_specialist", "thr-A", now)
			_, err := s.AdoptRosterAgentName(ctx, "s-other", "@lan_specialist", "@Bohr", "thr-B")
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
			if name, err := s.ResolveByAgentID(ctx, "s-other", "thr-A"); err != nil || name != "@lan_specialist" {
				t.Fatalf("row was disturbed: %q, %v", name, err)
			}
		})

		t.Run("missing row and bad args", func(t *testing.T) {
			if _, err := s.AdoptRosterAgentName(ctx, "s-none", "@x", "@y", "thr-9"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
			if _, err := s.AdoptRosterAgentName(ctx, "s", "@x", "@x", "thr"); err == nil {
				t.Fatal("same names must be rejected")
			}
		})
	})
}
