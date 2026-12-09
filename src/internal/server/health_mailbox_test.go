package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	mb "github.com/bmjdotnet/teamster/internal/mailbox"
	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
)

type depthRow struct {
	SessionID    string `json:"session_id"`
	AgentName    string `json:"agent_name"`
	Depth        *int   `json:"mailbox_depth"`
	HasStop      bool   `json:"mailbox_has_stop"`
	TokensInTota int64  `json:"tokens_in_total"`
}

func getAgentRows(t *testing.T, s *Server) []depthRow {
	t.Helper()
	rec := httptest.NewRecorder()
	newTestHealthMux(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/api/agents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var rows []depthRow
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return rows
}

func TestHealthAgentsAPI_MailboxDepthPerRootAndName(t *testing.T) {
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	seedHealthAPIAgent(t, ms, gs, "r-a", "sess-a", "@Scout", "t1", 10)
	seedHealthAPIAgent(t, ms, gs, "r-b", "sess-b", "scout", "t2", 10)
	seedHealthAPIAgent(t, ms, gs, "r-l", "sess-a", "", "t1", 10)

	mbs, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mbs.Close() })
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, _, err := mbs.Queue(ctx, &mb.Mail{SessionRoot: "sess-a", ToName: "scout", FromName: "team-lead", Class: mb.ClassNormal, Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := mbs.Queue(ctx, &mb.Mail{SessionRoot: "sess-a", ToName: "team-lead", FromName: "scout", Class: mb.ClassStop, Body: "stop"}); err != nil {
		t.Fatal(err)
	}

	s := &Server{obsStore: ms, gaugeStore: gs, mailboxStore: mbs}
	got := map[string]depthRow{}
	for _, r := range getAgentRows(t, s) {
		if r.Depth == nil {
			t.Fatalf("row %s/%q has no mailbox_depth", r.SessionID, r.AgentName)
		}
		got[r.SessionID+"|"+r.AgentName] = r
	}
	if d := *got["sess-a|@Scout"].Depth; d != 2 {
		t.Errorf("sess-a @Scout depth = %d, want 2 (case/@ normalised)", d)
	}
	if d := *got["sess-b|scout"].Depth; d != 0 {
		t.Errorf("sess-b scout depth = %d, want 0 (same name, other team must not cross-count)", d)
	}
	lead := got["sess-a|"]
	if *lead.Depth != 1 || !lead.HasStop {
		t.Errorf("lead row depth=%d stop=%v, want 1/true via team-lead alias", *lead.Depth, lead.HasStop)
	}
}

func TestHealthAgentsAPI_NoMailboxStoreOmitsDepth(t *testing.T) {
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	seedHealthAPIAgent(t, ms, gs, "r-a", "sess-a", "scout", "t1", 10)
	for _, r := range getAgentRows(t, &Server{obsStore: ms, gaugeStore: gs}) {
		if r.Depth != nil {
			t.Errorf("mailbox_depth present without a mailbox store: %d", *r.Depth)
		}
	}
}

func TestHealthMailboxName(t *testing.T) {
	cases := []struct {
		row  map[string]interface{}
		want string
	}{
		{map[string]interface{}{"agent_name": "@x-2", "relationship": "teammate", "agent_id": "ax-0123456789abcdef"}, "x"},
		{map[string]interface{}{"agent_name": "desk-review-4", "relationship": "teammate", "agent_id": "adesk-review-4-0123456789abcdef"}, "desk-review-4"},
		{map[string]interface{}{"agent_name": "desk-review-4", "relationship": "teammate"}, "desk-review-4"},
		{map[string]interface{}{"agent_name": "Explore-2", "relationship": "subagent", "agent_id": "aExplore-0123456789abcdef"}, "explore-2"},
		{map[string]interface{}{"agent_name": ""}, "team-lead"},
	}
	for _, c := range cases {
		if got := healthMailboxName(c.row); got != c.want {
			t.Errorf("healthMailboxName(%v) = %q, want %q", c.row, got, c.want)
		}
	}
}

func TestHealthAgentsAPI_RespawnedTeammateReadsSpawnNameMailbox(t *testing.T) {
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	seedHealthAPIAgent(t, ms, gs, "r-x2", "sess-a", "x-2", "t1", 10)
	mbs, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mbs.Close() })
	if _, _, err := mbs.Queue(context.Background(), &mb.Mail{SessionRoot: "sess-a", ToName: "x", FromName: "team-lead", Class: mb.ClassNormal, Body: "m"}); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`[{"session_id":"sess-a","agent_name":"x-2","relationship":"teammate","agent_id":"ax-0123456789abcdef"}]`)
	var rows []depthRow
	if err := json.Unmarshal((&Server{obsStore: ms, gaugeStore: gs, mailboxStore: mbs}).withMailboxDepth(payload), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Depth == nil || *rows[0].Depth != 1 {
		t.Fatalf("respawned x-2 should read mailbox x (depth 1), got %+v", rows)
	}
}

type depthFailStore struct {
	mb.MailboxStore
	fail  string
	depth map[string]mb.DepthResult
}

func (f depthFailStore) Depth(_ context.Context, root, _ string) ([]mb.DepthResult, error) {
	if root == f.fail {
		return nil, errors.New("boom")
	}
	return []mb.DepthResult{f.depth[root]}, nil
}

type captureHandler struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.recs = append(h.recs, r)
	h.mu.Unlock()
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func TestWithMailboxDepth_DepthErrorLeavesFieldsUnsetAndWarns(t *testing.T) {
	h := &captureHandler{}
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })

	s := &Server{
		obsStore: openTestObsStore(t),
		mailboxStore: depthFailStore{
			fail:  "sess-bad",
			depth: map[string]mb.DepthResult{"sess-ok": {Agent: "scout", Depth: 4, HasStop: true}},
		},
	}
	payload := []byte(`[
	 {"session_id":"sess-bad","agent_name":"scout"},
	 {"session_id":"sess-bad","agent_name":""},
	 {"session_id":"sess-ok","agent_name":"scout"}]`)
	var rows []map[string]interface{}
	if err := json.Unmarshal(s.withMailboxDepth(payload), &rows); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 1} {
		if _, ok := rows[i]["mailbox_depth"]; ok {
			t.Errorf("row %d under the failing root has mailbox_depth", i)
		}
		if _, ok := rows[i]["mailbox_has_stop"]; ok {
			t.Errorf("row %d under the failing root has mailbox_has_stop", i)
		}
	}
	if d, _ := rows[2]["mailbox_depth"].(float64); d != 4 || rows[2]["mailbox_has_stop"] != true {
		t.Errorf("healthy root row = %v, want depth 4 and stop", rows[2])
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	warns := 0
	for _, r := range h.recs {
		if r.Level == slog.LevelWarn && strings.Contains(r.Message, "health mailbox depth") {
			warns++
		}
	}
	if warns != 1 {
		t.Errorf("warn count = %d, want exactly 1 (one failing root)", warns)
	}
}
