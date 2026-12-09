package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/wms"
)

// A lead pre-assigns a work unit by naming its owner, in whatever form it
// writes ("@Name", "name"); the owner's own claim presents hookd's bare spawn
// name. The claim must succeed idempotently for that owner on both backends,
// and still refuse anyone else.
func TestConformanceClaim_PreassignedOwner(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		if err := s.CreateOutcome(ctx, &wms.Outcome{ID: "pre-o1", Title: "O", Status: wms.StatusActive}); err != nil {
			t.Fatalf("CreateOutcome: %v", err)
		}
		cases := []struct {
			id, status, owner, caller, wantOld string
		}{
			{"pre-pending", wms.StatusPending, "PizzaDude", "PizzaDude", wms.StatusPending},
			{"pre-active", wms.StatusActive, "PizzaDude", "PizzaDude", wms.StatusActive},
			{"pre-active-at", wms.StatusActive, "@PizzaDude", "PizzaDude", wms.StatusActive},
			{"pre-active-case", wms.StatusActive, "pizzadude", "PizzaDude", wms.StatusActive},
		}
		for _, c := range cases {
			if err := s.CreateWorkUnit(ctx, &wms.WorkUnit{ID: c.id, OutcomeID: "pre-o1", Title: "W", Status: c.status, AgentID: c.owner}); err != nil {
				t.Fatalf("CreateWorkUnit(%s): %v", c.id, err)
			}
			old, err := s.ClaimWorkUnit(ctx, c.id, c.caller)
			if err != nil {
				t.Errorf("%s: owner %q claimed as %q: %v", c.id, c.owner, c.caller, err)
				continue
			}
			if old != c.wantOld {
				t.Errorf("%s: old status = %q, want %q", c.id, old, c.wantOld)
			}
			wu, err := s.GetWorkUnit(ctx, c.id)
			if err != nil {
				t.Fatalf("GetWorkUnit(%s): %v", c.id, err)
			}
			if wu.Status != wms.StatusActive || wu.AgentID != c.caller {
				t.Errorf("%s: after claim status=%q owner=%q, want active/%q", c.id, wu.Status, wu.AgentID, c.caller)
			}
		}

		if err := s.CreateWorkUnit(ctx, &wms.WorkUnit{ID: "pre-other", OutcomeID: "pre-o1", Title: "W", Status: wms.StatusActive, AgentID: "PizzaHut"}); err != nil {
			t.Fatalf("CreateWorkUnit(pre-other): %v", err)
		}
		for _, caller := range []string{"PizzaDude", ""} {
			_, err := s.ClaimWorkUnit(ctx, "pre-other", caller)
			var ac *store.AlreadyClaimedError
			if !errors.As(err, &ac) || ac.Owner != "PizzaHut" {
				t.Errorf("claim of PizzaHut's unit by %q: err = %v, want AlreadyClaimed by PizzaHut", caller, err)
			}
		}
	})
}
