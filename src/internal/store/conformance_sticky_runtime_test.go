package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

// A session never legitimately moves from codex to claude_code, so the upserts
// treat codex as sticky: an event from an older Codex hook client that carries
// no runtime marker (so it defaults to claude_code) cannot flip the row back.
// Every other transition is unchanged.
func TestConformanceStickyCodexRuntime(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sticky-" + t.Name()

		sessRuntime := func() string {
			sess, err := s.GetSession(ctx, store.SessionKey{SessionID: sid})
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			return sess.Runtime
		}
		rosterRuntime := func() string {
			entries, err := s.ListRosterEntries(ctx, store.RosterFilter{SessionID: sid})
			if err != nil || len(entries) != 1 {
				t.Fatalf("ListRosterEntries: %v (%d)", err, len(entries))
			}
			return entries[0].Runtime
		}
		now := time.Now().UTC()
		upsert := func(rt, rid string) {
			t.Helper()
			if err := s.UpsertSession(ctx, store.Session{SessionID: sid, Host: "h", Runtime: rt}); err != nil {
				t.Fatalf("UpsertSession(%q): %v", rt, err)
			}
			if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
				RosterID: rid, SessionID: &sid, Host: "h", Runtime: rt, Relationship: "lead",
				CreatedAt: now, BoundAt: &now,
			}); err != nil {
				t.Fatalf("UpsertRosterEntry(%q): %v", rt, err)
			}
		}

		upsert("claude_code", "r1")
		if sessRuntime() != "claude_code" || rosterRuntime() != "claude_code" {
			t.Fatalf("initial claude_code not stored: %s / %s", sessRuntime(), rosterRuntime())
		}
		upsert("codex", "r2")
		if sessRuntime() != "codex" || rosterRuntime() != "codex" {
			t.Fatalf("claude_code -> codex must still apply: %s / %s", sessRuntime(), rosterRuntime())
		}
		upsert("claude_code", "r3")
		if sessRuntime() != "codex" || rosterRuntime() != "codex" {
			t.Fatalf("codex was overwritten by an unmarked claude_code upsert: %s / %s", sessRuntime(), rosterRuntime())
		}
		upsert("", "r4")
		if sessRuntime() != "codex" {
			t.Fatalf("codex overwritten by the empty-runtime default: %s", sessRuntime())
		}
		upsert("codex", "r5")
		if sessRuntime() != "codex" || rosterRuntime() != "codex" {
			t.Fatalf("codex -> codex: %s / %s", sessRuntime(), rosterRuntime())
		}
	})
}

// A hook-path upsert builds a Session without cwd/originator/cli_version; it
// must keep what POST /session stored, while a non-empty value still updates.
func TestConformanceUpsertSessionKeepsCodexMetadata(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		key := store.SessionKey{SessionID: "meta-" + t.Name()}
		get := func() store.Session {
			sess, err := s.GetSession(ctx, key)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			return sess
		}
		if err := s.UpsertSession(ctx, store.Session{SessionID: key.SessionID, Host: "h", Runtime: "codex",
			Cwd: `C:\Users\bj`, Originator: "codex-tui", CliVersion: "0.174.0"}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertSession(ctx, store.Session{SessionID: key.SessionID, Host: "h", Runtime: "codex"}); err != nil {
			t.Fatal(err)
		}
		if got := get(); got.Cwd != `C:\Users\bj` || got.Originator != "codex-tui" || got.CliVersion != "0.174.0" {
			t.Fatalf("blank upsert wiped metadata: %+v", got)
		}
		if err := s.UpsertSession(ctx, store.Session{SessionID: key.SessionID, Host: "h", Runtime: "codex",
			Cwd: "/new", Originator: "codex-exec", CliVersion: "0.175.0"}); err != nil {
			t.Fatal(err)
		}
		if got := get(); got.Cwd != "/new" || got.CliVersion != "0.175.0" || got.Originator != "codex-exec" {
			t.Fatalf("non-empty upsert did not update / kept wrong values: %+v", got)
		}
	})
}
