// Conformance dimension 7: RosterStore CRUD, binding, token lifecycle,
// and cascade revocation. Exercises both backends via the shared run() harness.
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bmjdotnet/teamster/internal/store"
)

func TestRosterCreateAndGet(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-1"
		entry := store.RosterEntry{
			RosterID:     "r-1",
			SessionID:    &sid,
			AgentName:    "@scout",
			Host:         "host-a",
			Runtime:      "claude_code",
			Model:        "opus",
			Relationship: "teammate",
			TeamName:     "ops",
			BusTeam:      "bus-1",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatalf("CreateRosterEntry: %v", err)
		}
		got, err := s.GetRosterEntry(ctx, "r-1")
		if err != nil {
			t.Fatalf("GetRosterEntry: %v", err)
		}
		if got.RosterID != "r-1" || got.AgentName != "@scout" || got.Host != "host-a" {
			t.Fatalf("field mismatch: %+v", got)
		}
		if got.SessionID == nil || *got.SessionID != "sess-1" {
			t.Fatalf("session_id mismatch: %v", got.SessionID)
		}
		if got.Relationship != "teammate" || got.Runtime != "claude_code" {
			t.Fatalf("relationship/runtime mismatch: %+v", got)
		}
	})
}

func TestRosterGetNotFound(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		_, err := s.GetRosterEntry(ctx, "nonexistent")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})
}

func TestRosterUpsertIdempotent(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-u"
		entry := store.RosterEntry{
			RosterID:     "r-u1",
			SessionID:    &sid,
			AgentName:    "@impl",
			Host:         "host-a",
			Runtime:      "claude_code",
			Relationship: "teammate",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		entry.Host = "host-b"
		entry.Model = "sonnet"
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		got, err := s.GetRosterEntry(ctx, "r-u1")
		if err != nil {
			t.Fatal(err)
		}
		if got.Host != "host-b" || got.Model != "sonnet" {
			t.Fatalf("upsert did not update: %+v", got)
		}
	})
}

// TestRosterUpsertBlankTeamNamePreservesExisting guards against GitHub #15:
// auto-registration call sites (dispatchObservability's isNew re-registration
// after SessionTracker eviction, handleSession's Codex /session upsert)
// build a fresh RosterEntry with no team_name carried over, so an upsert
// with a blank team_name must not clobber an already-named team.
func TestRosterUpsertBlankTeamNamePreservesExisting(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-blank-team"
		entry := store.RosterEntry{
			RosterID:     "r-blank-1",
			SessionID:    &sid,
			AgentName:    "",
			Host:         "host-a",
			Runtime:      "claude_code",
			Relationship: "lead",
			TeamName:     "muster-crew",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		// Simulate a re-registration/auto-register upsert that never learned
		// the team name (zero-value RosterEntry with the same identity).
		reregistered := entry
		reregistered.TeamName = ""
		reregistered.Host = "host-b" // other fields still overwrite normally
		if err := s.UpsertRosterEntry(ctx, reregistered); err != nil {
			t.Fatal(err)
		}

		got, err := s.GetRosterEntry(ctx, "r-blank-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.TeamName != "muster-crew" {
			t.Fatalf("blank team_name upsert clobbered existing value: got %q, want %q", got.TeamName, "muster-crew")
		}
		if got.Host != "host-b" {
			t.Fatalf("other fields should still overwrite normally: got host %q, want %q", got.Host, "host-b")
		}

		// A genuine team rename (non-blank incoming value) must still apply.
		renamed := entry
		renamed.TeamName = "new-crew"
		if err := s.UpsertRosterEntry(ctx, renamed); err != nil {
			t.Fatal(err)
		}
		got, err = s.GetRosterEntry(ctx, "r-blank-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.TeamName != "new-crew" {
			t.Fatalf("non-blank team_name upsert should still apply: got %q, want %q", got.TeamName, "new-crew")
		}
	})
}

func TestRosterUpsertBlankIdentityPreservesExisting(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-blank-ident"
		p1, p2 := "P", "P2"
		entry := store.RosterEntry{
			RosterID:     "r-ident-1",
			SessionID:    &sid,
			AgentName:    "@impl",
			Host:         "host-a",
			Runtime:      "codex",
			Relationship: "teammate",
			TeamName:     "T",
			ParentRef:    &p1,
			AgentID:      "A",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		blank := entry
		blank.TeamName, blank.ParentRef, blank.AgentID = "", nil, ""
		if err := s.UpsertRosterEntry(ctx, blank); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRosterEntry(ctx, "r-ident-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.TeamName != "T" || got.ParentRef == nil || *got.ParentRef != "P" {
			t.Fatalf("blank upsert clobbered identity: team=%q parent=%v", got.TeamName, got.ParentRef)
		}
		if name, err := s.ResolveByAgentID(ctx, sid, "A"); err != nil || name != "@impl" {
			t.Fatalf("blank upsert clobbered agent_id: name=%q err=%v", name, err)
		}

		replaced := entry
		replaced.ParentRef = &p2
		if err := s.UpsertRosterEntry(ctx, replaced); err != nil {
			t.Fatal(err)
		}
		got, err = s.GetRosterEntry(ctx, "r-ident-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.ParentRef == nil || *got.ParentRef != "P2" {
			t.Fatalf("non-blank parent_ref should replace: got %v, want P2", got.ParentRef)
		}
	})
}

func TestRosterBindSession(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)

		entry := store.RosterEntry{
			RosterID:     "r-bind",
			AgentName:    "@peer",
			Host:         "host-a",
			Runtime:      "codex",
			Relationship: "peer",
			CreatedAt:    now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		// Verify it's unbound.
		got, err := s.GetRosterEntry(ctx, "r-bind")
		if err != nil {
			t.Fatal(err)
		}
		if got.SessionID != nil {
			t.Fatalf("expected nil session_id, got %v", got.SessionID)
		}
		if got.BoundAt != nil {
			t.Fatalf("expected nil bound_at, got %v", got.BoundAt)
		}

		// Bind.
		if err := s.BindRosterSession(ctx, "r-bind", "sess-peer"); err != nil {
			t.Fatal(err)
		}

		got, err = s.GetRosterEntry(ctx, "r-bind")
		if err != nil {
			t.Fatal(err)
		}
		if got.SessionID == nil || *got.SessionID != "sess-peer" {
			t.Fatalf("bind failed: session_id=%v", got.SessionID)
		}
		if got.BoundAt == nil {
			t.Fatal("bound_at should be set after bind")
		}

		// Idempotent same-value bind.
		if err := s.BindRosterSession(ctx, "r-bind", "sess-peer"); err != nil {
			t.Fatalf("idempotent bind should succeed: %v", err)
		}

		// Conflict on different session_id.
		err = s.BindRosterSession(ctx, "r-bind", "different-session")
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
	})
}

func TestRosterBindNotFound(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		err := s.BindRosterSession(ctx, "nonexistent", "sess")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})
}

func TestRosterResolveID(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-resolve"
		entry := store.RosterEntry{
			RosterID:     "r-resolve",
			SessionID:    &sid,
			AgentName:    "@worker",
			Host:         "host-a",
			Runtime:      "claude_code",
			Relationship: "teammate",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		id, err := s.ResolveRosterID(ctx, "sess-resolve", "@worker")
		if err != nil {
			t.Fatal(err)
		}
		if id != "r-resolve" {
			t.Fatalf("resolve got %q, want r-resolve", id)
		}

		// Not found case.
		_, err = s.ResolveRosterID(ctx, "sess-resolve", "@nobody")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})
}

func TestRosterListWithFilters(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid1, sid2 := "s1", "s2"

		entries := []store.RosterEntry{
			{RosterID: "r-l1", SessionID: &sid1, AgentName: "", Host: "host-a", Runtime: "claude_code", Relationship: "lead", CreatedAt: now, BoundAt: &now},
			{RosterID: "r-l2", SessionID: &sid2, AgentName: "@scout", Host: "host-a", Runtime: "codex", Relationship: "peer", BusTeam: "bus-x", CreatedAt: now.Add(time.Second), BoundAt: &now},
		}
		for _, e := range entries {
			if err := s.CreateRosterEntry(ctx, e); err != nil {
				t.Fatal(err)
			}
		}

		// No filter returns all.
		all, err := s.ListRosterEntries(ctx, store.RosterFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(all) < 2 {
			t.Fatalf("expected >= 2 entries, got %d", len(all))
		}

		// Filter by relationship.
		leads, err := s.ListRosterEntries(ctx, store.RosterFilter{Relationship: "lead"})
		if err != nil {
			t.Fatal(err)
		}
		if len(leads) != 1 || leads[0].RosterID != "r-l1" {
			t.Fatalf("lead filter: got %d entries", len(leads))
		}

		// Filter by bus_team.
		bus, err := s.ListRosterEntries(ctx, store.RosterFilter{BusTeam: "bus-x"})
		if err != nil {
			t.Fatal(err)
		}
		if len(bus) != 1 || bus[0].RosterID != "r-l2" {
			t.Fatalf("bus_team filter: got %d entries", len(bus))
		}

		// Filter by runtime.
		codex, err := s.ListRosterEntries(ctx, store.RosterFilter{Runtime: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		if len(codex) != 1 {
			t.Fatalf("runtime filter: got %d entries", len(codex))
		}

		// Filter by session: every agent_name bound to it, none of another's.
		sid3 := "s1"
		if err := s.CreateRosterEntry(ctx, store.RosterEntry{RosterID: "r-l3", SessionID: &sid3, AgentName: "@sub", Host: "host-a", Runtime: "claude_code", Relationship: "teammate", Backend: store.BackendSubagent, CreatedAt: now.Add(2 * time.Second), BoundAt: &now}); err != nil {
			t.Fatal(err)
		}
		bySession, err := s.ListRosterEntries(ctx, store.RosterFilter{SessionID: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, e := range bySession {
			got[e.RosterID] = true
		}
		if len(bySession) != 2 || !got["r-l1"] || !got["r-l3"] {
			t.Fatalf("session filter s1: got %v", got)
		}
		if none, err := s.ListRosterEntries(ctx, store.RosterFilter{SessionID: "no-such-session"}); err != nil || len(none) != 0 {
			t.Fatalf("session filter, unknown session: %d entries, err %v", len(none), err)
		}
	})
}

func TestTokenCreateAndVerify(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-tok"
		entry := store.RosterEntry{
			RosterID:     "r-tok",
			SessionID:    &sid,
			AgentName:    "@agent",
			Host:         "host-a",
			Runtime:      "claude_code",
			Relationship: "teammate",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		tok := store.AgentToken{
			TokenHash: "abc123def456",
			RosterID:  "r-tok",
			IssuedAt:  now,
		}
		if err := s.CreateToken(ctx, tok); err != nil {
			t.Fatal(err)
		}

		gotTok, gotEntry, err := s.VerifyToken(ctx, "abc123def456")
		if err != nil {
			t.Fatal(err)
		}
		if gotTok.RosterID != "r-tok" {
			t.Fatalf("token roster_id = %q", gotTok.RosterID)
		}
		if gotEntry.RosterID != "r-tok" || gotEntry.AgentName != "@agent" {
			t.Fatalf("entry mismatch: %+v", gotEntry)
		}
		if gotTok.RevokedAt != nil {
			t.Fatal("token should not be revoked")
		}
	})
}

func TestTokenVerifyNotFound(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		_, _, err := s.VerifyToken(ctx, "nonexistent-hash")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})
}

func TestTokenRevoke(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-revoke"
		entry := store.RosterEntry{
			RosterID: "r-rev", SessionID: &sid, AgentName: "@x",
			Host: "h", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now, BoundAt: &now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		tok := store.AgentToken{TokenHash: "revhash", RosterID: "r-rev", IssuedAt: now}
		if err := s.CreateToken(ctx, tok); err != nil {
			t.Fatal(err)
		}

		if err := s.RevokeToken(ctx, "r-rev"); err != nil {
			t.Fatal(err)
		}

		gotTok, _, err := s.VerifyToken(ctx, "revhash")
		if err != nil {
			t.Fatal(err)
		}
		if gotTok.RevokedAt == nil {
			t.Fatal("token should be revoked")
		}

		// Idempotent.
		if err := s.RevokeToken(ctx, "r-rev"); err != nil {
			t.Fatalf("idempotent revoke: %v", err)
		}
	})
}

func TestTokenCascadeRevoke(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid1, sid2, sid3 := "s-lead", "s-peer", "s-nested"
		parentRef := "r-lead"
		grandparentRef := "r-peer"

		// lead -> peer -> nested
		lead := store.RosterEntry{
			RosterID: "r-lead", SessionID: &sid1, AgentName: "",
			Host: "h", Runtime: "claude_code", Relationship: "lead",
			CreatedAt: now, BoundAt: &now,
		}
		peer := store.RosterEntry{
			RosterID: "r-peer", SessionID: &sid2, AgentName: "@peer",
			Host: "h", Runtime: "codex", Relationship: "peer",
			ParentRef: &parentRef, CreatedAt: now, BoundAt: &now,
		}
		nested := store.RosterEntry{
			RosterID: "r-nested", SessionID: &sid3, AgentName: "@nested",
			Host: "h", Runtime: "codex", Relationship: "peer",
			ParentRef: &grandparentRef, CreatedAt: now, BoundAt: &now,
		}

		for _, e := range []store.RosterEntry{lead, peer, nested} {
			if err := s.CreateRosterEntry(ctx, e); err != nil {
				t.Fatal(err)
			}
		}

		for _, tok := range []store.AgentToken{
			{TokenHash: "lead-tok", RosterID: "r-lead", IssuedAt: now},
			{TokenHash: "peer-tok", RosterID: "r-peer", IssuedAt: now},
			{TokenHash: "nested-tok", RosterID: "r-nested", IssuedAt: now},
		} {
			if err := s.CreateToken(ctx, tok); err != nil {
				t.Fatal(err)
			}
		}

		n, err := s.RevokeTokenCascade(ctx, "r-lead")
		if err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Fatalf("cascade revoked %d tokens, want 3", n)
		}

		for _, hash := range []string{"lead-tok", "peer-tok", "nested-tok"} {
			tok, _, err := s.VerifyToken(ctx, hash)
			if err != nil {
				t.Fatal(err)
			}
			if tok.RevokedAt == nil {
				t.Fatalf("token %q should be revoked after cascade", hash)
			}
		}
	})
}

func TestTokenTouchLastUsed(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-touch"
		entry := store.RosterEntry{
			RosterID: "r-touch", SessionID: &sid, AgentName: "@t",
			Host: "h", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now, BoundAt: &now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		tok := store.AgentToken{TokenHash: "touch-hash", RosterID: "r-touch", IssuedAt: now}
		if err := s.CreateToken(ctx, tok); err != nil {
			t.Fatal(err)
		}

		if err := s.TouchTokenLastUsed(ctx, "touch-hash"); err != nil {
			t.Fatal(err)
		}

		gotTok, _, err := s.VerifyToken(ctx, "touch-hash")
		if err != nil {
			t.Fatal(err)
		}
		if gotTok.LastUsedAt == nil {
			t.Fatal("last_used_at should be set after touch")
		}
	})
}

func TestRosterCreateConflict(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)

		entry := store.RosterEntry{
			RosterID: "r-dup", AgentName: "@dup",
			Host: "h", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		// Duplicate roster_id.
		err := s.CreateRosterEntry(ctx, entry)
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected ErrConflict on dup roster_id, got %v", err)
		}
	})
}

// TestRosterUpdatedAtStamped guards the roster-lifecycle heartbeat contract:
// Create/Upsert/Bind must all stamp UpdatedAt themselves, since it's what
// lets a dead session's roster entry age out of the health-listAgents
// fallback and the sweep — see internal/mcp/health.rosterFallbackMaxAge and
// RosterStore.SweepStaleRoster.
func TestRosterUpdatedAtStamped(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-heartbeat"

		before := time.Now().UTC()
		entry := store.RosterEntry{
			RosterID:     "r-heartbeat",
			SessionID:    &sid,
			AgentName:    "@heartbeat",
			Host:         "host-a",
			Runtime:      "claude_code",
			Relationship: "teammate",
			CreatedAt:    now,
			BoundAt:      &now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		after := time.Now().UTC()

		got, err := s.GetRosterEntry(ctx, "r-heartbeat")
		if err != nil {
			t.Fatal(err)
		}
		if got.UpdatedAt.Before(before.Add(-time.Second)) || got.UpdatedAt.After(after.Add(time.Second)) {
			t.Fatalf("CreateRosterEntry did not stamp UpdatedAt near now: got %v, want between %v and %v", got.UpdatedAt, before, after)
		}

		// Upsert must advance it again, even when no other column changes.
		time.Sleep(10 * time.Millisecond)
		beforeUpsert := time.Now().UTC()
		if err := s.UpsertRosterEntry(ctx, got); err != nil {
			t.Fatal(err)
		}
		reGot, err := s.GetRosterEntry(ctx, "r-heartbeat")
		if err != nil {
			t.Fatal(err)
		}
		if !reGot.UpdatedAt.After(got.UpdatedAt) {
			t.Fatalf("UpsertRosterEntry did not advance UpdatedAt: before=%v after=%v", got.UpdatedAt, reGot.UpdatedAt)
		}
		if reGot.UpdatedAt.Before(beforeUpsert.Add(-time.Second)) {
			t.Fatalf("UpsertRosterEntry's UpdatedAt too old: got %v, want >= %v", reGot.UpdatedAt, beforeUpsert)
		}
	})
}

// TestRosterListUpdatedSinceFilter guards the UpdatedSince filter used by
// health.handleListAgents' roster-fallback pass to exclude entries whose
// session has gone dark.
func TestRosterListUpdatedSinceFilter(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sidOld, sidFresh := "s-old", "s-fresh"

		old := store.RosterEntry{
			RosterID: "r-since-old", SessionID: &sidOld, AgentName: "@old",
			Host: "host-a", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now, BoundAt: &now,
		}
		if err := s.CreateRosterEntry(ctx, old); err != nil {
			t.Fatal(err)
		}

		cutoff := time.Now().UTC()
		time.Sleep(10 * time.Millisecond)

		fresh := store.RosterEntry{
			RosterID: "r-since-fresh", SessionID: &sidFresh, AgentName: "@fresh",
			Host: "host-a", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now, BoundAt: &now,
		}
		if err := s.CreateRosterEntry(ctx, fresh); err != nil {
			t.Fatal(err)
		}

		filtered, err := s.ListRosterEntries(ctx, store.RosterFilter{UpdatedSince: &cutoff})
		if err != nil {
			t.Fatal(err)
		}
		var sawOld, sawFresh bool
		for _, e := range filtered {
			if e.RosterID == "r-since-old" {
				sawOld = true
			}
			if e.RosterID == "r-since-fresh" {
				sawFresh = true
			}
		}
		if sawOld {
			t.Fatal("UpdatedSince filter should have excluded the entry created before the cutoff")
		}
		if !sawFresh {
			t.Fatal("UpdatedSince filter should have included the entry created after the cutoff")
		}
	})
}

// TestRosterSweepStale guards RosterStore.SweepStaleRoster, the
// health-collector-driven counterpart to GaugeStore.SweepOffline.
func TestRosterSweepStale(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sidStale, sidLive := "s-stale", "s-live"

		stale := store.RosterEntry{
			RosterID: "r-sweep-stale", SessionID: &sidStale, AgentName: "@stale",
			Host: "host-a", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now, BoundAt: &now,
		}
		live := store.RosterEntry{
			RosterID: "r-sweep-live", SessionID: &sidLive, AgentName: "@live",
			Host: "host-a", Runtime: "claude_code", Relationship: "teammate",
			CreatedAt: now, BoundAt: &now,
		}
		if err := s.CreateRosterEntry(ctx, stale); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRosterEntry(ctx, live); err != nil {
			t.Fatal(err)
		}

		// A cutoff in the future catches both; use a cutoff between the two
		// writes instead so only "stale" (created first) is swept.
		midCutoff := time.Now().UTC()
		time.Sleep(10 * time.Millisecond)
		if err := s.UpsertRosterEntry(ctx, live); err != nil {
			t.Fatal(err) // re-touch "live" so its UpdatedAt lands after midCutoff
		}

		n, err := s.SweepStaleRoster(ctx, midCutoff)
		if err != nil {
			t.Fatal(err)
		}
		if n < 1 {
			t.Fatalf("expected at least 1 row swept, got %d", n)
		}

		_, err = s.GetRosterEntry(ctx, "r-sweep-stale")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected stale entry to be swept, got err=%v", err)
		}
		got, err := s.GetRosterEntry(ctx, "r-sweep-live")
		if err != nil {
			t.Fatalf("live entry should have survived the sweep: %v", err)
		}
		if got.RosterID != "r-sweep-live" {
			t.Fatalf("unexpected surviving entry: %+v", got)
		}
	})
}

func TestRosterUnboundEntry(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)

		// Unbound entry (nil session_id).
		entry := store.RosterEntry{
			RosterID:     "r-unbound",
			AgentName:    "@spawned",
			Host:         "host-a",
			Runtime:      "codex",
			Relationship: "peer",
			CreatedAt:    now,
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}

		got, err := s.GetRosterEntry(ctx, "r-unbound")
		if err != nil {
			t.Fatal(err)
		}
		if got.SessionID != nil {
			t.Fatalf("expected nil session_id, got %v", got.SessionID)
		}
		if got.BoundAt != nil {
			t.Fatalf("expected nil bound_at, got %v", got.BoundAt)
		}

		// Token on unbound entry.
		tok := store.AgentToken{TokenHash: "unbound-tok", RosterID: "r-unbound", IssuedAt: now}
		if err := s.CreateToken(ctx, tok); err != nil {
			t.Fatal(err)
		}

		gotTok, gotEntry, err := s.VerifyToken(ctx, "unbound-tok")
		if err != nil {
			t.Fatal(err)
		}
		if gotTok.RosterID != "r-unbound" {
			t.Fatalf("wrong roster_id: %q", gotTok.RosterID)
		}
		if gotEntry.SessionID != nil {
			t.Fatalf("unbound entry should have nil session_id in verify: %v", gotEntry.SessionID)
		}

		// Bind it.
		if err := s.BindRosterSession(ctx, "r-unbound", "sess-new"); err != nil {
			t.Fatal(err)
		}

		// Verify again — now bound.
		_, gotEntry, err = s.VerifyToken(ctx, "unbound-tok")
		if err != nil {
			t.Fatal(err)
		}
		if gotEntry.SessionID == nil || *gotEntry.SessionID != "sess-new" {
			t.Fatalf("after bind, session_id should be sess-new: %v", gotEntry.SessionID)
		}
	})
}

func TestRosterAgentIDRoundTripsOnRead(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		sid := "sess-agentid-read"
		entry := store.RosterEntry{
			RosterID:     "r-aid-1",
			SessionID:    &sid,
			AgentName:    "@redteam",
			Host:         "host-a",
			Runtime:      "claude_code",
			Relationship: "teammate",
			AgentID:      "aredteam-6d519fb763043287",
			CreatedAt:    now,
		}
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRosterEntry(ctx, "r-aid-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.AgentID != entry.AgentID {
			t.Fatalf("GetRosterEntry AgentID = %q, want %q", got.AgentID, entry.AgentID)
		}
		list, err := s.ListRosterEntries(ctx, store.RosterFilter{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range list {
			if e.RosterID == "r-aid-1" {
				found = true
				if e.AgentID != entry.AgentID {
					t.Fatalf("ListRosterEntries AgentID = %q, want %q", e.AgentID, entry.AgentID)
				}
			}
		}
		if !found {
			t.Fatal("entry missing from ListRosterEntries")
		}
	})
}

func TestRosterClaimAgentIDExactlyOnce(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-claim"
		if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
			RosterID: "r-claim", SessionID: &sid, AgentName: "@old", Host: "h",
			Runtime: "claude_code", Relationship: "teammate", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}); err != nil {
			t.Fatal(err)
		}
		ok, err := s.ClaimRosterAgentID(ctx, "r-claim", "A1")
		if err != nil || !ok {
			t.Fatalf("first claim: ok=%v err=%v", ok, err)
		}
		ok, err = s.ClaimRosterAgentID(ctx, "r-claim", "A2")
		if err != nil || ok {
			t.Fatalf("second claim must lose: ok=%v err=%v", ok, err)
		}
		got, err := s.GetRosterEntry(ctx, "r-claim")
		if err != nil || got.AgentID != "A1" {
			t.Fatalf("agent_id=%q err=%v, want A1", got.AgentID, err)
		}
	})
}

func TestRosterDescriptionRoundTripAndRetention(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-desc"
		entry := store.RosterEntry{
			RosterID: "r-desc", SessionID: &sid, AgentName: "@Explore-5", Host: "h",
			Runtime: "claude_code", Relationship: "subagent", Description: "Scout macOS identity pipeline",
			CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRosterEntry(ctx, "r-desc")
		if err != nil || got.Description != entry.Description {
			t.Fatalf("Get description = %q err=%v, want %q", got.Description, err, entry.Description)
		}
		list, err := s.ListRosterEntries(ctx, store.RosterFilter{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range list {
			if e.RosterID == "r-desc" {
				found = true
				if e.Description != entry.Description {
					t.Fatalf("List description = %q, want %q", e.Description, entry.Description)
				}
			}
		}
		if !found {
			t.Fatal("entry missing from ListRosterEntries")
		}
		entry.Description = ""
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		got, err = s.GetRosterEntry(ctx, "r-desc")
		if err != nil || got.Description != "Scout macOS identity pipeline" {
			t.Fatalf("description after empty upsert = %q err=%v, want preserved", got.Description, err)
		}
	})
}

func TestRosterDescriptionSanitizedAndClamped(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-desc-clamp"
		wide := strings.Repeat("a", 254) + "é" + "日本語" + strings.Repeat("z", 50)
		entry := store.RosterEntry{
			RosterID: "r-clamp", SessionID: &sid, AgentName: "@c", Host: "h", Runtime: "claude_code",
			Relationship: "subagent", Description: "a\nb\x1b[0m\tc " + wide, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}
		check := func(label string) {
			got, err := s.GetRosterEntry(ctx, "r-clamp")
			if err != nil {
				t.Fatal(err)
			}
			if !utf8.ValidString(got.Description) || len([]rune(got.Description)) > 255 || strings.ContainsAny(got.Description, "\n\t\x1b") {
				t.Fatalf("%s: description invalid/oversized: %q", label, got.Description)
			}
		}
		if err := s.CreateRosterEntry(ctx, entry); err != nil {
			t.Fatalf("Create with oversized description: %v", err)
		}
		check("create")
		entry.Description = strings.Repeat("é", 300)
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatalf("Upsert with 300 multibyte runes: %v", err)
		}
		check("upsert")
		if err := s.SetRosterDescription(ctx, "r-clamp", strings.Repeat("日", 400)); err != nil {
			t.Fatalf("SetRosterDescription: %v", err)
		}
		check("set")
	})
}

func TestSetRosterDescriptionOverwritesOnlyDescription(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-set-desc"
		entry := store.RosterEntry{
			RosterID: "r-set", SessionID: &sid, AgentName: "@s", Host: "h", Runtime: "claude_code",
			Relationship: "subagent", TeamName: "tm", Description: "old", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}
		if err := s.UpsertRosterEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		if err := s.SetRosterDescription(ctx, "r-set", "new"); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRosterEntry(ctx, "r-set")
		if err != nil || got.Description != "new" || got.TeamName != "tm" || got.Relationship != "subagent" {
			t.Fatalf("got %+v err=%v", got, err)
		}
		if err := s.SetRosterDescription(ctx, "r-missing", "x"); err == nil {
			t.Fatal("SetRosterDescription on a missing row must error")
		}
	})
}

func TestCreateRosterEntryWritesDescription(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-create-desc"
		if err := s.CreateRosterEntry(ctx, store.RosterEntry{
			RosterID: "r-cd", SessionID: &sid, AgentName: "@cd", Host: "h", Runtime: "claude_code",
			Relationship: "subagent", Description: "created label", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRosterEntry(ctx, "r-cd")
		if err != nil || got.Description != "created label" {
			t.Fatalf("Description = %q err=%v", got.Description, err)
		}
	})
}

// TouchRoster is the heartbeat SweepStaleRoster ages rows by. It must move
// updated_at and nothing else, and tolerate a row that is not registered.
func TestTouchRosterAdvancesOnlyUpdatedAt(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "s-touch"
		created := time.Now().UTC().Truncate(time.Microsecond)
		if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
			RosterID: "r-touch", SessionID: &sid, AgentName: "@t", Host: "h", Runtime: "claude_code",
			Model: "m", Relationship: "teammate", TeamName: "tm", BusTeam: "bus", CreatedAt: created,
		}); err != nil {
			t.Fatal(err)
		}
		before, err := s.GetRosterEntry(ctx, "r-touch")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if err := s.TouchRoster(ctx, sid, "@t"); err != nil {
			t.Fatalf("TouchRoster: %v", err)
		}
		after, err := s.GetRosterEntry(ctx, "r-touch")
		if err != nil {
			t.Fatal(err)
		}
		if !after.UpdatedAt.After(before.UpdatedAt) {
			t.Fatalf("updated_at did not advance: %v -> %v", before.UpdatedAt, after.UpdatedAt)
		}
		if after.RosterID != "r-touch" || after.Host != "h" || after.Model != "m" || after.TeamName != "tm" ||
			after.BusTeam != "bus" || after.Relationship != "teammate" {
			t.Fatalf("TouchRoster changed more than updated_at: %+v", after)
		}
		if err := s.TouchRoster(ctx, "s-nobody", "@x"); err != nil {
			t.Fatalf("TouchRoster on a missing row must not error: %v", err)
		}
	})
}

// A roster row is derived from its session: the sweep never deletes the row of
// a session that is not closed (however old updated_at is), and still deletes
// the rows of closed sessions and of rows with no session — otherwise it is a
// no-op.
func TestRosterSweepSparesOpenSessionsOnly(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		mk := func(id, sid, agent string) {
			sidc := sid
			if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
				RosterID: id, SessionID: &sidc, AgentName: agent, Host: "h", Runtime: "claude_code",
				Relationship: "teammate", CreatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		sess := func(sid, agent string, status store.SessionStatus) {
			if err := s.UpsertSession(ctx, store.Session{
				SessionID: sid, AgentName: agent, Host: "h", Username: "u",
				Status: status, Runtime: "claude_code", FirstSeen: now.Add(-5 * time.Hour), LastSeen: now.Add(-5 * time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
		}
		mk("r-open", "s-open2", "@open")
		mk("r-shut", "s-shut2", "@shut")
		mk("r-orphan", "s-orphan2", "@orphan")
		if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
			RosterID: "r-unbound", AgentName: "@pre", Host: "h", Runtime: "claude_code",
			Relationship: "peer", CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		sess("s-open2", "@open", store.SessionStatusActive) // last_seen long ago, but not closed
		sess("s-shut2", "@shut", store.SessionStatusClosed)

		time.Sleep(20 * time.Millisecond)
		if _, err := s.SweepStaleRoster(ctx, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetRosterEntry(ctx, "r-open"); err != nil {
			t.Errorf("row of an open session was swept: %v", err)
		}
		for _, id := range []string{"r-shut", "r-orphan"} {
			if _, err := s.GetRosterEntry(ctx, id); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("%s should have been swept, got err=%v", id, err)
			}
		}
		if _, err := s.GetRosterEntry(ctx, "r-unbound"); err != nil {
			t.Errorf("unbound pre-provisioned row was swept (no session means not arrived, not gone): %v", err)
		}
	})
}

func TestSetRosterTeamNameOverwritesOnlyTeamName(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-set-team-any"
		if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
			RosterID: "r-stn", SessionID: &sid, AgentName: "@a", Host: "h", Runtime: "claude_code",
			Model: "m", Relationship: "teammate", TeamName: "session-ef421d59", BusTeam: "bus",
			CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetRosterTeamName(ctx, "r-stn", "brainwright"); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRosterEntry(ctx, "r-stn")
		if err != nil || got.TeamName != "brainwright" || got.Host != "h" || got.Model != "m" ||
			got.Relationship != "teammate" || got.BusTeam != "bus" {
			t.Fatalf("got %+v err=%v; want team overwritten, rest untouched", got, err)
		}
		if err := s.SetRosterTeamName(ctx, "r-missing", "x"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing row: err=%v, want ErrNotFound", err)
		}
	})
}

// invariant 5 as a store rule: the harness's implicit "session-<prefix8>" team is
// not a registered team. The single-purpose setters reject it; the bulk writers
// normalise it to blank (so a legitimate metadata write that echoes a legacy
// value is not failed, and a blank never overwrites a real name).
func TestStoreRefusesHarnessAutoTeamName(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "sess-autoteam"
		mk := func(id, agent, team string) {
			sidc := sid
			if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
				RosterID: id, SessionID: &sidc, AgentName: agent, Host: "h", Runtime: "claude_code",
				Relationship: "teammate", TeamName: team, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
			}); err != nil {
				t.Fatal(err)
			}
		}
		team := func(id string) string {
			e, err := s.GetRosterEntry(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return e.TeamName
		}

		// A bulk write carrying the auto name lands blank on a new row...
		mk("r-auto-new", "@a", "session-ef421d59")
		if got := team("r-auto-new"); got != "" {
			t.Errorf("new row via UpsertRosterEntry stored %q, want blank", got)
		}
		// ...and CreateRosterEntry too.
		sidc := sid
		if err := s.CreateRosterEntry(ctx, store.RosterEntry{
			RosterID: "r-auto-create", SessionID: &sidc, AgentName: "@c", Host: "h", Runtime: "claude_code",
			Relationship: "teammate", TeamName: "session-ef421d59", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}); err != nil {
			t.Fatal(err)
		}
		if got := team("r-auto-create"); got != "" {
			t.Errorf("new row via CreateRosterEntry stored %q, want blank", got)
		}
		// ...and never overwrites a real name.
		mk("r-real", "@r", "brainwright")
		mk("r-real", "@r", "session-ef421d59")
		if got := team("r-real"); got != "brainwright" {
			t.Errorf("real name overwritten by auto name: %q", got)
		}
		// The single-purpose setters reject it, and leave the row alone.
		if err := s.SetRosterTeamName(ctx, "r-real", "session-ef421d59"); !errors.Is(err, store.ErrPrecondition) {
			t.Errorf("SetRosterTeamName(auto) err=%v, want ErrPrecondition", err)
		}
		if got := team("r-real"); got != "brainwright" {
			t.Errorf("rejected setter changed the row: %q", got)
		}
		if err := s.SetSessionTeam(ctx, sid, "session-ef421d59"); !errors.Is(err, store.ErrPrecondition) {
			t.Errorf("SetSessionTeam(auto) err=%v, want ErrPrecondition", err)
		}
		// Sessions: bulk write normalises.
		if err := s.UpsertSession(ctx, store.Session{
			SessionID: sid, AgentName: "@sess", Host: "h", Username: "u", Status: store.SessionStatusActive,
			Runtime: "claude_code", TeamName: "session-ef421d59",
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetSession(ctx, store.SessionKey{SessionID: sid, AgentName: "@sess"})
		if err != nil || got.TeamName != "" {
			t.Errorf("session via UpsertSession stored %q err=%v, want blank", got.TeamName, err)
		}
		// A real name still works through every path.
		if err := s.SetRosterTeamName(ctx, "r-real", "other-team"); err != nil || team("r-real") != "other-team" {
			t.Errorf("real name through SetRosterTeamName failed: err=%v got=%q", err, team("r-real"))
		}
		if err := s.SetSessionTeam(ctx, sid, "other-team"); err != nil {
			t.Errorf("real name through SetSessionTeam: %v", err)
		}
	})
}

// The roster's model column only improves: an empty value never clears it and
// a bare alias never replaces a full model id, through either write path.
func TestRosterModelOnlyImproves(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		sid := "s-model"
		upsert := func(model string) {
			t.Helper()
			if err := s.UpsertRosterEntry(ctx, store.RosterEntry{
				RosterID: "r-model", SessionID: &sid, AgentName: "@m", Host: "h", Runtime: "claude_code",
				Model: model, Relationship: "teammate", CreatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
		}
		model := func() string {
			t.Helper()
			e, err := s.GetRosterEntry(ctx, "r-model")
			if err != nil {
				t.Fatal(err)
			}
			return e.Model
		}
		set := func(m string) {
			t.Helper()
			if err := s.SetRosterModel(ctx, sid, "@m", m); err != nil {
				t.Fatalf("SetRosterModel(%q): %v", m, err)
			}
		}

		upsert("")
		set("")
		if got := model(); got != "" {
			t.Fatalf("empty writes: model = %q", got)
		}
		set("opus")
		if got := model(); got != "opus" {
			t.Fatalf("alias onto empty: model = %q, want opus", got)
		}
		set("claude-opus-5-5")
		if got := model(); got != "claude-opus-5-5" {
			t.Fatalf("full id onto alias: model = %q", got)
		}
		set("opus")
		set("")
		upsert("")
		upsert("sonnet")
		if got := model(); got != "claude-opus-5-5" {
			t.Fatalf("alias/empty must not replace a full id: model = %q", got)
		}
		upsert("claude-sonnet-5-5")
		if got := model(); got != "claude-sonnet-5-5" {
			t.Fatalf("full id onto full id (a /model switch): model = %q", got)
		}
		set("claude-opus-5-5")
		if got := model(); got != "claude-opus-5-5" {
			t.Fatalf("SetRosterModel full onto full: model = %q", got)
		}
		if err := s.SetRosterModel(ctx, "s-nobody", "@x", "opus"); err != nil {
			t.Fatalf("SetRosterModel on a missing row must not error: %v", err)
		}
	})
}
