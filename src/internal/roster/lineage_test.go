package roster

import (
	"context"
	"fmt"
	"testing"

	"github.com/bmjdotnet/teamster/internal/lineage"
	"github.com/bmjdotnet/teamster/internal/store"
)

type fakeReader map[string]store.RosterEntry

func (f fakeReader) GetRosterEntry(_ context.Context, id string) (store.RosterEntry, error) {
	e, ok := f[id]
	if !ok {
		return store.RosterEntry{}, store.NotFound("GetRosterEntry", "roster", id)
	}
	return e, nil
}

func entry(id, session string, parent string) store.RosterEntry {
	e := store.RosterEntry{RosterID: id, SessionID: &session}
	if parent != "" {
		e.ParentRef = &parent
	}
	return e
}

func TestLineageRoot(t *testing.T) {
	ctx := context.Background()

	t.Run("no parent returns self", func(t *testing.T) {
		lead := entry("L", "sess-lead", "")
		if got := LineageRoot(ctx, fakeReader{"L": lead}, lead); got.RosterID != "L" {
			t.Fatalf("root = %q, want L", got.RosterID)
		}
	})

	t.Run("teammate in its own session resolves to the lead's session", func(t *testing.T) {
		lead := entry("L", "sess-lead", "")
		mate := entry("T", "sess-mate", "L")
		got := LineageRoot(ctx, fakeReader{"L": lead, "T": mate}, mate)
		if got.RosterID != "L" || *got.SessionID != "sess-lead" {
			t.Fatalf("root = %q/%q, want L/sess-lead", got.RosterID, *got.SessionID)
		}
	})

	t.Run("multi-hop chain reaches the top", func(t *testing.T) {
		rows := fakeReader{
			"L": entry("L", "s0", ""),
			"A": entry("A", "s1", "L"),
			"B": entry("B", "s2", "A"),
		}
		if got := LineageRoot(ctx, rows, rows["B"]); got.RosterID != "L" {
			t.Fatalf("root = %q, want L", got.RosterID)
		}
	})

	t.Run("broken chain stops at last resolvable ancestor", func(t *testing.T) {
		rows := fakeReader{
			"A": entry("A", "s1", "GONE"),
			"B": entry("B", "s2", "A"),
		}
		if got := LineageRoot(ctx, rows, rows["B"]); got.RosterID != "A" {
			t.Fatalf("root = %q, want A (last resolvable)", got.RosterID)
		}
	})

	t.Run("cycle returns the starting row", func(t *testing.T) {
		rows := fakeReader{
			"A": entry("A", "s1", "B"),
			"B": entry("B", "s2", "A"),
		}
		if got := LineageRoot(ctx, rows, rows["A"]); got.RosterID != "A" {
			t.Fatalf("root = %q, want A (cycle falls back to start)", got.RosterID)
		}
	})

	t.Run("depth is capped", func(t *testing.T) {
		rows := fakeReader{}
		for i := 0; i < lineage.MaxHops+5; i++ {
			parent := ""
			if i < lineage.MaxHops+4 {
				parent = fmt.Sprintf("n%d", i+1)
			}
			id := fmt.Sprintf("n%d", i)
			rows[id] = entry(id, "s"+id, parent)
		}
		got := LineageRoot(ctx, rows, rows["n0"])
		want := fmt.Sprintf("n%d", lineage.MaxHops)
		if got.RosterID != want {
			t.Fatalf("root = %q, want %q (stop after %d hops)", got.RosterID, want, lineage.MaxHops)
		}
	})
}
