package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/render"
)

func histRec(session, root, agent string, n int) render.Record {
	r := evt(session, root, agent, n)
	r.TS = time.Date(2026, 11, 23, 10, 0, n, 0, time.UTC).Format(time.RFC3339Nano)
	return r
}

// fakeHub serves /api/events like hookd: a bare JSON array, newest first.
func fakeHub(t *testing.T, recs []render.Record, status int, hits *atomic.Int32, got *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/events" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		*got = r.URL.RawQuery
		if status != 0 && status != 200 {
			http.Error(w, `{"error":"boom"}`, status)
			return
		}
		// newest first, like the hub
		out := make([]render.Record, len(recs))
		for i := range recs {
			out[len(recs)-1-i] = recs[i]
		}
		json.NewEncoder(w).Encode(out)
	}))
}

func runCmd(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a history fetch command")
	}
	return cmd()
}

func pinModel(srv *httptest.Server) (*model, func(string) tea.Cmd) {
	rid := "ra"
	m := &model{width: 120, height: 50, client: newHubClient(srv.URL), server: srv.URL}
	m.agents.setRows([]Agent{{SessionID: "sess-aaaaaaaaaaaa", AgentName: "@worker", RosterID: &rid, Liveness: "live"}})
	rows := fleetView{m: m}.fleetRowsFor()
	for i, r := range rows {
		if !r.isHeader {
			m.fleet.setCursor(rows, i)
			break
		}
	}
	press := func(k string) tea.Cmd {
		_, cmd := fleetView{m: m}.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		return cmd
	}
	return m, press
}

func apply(m *model, msg tea.Msg) {
	next, _ := m.Update(msg)
	*m = next.(model)
}

func TestFHistoryMergesDedupesAndKeepsLive(t *testing.T) {
	var hits atomic.Int32
	var query string
	var hub []render.Record
	for i := 0; i < 30; i++ { // oldest first here; the fake hub reverses
		hub = append(hub, histRec("sess-aaaaaaaaaaaa", "sess-aaaaaaaaaaaa", "@worker", i))
	}
	// a foreign session's same-named agent: a hub bug must not leak it
	hub = append(hub, histRec("sess-bbbbbbbbbbbb", "sess-bbbbbbbbbbbb", "@worker", 99))
	srv := fakeHub(t, hub, 200, &hits, &query)
	defer srv.Close()
	m, press := pinModel(srv)
	// three of the same events already arrived live
	for _, i := range []int{27, 28, 29} {
		m.activity.append(histRec("sess-aaaaaaaaaaaa", "sess-aaaaaaaaaaaa", "@worker", i))
	}
	cmd := press("f")
	if len(m.activity.filtered()) != 3 {
		t.Fatalf("buffer-only result must show immediately, got %d", len(m.activity.filtered()))
	}
	if !strings.Contains(display.StripANSI(m.activity.View(100, 6, false, false)), "loading history") {
		t.Error("a loading hint should show until the hub answers")
	}
	msg := runCmd(t, cmd)
	apply(m, msg)
	if hits.Load() != 1 || !strings.Contains(query, "session_root=sess-aaaaaaaaaaaa") || !strings.Contains(query, "agent=%40worker") || !strings.Contains(query, "limit=500") {
		t.Errorf("hub query = %q (hits %d)", query, hits.Load())
	}
	got := m.activity.filtered()
	if len(got) != 30 {
		t.Fatalf("merged = %d want 30 unique events (3 duplicates, 1 foreign dropped)", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].rec.TS < got[i].rec.TS {
			t.Fatalf("not newest first at %d", i)
		}
		if got[i].rec.SessionRoot != "sess-aaaaaaaaaaaa" {
			t.Fatal("foreign event leaked")
		}
	}
	if strings.Contains(display.StripANSI(m.activity.View(100, 6, false, false)), "loading") {
		t.Error("hint must clear once history arrived")
	}
	// live events keep flowing, in order, without duplicates
	live := histRec("sess-aaaaaaaaaaaa", "sess-aaaaaaaaaaaa", "@worker", 40)
	apply(m, activityEventMsg(live))
	if g := m.activity.filtered(); len(g) != 31 || g[0].rec.Display != live.Display {
		t.Errorf("live event after merge: len=%d", len(g))
	}
	// merging the same history again adds nothing
	m.activity.mergeHistory(hub)
	if len(m.activity.filtered()) != 31 {
		t.Error("re-merge must be idempotent")
	}
}

func TestFHistoryHubErrorsKeepBufferAndShowHint(t *testing.T) {
	for name, status := range map[string]int{"500": 500, "404": 404} {
		var hits atomic.Int32
		var q string
		srv := fakeHub(t, nil, status, &hits, &q)
		m, press := pinModel(srv)
		m.activity.append(histRec("sess-aaaaaaaaaaaa", "sess-aaaaaaaaaaaa", "@worker", 1))
		msg := runCmd(t, press("f"))
		apply(m, msg)
		if len(m.activity.filtered()) != 1 {
			t.Errorf("%s: buffer-only result must stay", name)
		}
		if !strings.Contains(display.StripANSI(m.activity.View(100, 6, false, false)), "history unavailable") {
			t.Errorf("%s: hint missing", name)
		}
		srv.Close()
	}
	// unreachable hub and unparseable body
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "not json") }))
	m, press := pinModel(srv)
	msg := runCmd(t, press("f"))
	apply(m, msg)
	if !m.activity.historyErr {
		t.Error("garbage body must count as unavailable")
	}
	srv.Close()
	m2, press2 := pinModel(srv) // closed server
	msg = runCmd(t, press2("f"))
	apply(m2, msg)
	if !m2.activity.historyErr {
		t.Error("unreachable hub must count as unavailable")
	}
}

func TestFHistoryLateAnswerForClearedPinIsIgnored(t *testing.T) {
	var hits atomic.Int32
	var q string
	srv := fakeHub(t, []render.Record{histRec("sess-aaaaaaaaaaaa", "sess-aaaaaaaaaaaa", "@worker", 1)}, 200, &hits, &q)
	defer srv.Close()
	m, press := pinModel(srv)
	msg := runCmd(t, press("f"))
	press("f") // cleared before the answer lands
	apply(m, msg)
	if len(m.activity.buf) != 0 || m.activity.agentFilter.active {
		t.Errorf("a late answer must not touch a cleared pin: %d entries", len(m.activity.buf))
	}
}

func TestFHistoryNotEvictedByLiveEvents(t *testing.T) {
	var a activityModel = newActivityModel()
	a.setAgentFilter(agentFilter{active: true, root: "r", name: "@w"})
	var hist []render.Record
	for i := 0; i < 400; i++ {
		hist = append(hist, histRec("sess-r", "r", "@w", i%59))
		hist[i].Display = fmt.Sprintf("old-%d", i)
	}
	a.mergeHistory(hist)
	for i := 0; i < activityBufCap+50; i++ { // a busy fleet floods the buffer
		a.append(histRec("sess-o", "o", "@other", 59))
	}
	if n := len(a.filtered()); n != 400 {
		t.Errorf("pinned history was evicted by live traffic: %d of 400 left", n)
	}
	if len(a.buf) > 2*activityBufCap {
		t.Errorf("buffer unbounded: %d", len(a.buf))
	}
}

func TestAgentHistoryAcceptsHubShapeAndSorts(t *testing.T) {
	var hits atomic.Int32
	var q string
	srv := fakeHub(t, []render.Record{
		histRec("s", "s", "@w", 1), histRec("s", "s", "@w", 3), histRec("s", "s", "@w", 2),
	}, 200, &hits, &q)
	defer srv.Close()
	recs, err := newHubClient(srv.URL).AgentHistory(t.Context(), "s", "@w", "", 10)
	if err != nil || len(recs) != 3 || recs[0].TS < recs[1].TS || recs[1].TS < recs[2].TS {
		t.Errorf("recs=%v err=%v", recs, err)
	}
}

func TestAgentHistorySendsAgentIDWhenKnown(t *testing.T) {
	var hits atomic.Int32
	var q string
	srv := fakeHub(t, nil, 200, &hits, &q)
	defer srv.Close()
	c := newHubClient(srv.URL)
	if _, err := c.AgentHistory(t.Context(), "r", "@w", "id-9", 10); err != nil || !strings.Contains(q, "agent_id=id-9") {
		t.Errorf("agent_id missing from %q (%v)", q, err)
	}
	if _, err := c.AgentHistory(t.Context(), "r", "@w", "", 10); err != nil || strings.Contains(q, "agent_id") {
		t.Errorf("no agent_id expected, got %q", q)
	}
}
