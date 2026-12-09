package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/wms"
)

// claimAs drives one claim the way Claude Code does: the PreToolUse that
// carries the caller's identity, then the MCP call naming its tool_use_id.
func claimAs(t *testing.T, s *Server, session, toolUseID, wu string, ident map[string]interface{}) (int, string) {
	t.Helper()
	wmsPreToolUse(t, s, session, toolUseID, "wms_claimWorkUnit", wu, ident)
	resp := wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": wu},
		map[string]interface{}{"claudecode/toolUseId": toolUseID})
	return rpcError(resp)
}

func createPreassigned(t *testing.T, s *Server, id, status, owner string) {
	t.Helper()
	if err := s.wmsStore.CreateWorkUnit(context.Background(), &wms.WorkUnit{ID: id, Title: id, OutcomeID: "oc-1", Status: status, AgentID: owner}); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// A lead creates a unit already assigned to a teammate; the teammate's claim
// must succeed and focus it, as a fresh claim of an unowned unit does.
func TestWMSClaim_PreassignedPendingByOwner(t *testing.T) {
	s := newWMSIdentityServer(t)
	createPreassigned(t, s, "wu-pre-pending", wms.StatusPending, "chunk-a")
	if code, msg := claimAs(t, s, wmsPane, "toolu_pp", "wu-pre-pending", paneIdentity()); code != 0 {
		t.Fatalf("claim: %d %s", code, msg)
	}
	waitFocus(t, s, wmsPane, "@chunk-a", "wu-pre-pending")
}

func TestWMSClaim_PreassignedActiveByOwnerOpensFocus(t *testing.T) {
	for _, owner := range []string{"chunk-a", "@chunk-a", "Chunk-A"} {
		t.Run(owner, func(t *testing.T) {
			s := newWMSIdentityServer(t)
			createPreassigned(t, s, "wu-pre-active", wms.StatusActive, owner)
			if code, msg := claimAs(t, s, wmsPane, "toolu_pa", "wu-pre-active", paneIdentity()); code != 0 {
				t.Fatalf("claim of unit owned by %q: %d %s", owner, code, msg)
			}
			waitFocus(t, s, wmsPane, "@chunk-a", "wu-pre-active")
			wu, err := s.wmsStore.GetWorkUnit(context.Background(), "wu-pre-active")
			if err != nil {
				t.Fatal(err)
			}
			if wu.Status != wms.StatusActive || wu.AgentID != "chunk-a" {
				t.Fatalf("after claim: status=%q owner=%q", wu.Status, wu.AgentID)
			}
		})
	}
}

func TestWMSClaim_PreassignedToOtherRefusedNoFocus(t *testing.T) {
	s := newWMSIdentityServer(t)
	createPreassigned(t, s, "wu-pre-other", wms.StatusActive, "someone-else")
	code, msg := claimAs(t, s, wmsPane, "toolu_po", "wu-pre-other", paneIdentity())
	if code == 0 || !strings.Contains(msg, "already claimed by @someone-else") {
		t.Fatalf("claim of another agent's unit: %d %q, want already-claimed refusal", code, msg)
	}
	time.Sleep(200 * time.Millisecond)
	if ref, ok, _ := s.obsStore.FocusEntityAt(context.Background(), wmsPane, "@chunk-a", time.Now()); ok {
		t.Fatalf("refused claim opened focus: %+v", ref)
	}
}
