package wms

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/wms"
)

var errStubStop = errors.New("stub: stop here")

// agentIDStore records the agent id each write path hands the store. Any
// method a test does not expect panics through the nil embedded Store.
type agentIDStore struct {
	wms.Store
	assigned  string
	created   string
	wu        *wms.WorkUnit
	delivered *wms.Deliverable
}

func (s *agentIDStore) AssignWorkUnit(_ context.Context, _ string, agentID string) error {
	s.assigned = agentID
	return nil
}

func (s *agentIDStore) CreateWorkUnit(_ context.Context, wu *wms.WorkUnit) error {
	s.created = wu.AgentID
	return errStubStop
}

func (s *agentIDStore) GetOutcome(_ context.Context, id string) (*wms.Outcome, error) {
	return &wms.Outcome{ID: id, Status: wms.StatusActive}, nil
}

func (s *agentIDStore) GetWorkUnit(_ context.Context, _ string) (*wms.WorkUnit, error) {
	return s.wu, nil
}

func (s *agentIDStore) InsertDeliverable(_ context.Context, d wms.Deliverable) error {
	s.delivered = &d
	return errStubStop
}

func callAsNamed(t *testing.T, store wms.Store, tool, agentName string, args map[string]interface{}) (Result, *CallError) {
	t.Helper()
	raw, err := json.Marshal(map[string]interface{}{
		"name":      tool,
		"arguments": args,
		"_meta":     map[string]interface{}{"session_id": "s-1", "agent_type": "general-purpose", "agent_name": agentName},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return HandleToolCall(store, noopEngine{}, raw)
}

// The lead names a teammate by its roster display form "@PizzaDude"; the
// teammate's claim and deliver present hookd's bare "PizzaDude". The work unit
// must store the form the owner presents.
func TestAssignWorkUnit_StoresCanonicalAgentID(t *testing.T) {
	for _, in := range []string{"@PizzaDude", " PizzaDude ", "PizzaDude"} {
		s := &agentIDStore{}
		if _, ce := callAsNamed(t, s, ToolAssignWorkUnit, "", map[string]interface{}{"id": "wu-1", "agentID": in}); ce != nil {
			t.Fatalf("assign %q: %v", in, ce)
		}
		if s.assigned != "PizzaDude" {
			t.Errorf("assign %q stored %q, want %q", in, s.assigned, "PizzaDude")
		}
	}
}

func TestCreateWorkUnit_StoresCanonicalAgentID(t *testing.T) {
	s := &agentIDStore{}
	_, ce := callAsNamed(t, s, ToolCreateWorkUnit, "", map[string]interface{}{"id": "wu-1", "title": "t", "outcomeID": "o-1", "agentID": "@PizzaDude"})
	if ce == nil || !strings.Contains(ce.Message, errStubStop.Error()) {
		t.Fatalf("createWorkUnit: want the stub's stop error, got %v", ce)
	}
	if s.created != "PizzaDude" {
		t.Errorf("createWorkUnit stored %q, want %q", s.created, "PizzaDude")
	}
}

// A unit already stored under the display form (or another case) still
// belongs to the teammate whose bare name hookd injects.
func TestDeliverResult_OwnerMatchIgnoresAtAndCase(t *testing.T) {
	for _, owner := range []string{"PizzaDude", "@PizzaDude", "pizzadude"} {
		s := &agentIDStore{wu: &wms.WorkUnit{ID: "wu-1", Status: wms.StatusActive, AgentID: owner}}
		_, ce := callAsNamed(t, s, ToolDeliverResult, "PizzaDude", map[string]interface{}{"id": "wu-1", "summary": "s", "result": "r"})
		if s.delivered == nil {
			t.Errorf("owner %q: deliver refused: %v", owner, ce)
		}
	}
}

func TestDeliverResult_OtherAgentStillRefused(t *testing.T) {
	s := &agentIDStore{wu: &wms.WorkUnit{ID: "wu-1", Status: wms.StatusActive, AgentID: "PizzaHut"}}
	_, ce := callAsNamed(t, s, ToolDeliverResult, "PizzaDude", map[string]interface{}{"id": "wu-1", "summary": "s", "result": "r"})
	if ce == nil || !strings.Contains(ce.Message, "only the owner or the lead may deliver") {
		t.Fatalf("want owner refusal, got %v", ce)
	}
	if s.delivered != nil {
		t.Fatal("deliverable written for a non-owner")
	}
}
