package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

func newMailboxNudgeServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	ms, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	s.mailboxStore = ms
	return s
}

func sendMessageEvent(t *testing.T, s *Server, session, to, msg string) {
	t.Helper()
	body := map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "SendMessage", "session_id": session,
		"tool_input": map[string]interface{}{"to": to, "message": msg},
	}
	postRaw(t, s, body)
}

func TestMailboxPokeStamp(t *testing.T) {
	s := newMailboxNudgeServer(t)
	ctx := context.Background()
	poke := `[mailbox] check in: mailbox_checkin(agent="store")`

	sendMessageEvent(t, s, "S1", "store", "hello, unrelated")
	sendMessageEvent(t, s, "S1", "store", "please [mailbox] check in: mailbox_checkin(agent=\"store\") now")
	time.Sleep(100 * time.Millisecond)
	res, err := s.mailboxStore.Inspect(ctx, "S1", "store")
	if err == nil && len(res) > 0 && res[0].LastPokeAt != nil {
		t.Fatalf("non-poke messages must not stamp: %v", res[0].LastPokeAt)
	}

	sendMessageEvent(t, s, "S1", "@Store", "  "+poke+"\n")
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, err = s.mailboxStore.Inspect(ctx, "S1", "store")
		if err == nil && len(res) > 0 && res[0].LastPokeAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("poke did not stamp last_poke_at: %v %v", res, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func preToolUse(t *testing.T, s *Server, session, agentType string) string {
	t.Helper()
	body := map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Read", "session_id": session,
	}
	if agentType != "" {
		body["agent_type"] = agentType
	}
	resp := postRaw(t, s, body)
	msg, _ := resp["additionalContext"].(string)
	return msg
}

func TestMailboxNudge(t *testing.T) {
	s := newMailboxNudgeServer(t)
	ctx := context.Background()
	queue := func(to, class string) {
		if _, _, err := s.mailboxStore.Queue(ctx, &mailbox.Mail{SessionRoot: "S1", ToName: to, FromName: "x", Class: class, Body: "b"}); err != nil {
			t.Fatal(err)
		}
	}

	if m := preToolUse(t, s, "S1", ""); strings.Contains(m, "mailbox:") {
		t.Fatalf("depth 0 must not nudge: %q", m)
	}

	queue("team-lead", mailbox.ClassNormal)
	s.turnStates.StartTurn("S1", "")
	want := `mailbox: 1 item(s) waiting — call mailbox_checkin(agent="team-lead")`
	if m := preToolUse(t, s, "S1", ""); !strings.Contains(m, want) {
		t.Fatalf("lead nudge: got %q want %q", m, want)
	}
	time.Sleep(mailboxDepthThrottle + 50*time.Millisecond)
	if m := preToolUse(t, s, "S1", ""); strings.Contains(m, "mailbox:") {
		t.Fatalf("second nudge in the same turn: %q", m)
	}

	s.turnStates.StartTurn("S1", "")
	time.Sleep(10 * time.Millisecond)
	s.turnStates.StartTurn("S1", "")
	time.Sleep(mailboxDepthThrottle + 50*time.Millisecond)
	if m := preToolUse(t, s, "S1", ""); !strings.Contains(m, "1 item(s) waiting") {
		t.Fatalf("new turn should nudge again: %q", m)
	}

	queue("store", mailbox.ClassStop)
	s.turnStates.StartTurn("S1", "store")
	want = `mailbox: 1 item(s) waiting, including a STOP request — call mailbox_checkin(agent="store")`
	if m := preToolUse(t, s, "S1", "store"); !strings.Contains(m, want) {
		t.Fatalf("teammate nudge: got %q want %q", m, want)
	}
}

func postRaw(t *testing.T, s *Server, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	s.handleEvent(rec, httptest.NewRequest("POST", "/event", bytes.NewReader(b)))
	if rec.Code != 200 {
		t.Fatalf("event: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

type allPokeable struct{}

func (allPokeable) Pokeable(context.Context, string, string) (bool, error) { return true, nil }

func TestMailboxPokeSentRow(t *testing.T) {
	s := newMailboxNudgeServer(t)
	s.wakeEngine = wake.New(s.mailboxStore, allPokeable{}, wake.DefaultConfig())
	poke := `[mailbox] check in: mailbox_checkin(agent="store")`

	sendMessageEvent(t, s, "S1", "store", "unrelated chatter")
	sendMessageEvent(t, s, "S1", "store", poke)
	deadline := time.Now().Add(2 * time.Second)
	var rows []mailbox.WakeLogRow
	for {
		rows, _ = s.mailboxStore.WakeLog(context.Background(), "S1", "store", nil)
		if len(rows) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(rows) != 1 || rows[0].Trigger != mailbox.TriggerPoke || rows[0].Outcome != mailbox.OutcomePokeSent {
		t.Fatalf("want exactly one poke_sent row for the poke, got %+v", rows)
	}
}

func TestHasUnreadPokeExpires(t *testing.T) {
	s := newMailboxNudgeServer(t)
	ctx := context.Background()
	if err := s.mailboxStore.SetLastPokeAt(ctx, "L", "store", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !s.hasUnreadPoke(ctx, "L", "store") {
		t.Fatal("a one-minute-old poke with no check-in is outstanding")
	}
	if err := s.mailboxStore.SetLastPokeAt(ctx, "L", "store", time.Now().Add(-wake.DefaultConfig().PokeTTL-time.Second)); err != nil {
		t.Fatal(err)
	}
	if s.hasUnreadPoke(ctx, "L", "store") {
		t.Fatal("a poke older than PokeTTL must not be reported outstanding")
	}
}

func TestMailboxPokeStampIsExactPoke(t *testing.T) {
	s := newMailboxNudgeServer(t)
	s.wakeEngine = wake.New(s.mailboxStore, allPokeable{}, wake.DefaultConfig())
	ctx := context.Background()
	poke := func(name string) string { return `[mailbox] check in: mailbox_checkin(agent="` + name + `")` }
	stamped := func(to string) bool {
		res, err := s.mailboxStore.Inspect(ctx, "S1", to)
		return err == nil && len(res) > 0 && res[0].LastPokeAt != nil
	}
	waitStamped := func(to string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !stamped(to) {
			if time.Now().After(deadline) {
				t.Fatalf("poke to %s was not stamped", to)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	rows := func(to string) []mailbox.WakeLogRow {
		r, _ := s.mailboxStore.WakeLog(ctx, "S1", to, nil)
		return r
	}

	sendMessageEvent(t, s, "S1", "exact", poke("exact"))
	waitStamped("exact")

	sendMessageEvent(t, s, "S1", "@Norm", poke("Norm"))
	waitStamped("norm")

	sendMessageEvent(t, s, "S1", "victim", poke("someone-else"))
	deadline := time.Now().Add(2 * time.Second)
	for len(rows("victim")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if stamped("victim") {
		t.Fatal("a poke naming another agent must not stamp the recipient")
	}
	got := rows("victim")
	if len(got) != 1 || got[0].Outcome != mailbox.OutcomePokeMismatch || got[0].Detail != `named="someone-else"` {
		t.Fatalf("want one poke_mismatch row naming the other agent, got %+v", got)
	}

	sendMessageEvent(t, s, "S1", "upper", strings.ToUpper(poke("upper")))
	waitStamped("upper")

	sendMessageEvent(t, s, "S1", "drift", strings.Replace(poke("drift"), "] check", "]  check", 1))
	deadline = time.Now().Add(2 * time.Second)
	for len(rows("drift")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if stamped("drift") {
		t.Fatal("whitespace drift is not the exact poke: it must not stamp")
	}
	if got := rows("drift"); len(got) != 1 || got[0].Outcome != mailbox.OutcomePokeMismatch {
		t.Fatalf("drifted poke should be logged as a mismatch, got %+v", got)
	}

	sendMessageEvent(t, s, "S1", "decorated", poke("decorated")+" - fyi")
	time.Sleep(100 * time.Millisecond)
	if stamped("decorated") || len(rows("decorated")) != 0 {
		t.Fatalf("a decorated poke neither stamps nor logs: %+v", rows("decorated"))
	}
}
