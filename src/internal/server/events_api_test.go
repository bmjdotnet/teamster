package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/config"
)

func writeEvents(t *testing.T, lines []map[string]any) *Server {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	var sb strings.Builder
	for _, l := range lines {
		b, _ := json.Marshal(l)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: config.Config{LogFile: path}}
}

func getEvents(t *testing.T, s *Server, query string) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/events?"+query, nil)
	rec := httptest.NewRecorder()
	s.handleEventsAPI(rec, req)
	var out []map[string]any
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("body: %v %s", err, rec.Body.String())
		}
	}
	return rec, out
}

func ev(i int, root, agent string) map[string]any {
	return map[string]any{"ts": fmt.Sprintf("2026-11-23T00:00:%02dZ", i), "session_root": root, "agent_name": agent, "display": fmt.Sprintf("e%d", i)}
}

// Two same-named agents in different session roots never mix; matching uses the
// stamped session_root and a normalised agent name; the lead is agent_name "".
func TestEventsAPI_FilterBySessionRootAndAgent(t *testing.T) {
	s := writeEvents(t, []map[string]any{
		ev(1, "rootA", "@worker"), ev(2, "rootB", "@worker"), ev(3, "rootA", ""), ev(4, "rootA", "@Worker"),
		ev(5, "", "@worker"), ev(6, "rootA", "@other"), ev(7, "rootB", ""),
	})
	displays := func(out []map[string]any) string {
		var d []string
		for _, r := range out {
			d = append(d, r["display"].(string))
		}
		return strings.Join(d, ",")
	}
	if rec, out := getEvents(t, s, "session_root=rootA&agent=@worker"); rec.Code != 200 || displays(out) != "e4,e1" {
		t.Errorf("rootA @worker: %d %s (newest first, normalised name, never rootB or an unstamped record)", rec.Code, displays(out))
	}
	if _, out := getEvents(t, s, "session_root=rootB&agent=worker"); displays(out) != "e2" {
		t.Errorf("rootB worker: %s", displays(out))
	}
	for _, q := range []string{"session_root=rootA&agent=", "session_root=rootA&agent=lead", "session_root=rootA&agent=%40lead", "session_root=rootA&agent=team-lead"} {
		if _, out := getEvents(t, s, q); displays(out) != "e3" {
			t.Errorf("%s: lead events = %s, want e3", q, displays(out))
		}
	}
	if _, out := getEvents(t, s, "session_root=rootA"); displays(out) != "e6,e4,e3,e1" {
		t.Errorf("whole root: %s", displays(out))
	}
	if rec, _ := getEvents(t, s, "agent=@worker"); rec.Code != http.StatusBadRequest {
		t.Errorf("agent without session_root: %d, want 400", rec.Code)
	}
	// Unfiltered behaviour is unchanged: every record, newest first.
	if _, out := getEvents(t, s, "limit=10"); displays(out) != "e7,e6,e5,e4,e3,e2,e1" {
		t.Errorf("unfiltered: %s", displays(out))
	}
}

func TestEventsAPI_LimitCapAndTruncatedHeader(t *testing.T) {
	var lines []map[string]any
	for i := 0; i < 700; i++ {
		lines = append(lines, map[string]any{"ts": "2026-11-23T00:00:00Z", "session_root": "r", "agent_name": "@a", "display": fmt.Sprint(i)})
	}
	s := writeEvents(t, lines)
	rec, out := getEvents(t, s, "session_root=r&limit=100000")
	if len(out) != 500 || rec.Header().Get("X-Teamster-Truncated") != "true" || out[0]["display"] != "699" {
		t.Errorf("cap: %d records, truncated=%q, first=%v", len(out), rec.Header().Get("X-Teamster-Truncated"), out[0]["display"])
	}
	rec, out = getEvents(t, s, "session_root=r&limit=1000&since=2026-11-22T00:00:00Z")
	if len(out) != 500 {
		t.Errorf("since + cap: %d", len(out))
	}
	rec, out = getEvents(t, writeEvents(t, lines[:3]), "session_root=r")
	if len(out) != 3 || rec.Header().Get("X-Teamster-Truncated") != "false" {
		t.Errorf("small: %d truncated=%q", len(out), rec.Header().Get("X-Teamster-Truncated"))
	}
}

// The scan reads only the last window of the file and says so.
func TestTailLines_WindowDropsPartialFirstLineAndReportsCut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "e.jsonl")
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&sb, `{"n":%d,"pad":"%s"}`+"\n", i, strings.Repeat("x", 50))
	}
	os.WriteFile(path, []byte(sb.String()), 0o644)
	lines, cut, _ := tailLines(path, 1000)
	if !cut || len(lines) == 0 || len(lines) >= 100 {
		t.Fatalf("cut=%v lines=%d", cut, len(lines))
	}
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("partial line leaked: %q", l)
		}
	}
	if !strings.Contains(lines[len(lines)-1], `"n":99`) {
		t.Errorf("newest line missing: %q", lines[len(lines)-1])
	}
	if all, cut, _ := tailLines(path, 1<<20); cut || len(all) != 100 {
		t.Errorf("whole file: cut=%v lines=%d", cut, len(all))
	}
}

// An oversize line is skipped and counted, and the scan carries on to the newer
// records after it instead of stopping there.
func TestTailLines_OversizeLineSkippedNotFatal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "e.jsonl")
	huge := `{"session_root":"r","pad":"` + strings.Repeat("x", maxEventLineBytes+10) + `"}`
	body := `{"session_root":"r","n":1}` + "\n" + huge + "\n" + `{"session_root":"r","n":3}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, _, skipped := tailLines(path, 64<<20)
	if skipped != 1 || len(lines) != 2 || !strings.Contains(lines[1], `"n":3`) {
		t.Fatalf("skipped=%d lines=%d (the newest record after the oversize line must survive)", skipped, len(lines))
	}
}

// The substring pre-check never hides a match: a root containing characters JSON
// escapes still matches its record.
func TestEventsAPI_PreCheckHandlesEscapedRoot(t *testing.T) {
	s := writeEvents(t, []map[string]any{ev(1, `we"ird`, "@a"), ev(2, "plain", "@a")})
	if _, out := getEvents(t, s, "session_root="+"we%22ird"); len(out) != 1 || out[0]["display"] != "e1" {
		t.Errorf("escaped root: %v", out)
	}
}
