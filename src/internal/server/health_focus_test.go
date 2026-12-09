package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/wms"
)

type goalRow struct {
	SessionID    string `json:"session_id"`
	AgentName    string `json:"agent_name"`
	CurrentFocus string `json:"current_focus"`
	SessionGoal  string `json:"session_goal"`
}

func getGoalRows(t *testing.T, s *Server) map[string]goalRow {
	t.Helper()
	rec := httptest.NewRecorder()
	newTestHealthMux(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/api/agents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var rows []goalRow
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	out := map[string]goalRow{}
	for _, r := range rows {
		out[r.SessionID+"|"+r.AgentName] = r
	}
	return out
}

func TestHealthAgentsAPI_LeadGetsOutcomeTitle(t *testing.T) {
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	ctx := context.Background()
	seedHealthAPIAgent(t, ms, gs, "r-lead", "sess-oc", "", "t1", 10)
	seedHealthAPIAgent(t, ms, gs, "r-mate", "sess-oc", "@worker", "t1", 10)
	seedHealthAPIAgent(t, ms, gs, "r-wu", "sess-wu", "", "t2", 10)
	seedHealthAPIAgent(t, ms, gs, "r-none", "sess-none", "", "t3", 10)

	if err := ms.CreateOutcome(ctx, &wms.Outcome{ID: "oc-1", Title: "Ship the fleet polish", Focus: "task-level focus text", Status: wms.StatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateWorkUnit(ctx, &wms.WorkUnit{ID: "wu-1", OutcomeID: "oc-1", Title: "wu", Status: wms.StatusActive}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute)
	if err := ms.WriteFocusInterval(ctx, "sess-oc", "", "outcome", "oc-1", past); err != nil {
		t.Fatal(err)
	}
	if err := ms.WriteFocusInterval(ctx, "sess-wu", "", "workunit", "wu-1", past); err != nil {
		t.Fatal(err)
	}

	s := &Server{obsStore: ms, gaugeStore: gs}
	got := getGoalRows(t, s)
	for k, r := range got {
		if r.CurrentFocus != "" {
			t.Errorf("%s: current_focus = %q, must never be touched by the goal enrichment", k, r.CurrentFocus)
		}
	}
	if g := got["sess-oc|"].SessionGoal; g != "Ship the fleet polish" {
		t.Errorf("outcome-focused lead session_goal = %q, want the outcome TITLE", g)
	}
	if g := got["sess-wu|"].SessionGoal; g != "Ship the fleet polish" {
		t.Errorf("workunit-focused lead session_goal = %q, want the parent outcome's title", g)
	}
	if g := got["sess-oc|@worker"].SessionGoal; g != "" {
		t.Errorf("non-lead row session_goal = %q, want empty", g)
	}
	if g := got["sess-none|"].SessionGoal; g != "" {
		t.Errorf("lead without a focus interval session_goal = %q, want empty", g)
	}
}

func TestGoalTitleCacheTTL(t *testing.T) {
	var c goalTitleCache
	now := time.Now()
	if _, ok := c.get("s", now); ok {
		t.Fatal("empty cache hit")
	}
	c.put("s", "T", now)
	if v, ok := c.get("s", now.Add(healthGoalCacheTTL-time.Second)); !ok || v != "T" {
		t.Errorf("within TTL = %q,%v", v, ok)
	}
	if _, ok := c.get("s", now.Add(healthGoalCacheTTL+time.Second)); ok {
		t.Error("expired entry still served")
	}
}

func TestHealthAgentsAPI_GoalServedFromCacheWithinTTL(t *testing.T) {
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	seedHealthAPIAgent(t, ms, gs, "r-lead", "sess-c", "", "t1", 10)
	s := &Server{obsStore: ms, gaugeStore: gs}
	s.goalCache.put("sess-c", "Cached title", time.Now())
	if g := getGoalRows(t, s)["sess-c|"].SessionGoal; g != "Cached title" {
		t.Errorf("session_goal = %q, want the memoised title (no focus interval exists, so only the cache can supply it)", g)
	}
}

func TestGoalTitleCacheEvictsExpiredAndNegativeCaches(t *testing.T) {
	var c goalTitleCache
	now := time.Now()
	c.put("old", "T", now)
	c.putTTL("bad", "", now.Add(healthGoalCacheTTL+time.Second), healthGoalErrorTTL)
	if len(c.m) != 1 {
		t.Errorf("expired entry not evicted: %d entries", len(c.m))
	}
	later := now.Add(healthGoalCacheTTL + time.Second)
	if _, ok := c.get("bad", later.Add(healthGoalErrorTTL-time.Millisecond)); !ok {
		t.Error("negative entry should be served within its short TTL")
	}
	if _, ok := c.get("bad", later.Add(healthGoalErrorTTL+time.Second)); ok {
		t.Error("negative entry should expire after its short TTL")
	}
}
