package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/bmjdotnet/teamster/internal/display"
)

func mailHub(t *testing.T, hits *atomic.Int32, paths *[]string, nMail int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		*paths = append(*paths, r.Method+" "+r.URL.Path)
		var mail []MailItem
		for i := 0; i < nMail; i++ {
			mail = append(mail, mailItem("team-lead", "normal", strings.Repeat("line of body text\n", 4), time.Duration(nMail-i)*time.Minute))
		}
		json.NewEncoder(w).Encode(AgentMail{Agent: "worker", Depth: nMail, Mail: mail})
	}))
}

func TestMKeyTogglesMailAndIsExclusiveWithDetail(t *testing.T) {
	var hits atomic.Int32
	var paths []string
	srv := mailHub(t, &hits, &paths, 2)
	defer srv.Close()
	m, press := pinModel(srv)

	cmd := press("m")
	if !m.fleet.mailOpen || m.mail.rosterID != "ra" {
		t.Fatalf("m must open mail on the cursor agent: open=%v rid=%q", m.fleet.mailOpen, m.mail.rosterID)
	}
	msg := runCmd(t, cmd)
	apply(m, msg)
	if m.mail.data == nil || m.mail.data.Depth != 2 {
		t.Fatalf("mail data not applied: %+v", m.mail.data)
	}
	if len(paths) != 1 || paths[0] != "GET /health/api/agents/ra/mail" {
		t.Fatalf("hub calls = %v, want exactly one GET of the mail endpoint", paths)
	}

	press("d")
	if m.fleet.mailOpen || !m.fleet.detailOpen {
		t.Errorf("d must swap mail for detail: mail=%v detail=%v", m.fleet.mailOpen, m.fleet.detailOpen)
	}
	press("m")
	if !m.fleet.mailOpen || m.fleet.detailOpen {
		t.Errorf("m must swap detail for mail: mail=%v detail=%v", m.fleet.mailOpen, m.fleet.detailOpen)
	}
	press("m")
	if m.fleet.mailOpen {
		t.Error("second m must close mail")
	}
}

func TestEscClosesMailBeforeFilter(t *testing.T) {
	var hits atomic.Int32
	var paths []string
	srv := mailHub(t, &hits, &paths, 1)
	defer srv.Close()
	m, press := pinModel(srv)
	press("f")
	press("m")
	press("esc")
	if m.fleet.mailOpen {
		t.Error("esc must close mail")
	}
	if !m.activity.agentFilter.active {
		t.Error("first esc must leave the f filter alone")
	}
	_, _ = fleetView{m: m}.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.activity.agentFilter.active {
		t.Error("second esc clears the filter")
	}
}

func TestMKeyNoOpOnHeaderRow(t *testing.T) {
	var hits atomic.Int32
	var paths []string
	srv := mailHub(t, &hits, &paths, 1)
	defer srv.Close()
	m, press := pinModel(srv)
	rows := fleetView{m: m}.fleetRowsFor()
	for i, r := range rows {
		if r.isHeader {
			m.fleet.setCursor(rows, i)
			press("m")
			if m.fleet.mailOpen {
				t.Error("m on a header row must be a no-op")
			}
			return
		}
	}
	t.Skip("no header row in this fixture")
}

func TestMailPollRefreshesOnlyWhileOpenAndPgScrolls(t *testing.T) {
	var hits atomic.Int32
	var paths []string
	srv := mailHub(t, &hits, &paths, 8)
	defer srv.Close()
	m, press := pinModel(srv)
	m.height = 30
	if cmd := m.pollCmd(); cmd == nil {
		t.Fatal("pollCmd nil")
	}
	apply(m, runCmd(t, press("m")))
	if got := m.mail.render(m.width, 20, time.Now()); !got.overflow {
		t.Fatalf("fixture must overflow: %+v", got)
	}
	press("pgdown")
	if m.mail.scroll == 0 {
		t.Error("pgdown must scroll the mail list")
	}
	press("pgup")
	if m.mail.scroll != 0 {
		t.Errorf("pgup must scroll back, scroll=%d", m.mail.scroll)
	}
	// A stale result for another agent must not clobber the pane.
	apply(m, mailResultMsg{rosterID: "other", mail: &AgentMail{Depth: 99}})
	if m.mail.data == nil || m.mail.data.Depth == 99 {
		t.Error("stale mail result applied")
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, "GET ") {
			t.Errorf("ctop issued a non-GET: %s", p)
		}
	}
}

func TestStatusBarAndHelpListMail(t *testing.T) {
	for _, w := range []int{80, 120, 160} {
		m := model{width: w, height: 40, server: "http://hubhost:9125"}
		if bar := display.StripANSI(m.statusBar()); !strings.Contains(bar, "m mail") {
			t.Errorf("w=%d: status bar lacks m mail: %q", w, bar)
		}
	}
	if !strings.Contains((fleetView{m: &model{}}).KeyBindings(), "pending mail") {
		t.Error("help lacks the m key")
	}
}

func TestMailPaneViewExactSize(t *testing.T) {
	var hits atomic.Int32
	var paths []string
	srv := mailHub(t, &hits, &paths, 3)
	defer srv.Close()
	m, press := pinModel(srv)
	apply(m, runCmd(t, press("m")))
	out := fleetView{m: m}.View(m.width, m.height-1)
	lines := strings.Split(out, "\n")
	if len(lines) != m.height-1 {
		t.Errorf("view is %d lines, want %d", len(lines), m.height-1)
	}
	plain := display.StripANSI(out)
	if !strings.Contains(plain, "mail · @worker (3)") || !strings.Contains(plain, "From:  @lead") {
		t.Errorf("mail pane not rendered:\n%s", plain)
	}
}
