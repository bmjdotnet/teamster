package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	mb "github.com/bmjdotnet/teamster/internal/mailbox"
	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
)

type mailResp struct {
	Agent   string `json:"agent"`
	Depth   int    `json:"depth"`
	HasStop bool   `json:"has_stop"`
	Mail    []struct {
		From         string  `json:"from"`
		Class        string  `json:"class"`
		Body         *string `json:"body"`
		BodyWithheld bool    `json:"body_withheld"`
	} `json:"mail"`
}

func mailServer(t *testing.T) (*Server, *mailboxsqlite.Store) {
	t.Helper()
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	seedHealthAPIAgent(t, ms, gs, "r-a", "sess-a", "@Scout", "t1", 10)
	seedHealthAPIAgent(t, ms, gs, "r-b", "sess-b", "scout", "t2", 10)
	mbs, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mbs.Close() })
	return &Server{obsStore: ms, gaugeStore: gs, mailboxStore: mbs}, mbs
}

func getMail(t *testing.T, s *Server, rosterID, remote string) (*httptest.ResponseRecorder, mailResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/health/api/agents/"+rosterID+"/mail", nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	newTestHealthMux(s).ServeHTTP(rec, req)
	var out mailResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	}
	return rec, out
}

func TestHealthAgentMail_OldestFirstUndeliveredOnlyAndReadOnly(t *testing.T) {
	s, mbs := mailServer(t)
	ctx := context.Background()
	q := func(root, from, class, body string) {
		if _, _, err := mbs.Queue(ctx, &mb.Mail{SessionRoot: root, ToName: "scout", FromName: from, Class: class, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	q("sess-a", "team-lead", mb.ClassNormal, "first")
	q("sess-a", "store", mb.ClassStop, "second")
	q("sess-a", "team-lead", mb.ClassNormal, "third")
	q("sess-b", "other", mb.ClassNormal, "other team")

	before, _ := mbs.Depth(ctx, "sess-a", "scout")
	rec, got := getMail(t, s, "r-a", "127.0.0.1:5555")
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if got.Depth != 3 || len(got.Mail) != 3 || !got.HasStop {
		t.Fatalf("depth=%d n=%d stop=%v", got.Depth, len(got.Mail), got.HasStop)
	}
	for i, want := range []string{"first", "second", "third"} {
		if b := got.Mail[i].Body; b == nil || *b != want {
			t.Errorf("mail[%d] body = %v, want %q", i, b, want)
		}
	}
	if got.Mail[1].Class != mb.ClassStop {
		t.Errorf("mail[1] class = %q", got.Mail[1].Class)
	}

	// Read-only pin: repeated reads leave depth unchanged and nothing delivered.
	getMail(t, s, "r-a", "127.0.0.1:5555")
	getMail(t, s, "r-a", "203.0.113.9:1")
	after, _ := mbs.Depth(ctx, "sess-a", "scout")
	if len(before) != 1 || len(after) != 1 || before[0].Depth != 3 || after[0].Depth != 3 {
		t.Fatalf("depth changed: before=%+v after=%+v", before, after)
	}
	hist, _ := mbs.History(ctx, "sess-a", "scout", nil)
	for _, it := range hist.Mail {
		if it.DeliveredAt != nil {
			t.Errorf("mail %d delivered_at set by a read", it.ID)
		}
	}
	if len(hist.Checkins) != 0 {
		t.Errorf("a read recorded %d check-ins", len(hist.Checkins))
	}

	// Delivered mail drops out of the list.
	if _, err := mbs.Checkin(ctx, "sess-a", "scout", 0); err != nil {
		t.Fatal(err)
	}
	_, got = getMail(t, s, "r-a", "127.0.0.1:5555")
	if got.Depth != 0 || len(got.Mail) != 0 {
		t.Errorf("after checkin depth=%d n=%d, want empty", got.Depth, len(got.Mail))
	}
}

func TestHealthAgentMail_RemoteCallerGetsNoBodies(t *testing.T) {
	s, mbs := mailServer(t)
	if _, _, err := mbs.Queue(context.Background(), &mb.Mail{SessionRoot: "sess-a", ToName: "scout", FromName: "team-lead", Class: mb.ClassNormal, Body: "SECRET-BODY"}); err != nil {
		t.Fatal(err)
	}
	rec, got := getMail(t, s, "r-a", "203.0.113.9:4000")
	if strings.Contains(rec.Body.String(), "SECRET-BODY") {
		t.Fatal("body leaked to a non-hub-local caller")
	}
	if len(got.Mail) != 1 || got.Mail[0].Body != nil || !got.Mail[0].BodyWithheld {
		t.Errorf("mail = %+v, want body null + body_withheld", got.Mail)
	}
}

func TestHealthAgentMail_UnknownRosterAndNoStore(t *testing.T) {
	s, _ := mailServer(t)
	if rec, _ := getMail(t, s, "nope", "127.0.0.1:1"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown roster status = %d, want 404", rec.Code)
	}
	s.mailboxStore = nil
	if rec, _ := getMail(t, s, "r-a", "127.0.0.1:1"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no store status = %d, want 503", rec.Code)
	}
}
