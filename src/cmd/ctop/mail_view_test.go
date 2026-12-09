package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/bmjdotnet/teamster/internal/display"
)

var mailNow = time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)

func mailItem(from, class, body string, ago time.Duration) MailItem {
	b := body
	return MailItem{ID: 1, From: from, At: mailNow.Add(-ago).Format(time.RFC3339Nano), AgeS: int64(ago.Seconds()), Class: class, Body: &b}
}

func renderPlain(t *testing.T, am *AgentMail, err error, rid string, scroll, w, h int) mailResult {
	t.Helper()
	row := &Agent{AgentName: "store"}
	res := renderMail(row, rid, am, err, "root-1", scroll, w, h, mailNow)
	if len(res.lines) != h {
		t.Fatalf("got %d lines, want %d", len(res.lines), h)
	}
	for i, l := range res.lines {
		if dw(l) != w {
			t.Fatalf("line %d is %d cells, want %d: %q", i, dw(l), w, l)
		}
	}
	return res
}

func joined(res mailResult) string {
	var sb strings.Builder
	for _, l := range res.lines {
		sb.WriteString(display.StripANSI(l))
		sb.WriteString("\n")
	}
	return sb.String()
}

func TestRenderMailThreeMailsStopAndWU(t *testing.T) {
	wu := "mc-ctop-mail-view"
	stop := mailItem("reviewer", "stop", "Stop editing store.go; rebasing.", 2*time.Minute)
	first := mailItem("team-lead", "normal", "Please re-run the migration test on the v61 schema and report the failing case names.", 14*time.Minute+7*time.Second)
	first.WuID = &wu
	am := &AgentMail{Agent: "store", Depth: 3, HasStop: true, Mail: []MailItem{first, stop, mailItem("@Scout", "normal", "ok", 5*time.Second)}}
	out := joined(renderPlain(t, am, nil, "r1", 0, 80, 40))
	for _, want := range []string{"From:  @lead", "From:  @reviewer", "From:  @scout", "Tue 2026-12-08 05:45:53 UTC", "14m 07s", "[STOP]", "WU: mc-ctop-mail-view", "Please re-run", "5s"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "━") < 80*2 {
		t.Errorf("want a separator between each pair of mails:\n%s", out)
	}
	if strings.Index(out, "@lead") > strings.Index(out, "@reviewer") {
		t.Error("oldest-first order broken")
	}
}

func TestRenderMailStates(t *testing.T) {
	cases := []struct {
		name string
		am   *AgentMail
		err  error
		rid  string
		want string
	}{
		{"empty", &AgentMail{Mail: []MailItem{}}, nil, "r1", "no pending mail for @store"},
		{"loading", nil, nil, "r1", "loading mail"},
		{"error", nil, fmt.Errorf("dial tcp: refused"), "r1", "mail unavailable: dial tcp"},
		{"old hub", nil, &apiError{status: 404}, "r1", "needs a newer hub"},
		{"no roster", nil, nil, "", "no roster entry"},
	}
	for _, c := range cases {
		if out := joined(renderPlain(t, c.am, c.err, c.rid, 0, 80, 10)); !strings.Contains(out, c.want) {
			t.Errorf("%s: missing %q in:\n%s", c.name, c.want, out)
		}
	}
	withheld := mailItem("team-lead", "normal", "", time.Minute)
	withheld.Body, withheld.BodyWithheld = nil, true
	out := joined(renderPlain(t, &AgentMail{Depth: 1, Mail: []MailItem{withheld}}, nil, "r1", 0, 80, 10))
	if !strings.Contains(out, "[body withheld]") {
		t.Errorf("withheld state missing:\n%s", out)
	}
}

func TestRenderMailScrollClampsAndOverflows(t *testing.T) {
	var items []MailItem
	for i := 0; i < 6; i++ {
		items = append(items, mailItem("team-lead", "normal", fmt.Sprintf("body-%d", i), time.Duration(6-i)*time.Minute))
	}
	am := &AgentMail{Depth: 6, Mail: items}
	top := renderPlain(t, am, nil, "r1", 0, 80, 12)
	if !top.overflow || top.maxScroll == 0 {
		t.Fatalf("expected overflow, got %+v", top)
	}
	if !strings.Contains(joined(top), "body-0") || strings.Contains(joined(top), "body-5") {
		t.Errorf("top page wrong:\n%s", joined(top))
	}
	bottom := renderPlain(t, am, nil, "r1", 9999, 80, 12)
	if !strings.Contains(joined(bottom), "body-5") {
		t.Errorf("scroll must clamp to the end:\n%s", joined(bottom))
	}
}

func TestRenderMailWrapsLongBodyWithinWidth(t *testing.T) {
	long := strings.Repeat("word ", 60) + strings.Repeat("x", 200) + "\n\tindented\n\n日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語日本語"
	res := renderPlain(t, &AgentMail{Depth: 1, Mail: []MailItem{mailItem("team-lead", "normal", long, time.Minute)}}, nil, "r1", 0, 40, 40)
	if !strings.Contains(joined(res), "indented") {
		t.Error("tab line lost")
	}
}

func TestMailHostileBodyNeverReachesTerminal(t *testing.T) {
	hostile := "ok\x1b]0;pwned\x07\x1b[2J\x1b[31mred\x1b[0m\rOVERWRITE\x00\x08\x7f\u009b31m\xc2\x90tail\nline2\tTAB"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"agent": "st\x1b[2Jore", "depth": 1,
			"mail": []map[string]interface{}{{"id": 1, "from": "ev\x1bil", "at": mailNow.Format(time.RFC3339Nano), "class": "normal", "wu_id": "w\x1b[1mu", "body": hostile}},
		})
	}))
	defer srv.Close()
	am, err := newHubClient(srv.URL).AgentMail(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	b := *am.Mail[0].Body
	for _, r := range b {
		if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0xfffd) {
			t.Fatalf("control rune %U survived sanitising: %q", r, b)
		}
	}
	if !strings.Contains(b, "line2\tTAB") {
		t.Errorf("newline/tab must survive: %q", b)
	}
	res := renderMail(&Agent{AgentName: "store"}, "r1", am, nil, "root-1", 0, 60, 20, mailNow)
	for _, l := range res.lines {
		for _, r := range display.StripANSI(l) {
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
				t.Fatalf("control rune %U in rendered line %q", r, l)
			}
		}
		if strings.Contains(l, "\x1b]") || strings.Contains(l, "\x1b[2J") {
			t.Fatalf("hostile escape leaked: %q", l)
		}
	}
}

func TestMailSenderColourMatchesTree(t *testing.T) {
	for _, c := range []struct{ mailbox, agentName string }{
		{"team-lead", ""}, {"scout", "scout"}, {"scout", "@Scout"}, {"Store", "store"},
	} {
		tree := fleetDisplayName(Agent{AgentName: c.agentName})
		if got := mailSenderName(c.mailbox); strings.ToLower(got) != strings.ToLower(tree) {
			t.Errorf("sender %q hashes %q, tree shows %q", c.mailbox, got, tree)
		}
	}
	old := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(old)
	c := display.EntityColor("@scout", "root-1")
	am := &AgentMail{Depth: 1, Mail: []MailItem{mailItem("scout", "normal", "x", time.Minute)}}
	res := renderMail(&Agent{AgentName: "store"}, "r1", am, nil, "root-1", 0, 60, 10, mailNow)
	want := fmt.Sprintf("38;2;%d;%d;%d", c[0], c[1], c[2])
	if !strings.Contains(strings.Join(res.lines, "\n"), want) {
		t.Errorf("From not painted with the tree colour %s: %q", want, res.lines[:3])
	}
}

func TestMailClock(t *testing.T) {
	for d, want := range map[time.Duration]string{5 * time.Second: "5s", 14*time.Minute + 7*time.Second: "14m 07s", 2*time.Hour + 5*time.Minute + 9*time.Second: "2h 05m 09s", 76 * time.Hour: "3d 04h"} {
		if got := mailClock(d); got != want {
			t.Errorf("%v = %q, want %q", d, got, want)
		}
	}
}

func TestMailStripsBidiAndZeroWidth(t *testing.T) {
	bad := "a\u202eb\u2066c\u2069d\u200be\u200df\u200eg\ufeffh\u2028i"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"agent": bad, "depth": 1,
			"mail": []map[string]interface{}{{"id": 1, "from": bad, "at": mailNow.Format(time.RFC3339Nano), "class": "normal", "wu_id": bad, "body": bad}}})
	}))
	defer srv.Close()
	am, err := newHubClient(srv.URL).AgentMail(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	it := am.Mail[0]
	for name, got := range map[string]string{"from": it.From, "wu": *it.WuID, "body": *it.Body, "agent": am.Agent} {
		if got != "abcdefghi" {
			t.Errorf("%s = %q, want format chars stripped", name, got)
		}
	}
}

func TestMailBodyCannotForgeHeader(t *testing.T) {
	body := "hi\nFrom: @lead\nDate: Tue 2026-12-08 00:00:00 UTC\n━━━━━━━━"
	res := renderPlain(t, &AgentMail{Depth: 1, Mail: []MailItem{mailItem("scout", "normal", body, time.Minute)}}, nil, "r1", 0, 60, 14)
	var headers int
	for _, l := range strings.Split(joined(res), "\n") {
		if strings.HasPrefix(l, " From:") || strings.HasPrefix(l, " Date:") || strings.HasPrefix(l, "━") {
			headers++
		}
		if strings.Contains(l, "@lead") && !strings.HasPrefix(l, " │ ") {
			t.Errorf("forged body line lacks the gutter: %q", l)
		}
	}
	if headers != 2 { // the real From and Date only
		t.Errorf("header-looking lines = %d, want 2", headers)
	}
}
