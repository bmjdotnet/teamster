package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/render"
)

const evilText = "ab\x1b]0;pwn\x07cd\x1b[2J\u009bef\x90gh\xff\nij\tkl"

func evilRecord() render.Record {
	var r render.Record
	v := reflect.ValueOf(&r).Elem()
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.String {
			v.Field(i).SetString(evilText)
		}
	}
	r.Tag = "READ" // keep it displayable
	r.Usage = map[string]interface{}{"mo\x1bdel": "x\x1b[31my", "n": 3.0}
	return r
}

func noControl(t *testing.T, what, s string) {
	t.Helper()
	for _, r := range display.StripANSI(s) {
		if r == 0x1b || r == 0x07 || r == '\t' || (r >= 0x80 && r <= 0x9f) || r == 0xFFFD {
			t.Fatalf("%s: control/invalid rune %U survived in %q", what, r, s)
		}
	}
}

func TestSanitizeRecordCoversEveryStringField(t *testing.T) {
	r := sanitizeRecord(evilRecord())
	v := reflect.ValueOf(r)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.String {
			noControl(t, v.Type().Field(i).Name, v.Field(i).String())
			if strings.Contains(v.Field(i).String(), "\n") {
				t.Errorf("%s keeps a newline", v.Type().Field(i).Name)
			}
		}
	}
	for k, val := range r.Usage {
		noControl(t, "usage key", k)
		if s, ok := val.(string); ok {
			noControl(t, "usage value", s)
		}
	}
	if strings.Contains(r.Display, "\n") || !strings.Contains(r.Display, "ij kl") {
		t.Errorf("newline/tab must become spaces: %q", r.Display)
	}
}

func TestEvilRecordsNeverReachTheTerminal(t *testing.T) {
	rid := "r"
	m := &model{width: 120, height: 50}
	m.agents.setRows([]Agent{{SessionID: "s1", AgentName: "@a", RosterID: &rid, Liveness: "live"}})
	rec := evilRecord()
	rec.Session, rec.SessionFull, rec.SessionRoot = "s1", "s1", "s1"
	next, _ := m.Update(activityEventMsg(rec))
	*m = next.(model)
	noControl(t, "activity pane", m.activity.View(120, 10, false, false))
	noControl(t, "fleet view", fleetView{m: m}.View(120, 40))

	// pinned + history path (merge sanitises too)
	m.activity.setAgentFilter(agentFilter{active: true, root: "s1", name: "@a"})
	hist := evilRecord()
	hist.AgentName, hist.Session, hist.SessionFull, hist.SessionRoot = "@a", "s1", "s1", "s1"
	m.activity.mergeHistory([]render.Record{hist})
	noControl(t, "pinned activity pane", m.activity.View(120, 10, false, false))
	for _, e := range m.activity.buf {
		noControl(t, "buffered display", e.rec.Display)
		noControl(t, "buffered agent", e.rec.AgentName)
	}
}

func TestEvilHistoryFromHubIsCleaned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"ts":"2026-11-23T10:00:00Z","session":"s1","session_full":"s1","session_root":"s1","tag":"READ","display":"x\u001b]0;pwn\u0007y\u009bz","agent_name":"@a\u001b[2J"}]`))
	}))
	defer srv.Close()
	recs, err := newHubClient(srv.URL).AgentHistory(t.Context(), "s1", "@a", "", 10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recs=%v err=%v", recs, err)
	}
	noControl(t, "display", recs[0].Display)
	noControl(t, "agent", recs[0].AgentName)
	if recs[0].AgentName != "@a[2J" {
		t.Errorf("agent name = %q", recs[0].AgentName)
	}
}

func TestSSEStreamRecordsAreCleaned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"tag\":\"READ\",\"display\":\"a\\u001b]0;pwn\\u0007b\",\"agent_name\":\"@x\\u009b\"}\n\n"))
	}))
	defer srv.Close()
	ctx := t.Context()
	out := make(chan interface{}, 4)
	ch := newHubClient(srv.URL).Subscribe(ctx, 0)
	go func() {
		for m := range ch {
			out <- m
		}
	}()
	for m := range out {
		if ev, ok := m.(activityEventMsg); ok {
			r := render.Record(ev)
			noControl(t, "sse display", r.Display)
			noControl(t, "sse agent", r.AgentName)
			return
		}
	}
}

func FuzzActivityRecords(f *testing.F) {
	f.Add("read x", "@a", "focus", "ls -la", "s1", 80)
	f.Add(evilText, evilText, evilText, evilText, evilText, 40)
	f.Add("世界🌍", "@世界", "\x90\x9b", "\xff\xfe", "", 21)
	f.Fuzz(func(t *testing.T, display_, agent, focus, bash, session string, w int) {
		w = w%200 + 1
		if w < 1 {
			w = -w + 1
		}
		a := newActivityModel()
		a.append(render.Record{Tag: "READ", Display: display_, AgentName: agent, Focus: focus, BashCmd: bash, Session: session, SessionFull: session})
		out := a.View(w, 6, false, false)
		noControl(t, "view", display.StripANSI(out))
	})
}
