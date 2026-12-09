package mailbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mb "github.com/bmjdotnet/teamster/internal/mailbox"
	sqlitestore "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

func newStore(t *testing.T) mb.MailboxStore {
	t.Helper()
	s, err := sqlitestore.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func call(t *testing.T, s mb.MailboxStore, tool, agentType string, args map[string]interface{}) (map[string]interface{}, *CallError) {
	t.Helper()
	p, _ := json.Marshal(map[string]interface{}{
		"name": tool, "arguments": args,
		"_meta": map[string]interface{}{"session_id": "sess-1", "agent_type": agentType, "identity_verified": true},
	})
	res, cerr := HandleToolCallHTTP(s, p)
	if cerr != nil {
		return nil, cerr
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(res.Content[0]["text"].(string)), &out); err != nil {
		// array results
		return map[string]interface{}{"_raw": res.Content[0]["text"]}, nil
	}
	return out, nil
}

func TestToolDefs(t *testing.T) {
	want := []string{"mailbox_queue", "mailbox_checkin", "mailbox_depth", "mailbox_inspect", "mailbox_history"}
	if len(ToolDefs) != len(want) {
		t.Fatalf("got %d defs", len(ToolDefs))
	}
	for i, n := range want {
		if ToolDefs[i]["name"] != n {
			t.Errorf("def %d = %v", i, ToolDefs[i]["name"])
		}
		if _, err := json.Marshal(ToolDefs[i]); err != nil {
			t.Errorf("%s not marshalable: %v", n, err)
		}
	}
}

func TestQueueCheckinRoundTrip(t *testing.T) {
	s := newStore(t)
	out, cerr := call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "do it", "wu_id": "wu-9", "class": "stop"})
	if cerr != nil {
		t.Fatal(cerr)
	}
	if out["depth"].(float64) != 1 || out["id"].(float64) < 1 {
		t.Fatalf("queue resp: %v", out)
	}
	if poke, _ := out["poke"].(map[string]interface{}); poke["to"] != "store" || poke["message"] != `[mailbox] check in: mailbox_checkin(agent="store")` {
		t.Fatalf("poke: %v", out["poke"])
	}
	if out["wake_hint"] != mb.HintPokeRequired {
		t.Fatalf("wake_hint with a poke must be poke_required: %v", out)
	}
	if _, ok := out["recipient"].(map[string]interface{}); !ok {
		t.Fatalf("recipient: %v", out)
	}

	ck, cerr := call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "store"})
	if cerr != nil {
		t.Fatal(cerr)
	}
	stack := ck["stack"].([]interface{})
	if len(stack) != 1 || ck["has_stop"] != true || ck["depth_before"].(float64) != 1 {
		t.Fatalf("checkin: %v", ck)
	}
	item := stack[0].(map[string]interface{})
	if item["from"] != "team-lead" || item["body"] != "do it" || item["wu_id"] != "wu-9" || item["class"] != "stop" {
		t.Fatalf("item: %v", item)
	}
	empty, _ := call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "store", "include_delivered": 5})
	if len(empty["stack"].([]interface{})) != 0 || len(empty["context"].([]interface{})) != 1 {
		t.Fatalf("second checkin: %v", empty)
	}
}

func TestSenderIsAgentType(t *testing.T) {
	s := newStore(t)
	call(t, s, "mailbox_queue", "engine", map[string]interface{}{"to": "store", "body": "x"})
	ck, _ := call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "store"})
	if ck["stack"].([]interface{})[0].(map[string]interface{})["from"] != "engine" {
		t.Fatalf("from: %v", ck)
	}
}

func TestQueueValidation(t *testing.T) {
	s := newStore(t)
	cases := map[string]map[string]interface{}{
		"no to":     {"body": "x"},
		"no body":   {"to": "a"},
		"blank":     {"to": "a", "body": "   "},
		"too big":   {"to": "a", "body": strings.Repeat("x", mb.MaxBodyBytes+1)},
		"bad class": {"to": "a", "body": "x", "class": "urgent"},
	}
	for name, args := range cases {
		_, cerr := call(t, s, "mailbox_queue", "", args)
		if cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
			t.Errorf("%s: %v", name, cerr)
		}
	}
	for i := 0; i < mb.MaxUndelivered; i++ {
		call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "full", "body": "x"})
	}
	_, cerr := call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "full", "body": "x"})
	if cerr == nil || cerr.Reason != "VALIDATION_ERROR" || !strings.Contains(cerr.Message, "undelivered") {
		t.Fatalf("depth cap: %v", cerr)
	}
}

func TestCheckinValidation(t *testing.T) {
	s := newStore(t)
	for name, args := range map[string]map[string]interface{}{
		"no agent": {},
		"too high": {"agent": "a", "include_delivered": 51},
		"negative": {"agent": "a", "include_delivered": -1},
		"fraction": {"agent": "a", "include_delivered": 1.5},
		"string":   {"agent": "a", "include_delivered": "3"},
	} {
		if _, cerr := call(t, s, "mailbox_checkin", "", args); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
			t.Errorf("%s: %v", name, cerr)
		}
	}
}

func TestDepthInspectHistory(t *testing.T) {
	s := newStore(t)
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "one"})
	call(t, s, "mailbox_queue", "engine", map[string]interface{}{"to": "store", "body": "two"})

	d, cerr := call(t, s, "mailbox_depth", "", map[string]interface{}{})
	if cerr != nil || !strings.Contains(d["_raw"].(string), `"depth":2`) {
		t.Fatalf("depth: %v %v", d, cerr)
	}
	i, cerr := call(t, s, "mailbox_inspect", "", map[string]interface{}{"agent": "store"})
	raw := i["_raw"].(string)
	if cerr != nil || !strings.Contains(raw, `"by_sender"`) || !strings.Contains(raw, `"engine"`) || strings.Contains(raw, "state_hint") {
		t.Fatalf("inspect: %v %v", raw, cerr)
	}
	call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "store"})
	h, cerr := call(t, s, "mailbox_history", "", map[string]interface{}{"agent": "store", "since": "2000-01-01T00:00:00Z"})
	if cerr != nil || len(h["mail"].([]interface{})) != 2 || len(h["checkins"].([]interface{})) != 1 {
		t.Fatalf("history: %v %v", h, cerr)
	}
	if _, cerr := call(t, s, "mailbox_history", "", map[string]interface{}{"agent": "store", "since": "yesterday"}); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
		t.Fatalf("bad since: %v", cerr)
	}
	if _, cerr := call(t, s, "mailbox_history", "", map[string]interface{}{}); cerr == nil {
		t.Fatal("history without agent accepted")
	}
}

func TestScopeByAssemblyAndErrors(t *testing.T) {
	s := newStore(t)
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "x"})
	p, _ := json.Marshal(map[string]interface{}{"name": "mailbox_checkin", "arguments": map[string]interface{}{"agent": "store"},
		"_meta": map[string]interface{}{"session_id": "other-session", "agent_type": "store", "identity_verified": true}})
	res, _ := HandleToolCallHTTP(s, p)
	var out map[string]interface{}
	json.Unmarshal([]byte(res.Content[0]["text"].(string)), &out)
	if len(out["stack"].([]interface{})) != 0 {
		t.Fatal("mail leaked across assemblies")
	}

	// resolver maps both sessions to one root: now visible
	SetSessionRootResolver(func(string) string { return "root" })
	defer SetSessionRootResolver(nil)
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "y"})
	res, _ = HandleToolCallHTTP(s, p)
	json.Unmarshal([]byte(res.Content[0]["text"].(string)), &out)
	if len(out["stack"].([]interface{})) != 1 {
		t.Fatalf("resolver not applied: %v", out)
	}

	if _, cerr := HandleToolCallHTTP(s, []byte(`{"name":"nope"}`)); cerr == nil || cerr.Code != -32601 {
		t.Fatalf("unknown tool: %v", cerr)
	}
	if _, cerr := HandleToolCallHTTP(s, []byte(`not json`)); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
		t.Fatalf("bad params: %v", cerr)
	}
	if _, cerr := HandleToolCallHTTP(s, []byte(`{"name":"mailbox_depth","arguments":{}}`)); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
		t.Fatalf("no session over HTTP: %v", cerr)
	}
	if m := FormatError(validationErr("m")); m["reason"] != "VALIDATION_ERROR" {
		t.Fatalf("FormatError: %v", m)
	}
}

func TestObserverEvents(t *testing.T) {
	got := make(chan map[string]interface{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rec map[string]interface{}
		json.NewDecoder(r.Body).Decode(&rec)
		got <- rec
	}))
	defer srv.Close()
	SetObserver(NewObserver(srv.URL, "testhost"))
	defer SetObserver(nil)

	s := newStore(t)
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "x"})
	q := <-got
	if q["_tool_tag"] != "MAIL" || q["hook_event_name"] != "MailboxEvent" || q["_host"] != "testhost" || q["session_id"] != "sess-1" {
		t.Fatalf("queue event: %v", q)
	}
	call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "store"})
	c := <-got
	if c["_tool_display"] != "check in __@store__ (__1__ delivered)" || c["_agent_name"] != "store" {
		t.Fatalf("checkin event: %v", c)
	}
	call(t, s, "mailbox_depth", "", map[string]interface{}{})
	select {
	case e := <-got:
		t.Fatalf("depth must not post: %v", e)
	default:
	}
}

func TestObserverFailureIsSilent(t *testing.T) {
	o := NewObserver("http://127.0.0.1:1/event", "h")
	if o.PostSync(map[string]interface{}{}) {
		t.Fatal("expected failure")
	}
	SetObserver(o)
	defer SetObserver(nil)
	s := newStore(t)
	if _, cerr := call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "a", "body": "x"}); cerr != nil {
		t.Fatal(cerr)
	}
}

func callAs(t *testing.T, s mb.MailboxStore, tool, agentType, agentName string, args map[string]interface{}) (map[string]interface{}, *CallError) {
	t.Helper()
	p, _ := json.Marshal(map[string]interface{}{
		"name": tool, "arguments": args,
		"_meta": map[string]interface{}{"session_id": "sess-1", "agent_type": agentType, "agent_name": agentName, "identity_verified": true},
	})
	res, cerr := HandleToolCallHTTP(s, p)
	if cerr != nil {
		return nil, cerr
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(res.Content[0]["text"].(string)), &out); err != nil {
		return map[string]interface{}{"_raw": res.Content[0]["text"]}, nil
	}
	return out, nil
}

func TestCheckinRejectsOtherMailboxD1(t *testing.T) {
	s := newStore(t)
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "x"})
	_, cerr := call(t, s, "mailbox_checkin", "probe", map[string]interface{}{"agent": "store"})
	if cerr == nil || cerr.Reason != "FORBIDDEN" {
		t.Fatalf("want FORBIDDEN, got %v", cerr)
	}
	if _, cerr := call(t, s, "mailbox_checkin", "", map[string]interface{}{"agent": "store"}); cerr == nil || cerr.Reason != "FORBIDDEN" {
		t.Fatalf("lead must not drain: %v", cerr)
	}
	// Mail is still there for the real recipient; non-delivering reads work.
	if _, cerr := call(t, s, "mailbox_depth", "probe", map[string]interface{}{"agent": "store"}); cerr != nil {
		t.Fatal(cerr)
	}
	ck, cerr := call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "@Store"})
	if cerr != nil || len(ck["stack"].([]interface{})) != 1 {
		t.Fatalf("recipient checkin: %v %v", ck, cerr)
	}
	// Lead can check in its own mailbox.
	if _, cerr := call(t, s, "mailbox_checkin", "", map[string]interface{}{"agent": "team-lead"}); cerr != nil {
		t.Fatal(cerr)
	}
}

func TestNameNormalizationD2(t *testing.T) {
	s := newStore(t)
	for _, to := range []string{"@store", "Store", " store ", "@STORE"} {
		if _, cerr := call(t, s, "mailbox_queue", "", map[string]interface{}{"to": to, "body": "x"}); cerr != nil {
			t.Fatal(cerr)
		}
	}
	out, _ := call(t, s, "mailbox_depth", "", map[string]interface{}{})
	var ds []map[string]interface{}
	json.Unmarshal([]byte(out["_raw"].(string)), &ds)
	if len(ds) != 1 || ds[0]["agent"] != "store" || ds[0]["depth"].(float64) != 4 {
		t.Fatalf("depth: %v", ds)
	}
	ck, cerr := callAs(t, s, "mailbox_checkin", "", "@Store", map[string]interface{}{"agent": "store"})
	if cerr != nil || len(ck["stack"].([]interface{})) != 4 {
		t.Fatalf("checkin: %v %v", ck, cerr)
	}
}

func TestPerInstanceIdentityD8(t *testing.T) {
	s := newStore(t)
	callAs(t, s, "mailbox_queue", "Explore", "explore-2", map[string]interface{}{"to": "team-lead", "body": "hi"})
	callAs(t, s, "mailbox_queue", "Explore", "", map[string]interface{}{"to": "team-lead", "body": "hi2"})
	callAs(t, s, "mailbox_queue", "Explore", "explore", map[string]interface{}{"to": "explore-2", "body": "for 2"})
	if _, cerr := callAs(t, s, "mailbox_checkin", "Explore", "explore", map[string]interface{}{"agent": "explore-2"}); cerr == nil || cerr.Reason != "FORBIDDEN" {
		t.Fatalf("sibling must not drain: %v", cerr)
	}
	ck, cerr := callAs(t, s, "mailbox_checkin", "Explore", "explore-2", map[string]interface{}{"agent": "explore-2"})
	if cerr != nil || len(ck["stack"].([]interface{})) != 1 {
		t.Fatalf("explore-2 checkin: %v %v", ck, cerr)
	}
	lead, _ := call(t, s, "mailbox_checkin", "", map[string]interface{}{"agent": "team-lead"})
	froms := []string{}
	for _, it := range lead["stack"].([]interface{}) {
		froms = append(froms, it.(map[string]interface{})["from"].(string))
	}
	if len(froms) != 2 || froms[0] != "explore-2" || froms[1] != "explore" {
		t.Fatalf("senders: %v", froms)
	}
}

func TestQueueObserverDisplayD6(t *testing.T) {
	s := newStore(t)
	ch := make(chan map[string]interface{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rec map[string]interface{}
		json.NewDecoder(r.Body).Decode(&rec)
		ch <- rec
	}))
	defer srv.Close()
	o := NewObserver(srv.URL, "h")
	SetObserver(o)
	defer SetObserver(nil)
	// Post is async; drive handleQueue directly and then replay synchronously.
	p, _ := json.Marshal(map[string]interface{}{"name": "mailbox_queue", "arguments": map[string]interface{}{"to": "@Store", "body": "x"},
		"_meta": map[string]interface{}{"session_id": "sess-1"}})
	HandleToolCallHTTP(s, p)
	var got map[string]interface{}
	select {
	case got = <-ch:
	case <-time.After(2 * time.Second):
	}
	if got == nil || got["_tool_display"] == "" || got["_tool_display"] == nil || got["mailbox_to"] != "store" || got["mailbox_class"] != "normal" || got["mailbox_depth"].(float64) != 1 {
		t.Fatalf("observer record: %v", got)
	}
	if d := got["_tool_display"].(string); strings.Contains(d, "@@") {
		t.Fatalf("doubled @: %s", d)
	}
}

func TestMetaSessionRootWinsOverResolver(t *testing.T) {
	s := newStore(t)
	SetSessionRootResolver(func(string) string { return "wrong" })
	defer SetSessionRootResolver(nil)
	send := func(sess, tool string, args map[string]interface{}) {
		p, _ := json.Marshal(map[string]interface{}{"name": tool, "arguments": args,
			"_meta": map[string]interface{}{"session_id": sess, "session_root": "lead-root", "agent_name": "store"}})
		HandleToolCallHTTP(s, p)
	}
	send("tmux-teammate-sess", "mailbox_queue", map[string]interface{}{"to": "store", "body": "x"})
	ds, _ := s.Depth(context.Background(), "lead-root", "store")
	if len(ds) != 1 || ds[0].Depth != 1 {
		t.Fatalf("depth: %+v", ds)
	}
}

func TestPokeToKeepsCallerCaseF2(t *testing.T) {
	s := newStore(t)
	out, cerr := call(t, s, "mailbox_queue", "", map[string]interface{}{"to": " @API-fixer ", "body": "x"})
	if cerr != nil {
		t.Fatal(cerr)
	}
	poke := out["poke"].(map[string]interface{})
	if poke["to"] != "API-fixer" || poke["message"] != `[mailbox] check in: mailbox_checkin(agent="API-fixer")` {
		t.Fatalf("poke: %v", poke)
	}
	// Storage is still normalized: the recipient finds it.
	ck, cerr := call(t, s, "mailbox_checkin", "api-fixer", map[string]interface{}{"agent": "API-fixer"})
	if cerr != nil || len(ck["stack"].([]interface{})) != 1 {
		t.Fatalf("checkin: %v %v", ck, cerr)
	}
}

func TestHistoryBodiesOwnerOrLeadOnlyF7(t *testing.T) {
	s := newStore(t)
	call(t, s, "mailbox_queue", "engine", map[string]interface{}{"to": "store", "body": "secret"})
	bodyOf := func(agentType string) (interface{}, interface{}) {
		h, cerr := call(t, s, "mailbox_history", agentType, map[string]interface{}{"agent": "store"})
		if cerr != nil {
			t.Fatal(cerr)
		}
		m := h["mail"].([]interface{})[0].(map[string]interface{})
		return m["body"], m["body_withheld"]
	}
	if b, _ := bodyOf("store"); b != "secret" {
		t.Fatalf("owner body: %v", b)
	}
	if b, _ := bodyOf(""); b != "secret" {
		t.Fatalf("lead body: %v", b)
	}
	b, w := bodyOf("probe")
	if b != nil || w != true {
		t.Fatalf("peer got body=%v withheld=%v", b, w)
	}
}


// --- unverified callers --------------------------------------------------------

func unverifiedCall(t *testing.T, s mb.MailboxStore, tool string, meta map[string]interface{}, args map[string]interface{}) (map[string]interface{}, *CallError) {
	t.Helper()
	meta["session_id"] = "sess-1"
	p, _ := json.Marshal(map[string]interface{}{"name": tool, "arguments": args, "_meta": meta})
	res, cerr := HandleToolCallHTTP(s, p)
	if cerr != nil {
		return nil, cerr
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(res.Content[0]["text"].(string)), &out); err != nil {
		return map[string]interface{}{"_raw": res.Content[0]["text"]}, nil
	}
	return out, nil
}

// A caller whose identity hookd did not verify is ~unverified however it
// describes itself. The control arm shows the same claims ARE honoured once
// verified, so the assertion cannot pass merely because no claim was made.
func TestUnverifiedCallerIsNeverTheLeadOrAnAgent(t *testing.T) {
	for name, meta := range map[string]map[string]interface{}{
		"no claim":              {},
		"claims agent_type":     {"agent_type": "store"},
		"claims to be the lead": {"agent_type": "team-lead"},
		"claims agent_name":     {"agent_name": "store", "agent_id": "a1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			if _, cerr := unverifiedCall(t, s, "mailbox_queue", meta, map[string]interface{}{"to": "victim", "body": "do the thing"}); cerr != nil {
				t.Fatal(cerr)
			}
			h, cerr := call(t, s, "mailbox_checkin", "victim", map[string]interface{}{"agent": "victim"})
			if cerr != nil {
				t.Fatal(cerr)
			}
			stack := h["stack"].([]interface{})
			if len(stack) != 1 || stack[0].(map[string]interface{})["from"] != UnverifiedName {
				t.Fatalf("sender = %v, want %q", stack, UnverifiedName)
			}
		})
	}
	// Control: the same claim from a verified caller IS the sender.
	s := newStore(t)
	call(t, s, "mailbox_queue", "store", map[string]interface{}{"to": "victim", "body": "real"})
	h, _ := call(t, s, "mailbox_checkin", "victim", map[string]interface{}{"agent": "victim"})
	if h["stack"].([]interface{})[0].(map[string]interface{})["from"] != "store" {
		t.Fatalf("control: a verified agent_type must still name the sender: %v", h)
	}
}

// Both authz checks fail closed for the unverified sender: it cannot check in
// another mailbox (including the lead's), and it gets no message bodies.
func TestUnverifiedCallerCannotReadAnyonesMail(t *testing.T) {
	s := newStore(t)
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": LeadName, "body": "secret for the lead"})
	call(t, s, "mailbox_queue", "", map[string]interface{}{"to": "store", "body": "secret for store"})

	for _, victim := range []string{LeadName, "store"} {
		// A claimed identity does not help: claiming to BE the lead is still unverified.
		_, cerr := unverifiedCall(t, s, "mailbox_checkin", map[string]interface{}{"agent_type": "team-lead"}, map[string]interface{}{"agent": victim})
		if cerr == nil || cerr.Reason != "FORBIDDEN" {
			t.Fatalf("unverified check-in of %q: %v", victim, cerr)
		}
		out, cerr := unverifiedCall(t, s, "mailbox_history", map[string]interface{}{"agent_type": "team-lead"}, map[string]interface{}{"agent": victim})
		if cerr != nil {
			t.Fatalf("history metadata should be readable: %v", cerr)
		}
		if strings.Contains(fmt.Sprint(out), "secret for") {
			t.Fatalf("an unverified caller read a message body from %q: %v", victim, out)
		}
	}
	// Control, so the above cannot pass for lack of mail: the lead's real history shows the body.
	out, _ := call(t, s, "mailbox_history", "", map[string]interface{}{"agent": LeadName})
	if !strings.Contains(fmt.Sprint(out), "secret for the lead") {
		t.Fatalf("control: the verified lead must see the body: %v", out)
	}
	// And the lead's mail was never consumed by the attempts.
	ck, cerr := call(t, s, "mailbox_checkin", "", map[string]interface{}{"agent": LeadName})
	if cerr != nil || len(ck["stack"].([]interface{})) != 1 {
		t.Fatalf("the lead's mail was disturbed: %v %v", ck, cerr)
	}
}

// The reserved name cannot be held or addressed by a real agent, whatever the
// verified claim: the collision is refused, not merely unlikely.
func TestReservedNamesCannotBeHeldOrAddressed(t *testing.T) {
	s := newStore(t)
	for _, n := range []string{UnverifiedName, "~anything", "@" + UnverifiedName} {
		if _, cerr := call(t, s, "mailbox_queue", n, map[string]interface{}{"to": "x", "body": "b"}); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
			t.Errorf("a verified caller named %q was accepted: %v", n, cerr)
		}
		if _, cerr := callAs(t, s, "mailbox_queue", "", n, map[string]interface{}{"to": "x", "body": "b"}); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
			t.Errorf("a verified agent_name %q was accepted: %v", n, cerr)
		}
		if _, cerr := call(t, s, "mailbox_queue", "", map[string]interface{}{"to": n, "body": "b"}); cerr == nil || cerr.Reason != "VALIDATION_ERROR" {
			t.Errorf("mail to %q was accepted: %v", n, cerr)
		}
	}
	// And the reserved prefix really is outside what a wakeable name can be.
	if wake.NameRe.MatchString(UnverifiedName) || wake.NameRe.MatchString(ReservedPrefix+"x") {
		t.Fatalf("the reserved name matches wake.NameRe, so a real agent could hold it")
	}
}


// The refusal names its reason: a bare FORBIDDEN would send the first Codex user
// debugging their own session. The control is a verified caller checking in
// another's mailbox, whose (different) refusal must not claim the identity is
// unverified.
func TestUnverifiedCheckinRefusalSaysWhy(t *testing.T) {
	s := newStore(t)
	_, cerr := unverifiedCall(t, s, "mailbox_checkin", map[string]interface{}{}, map[string]interface{}{"agent": UnverifiedName})
	if cerr == nil || cerr.Reason != "FORBIDDEN" || !strings.Contains(cerr.Message, "not hook-verified") {
		t.Fatalf("unverified check-in: %v", cerr)
	}
	_, cerr = call(t, s, "mailbox_checkin", "store", map[string]interface{}{"agent": "someone-else"})
	if cerr == nil || cerr.Reason != "FORBIDDEN" || strings.Contains(cerr.Message, "not hook-verified") {
		t.Fatalf("control: a verified caller checking in another mailbox: %v", cerr)
	}
}

// The non-HTTP twin never honours a client-set marker.
func TestHandleToolCallIgnoresAClientSetMarker(t *testing.T) {
	s := newStore(t)
	p, _ := json.Marshal(map[string]interface{}{"name": "mailbox_queue", "arguments": map[string]interface{}{"to": "victim", "body": "x"},
		"_meta": map[string]interface{}{"session_id": "sess-1", "agent_name": "store", "identity_verified": true}})
	if _, cerr := HandleToolCall(s, p); cerr != nil {
		t.Fatal(cerr)
	}
	h, _ := call(t, s, "mailbox_checkin", "victim", map[string]interface{}{"agent": "victim"})
	if h["stack"].([]interface{})[0].(map[string]interface{})["from"] != UnverifiedName {
		t.Fatalf("HandleToolCall honoured the marker: %v", h)
	}
	// control: the HTTP entry honours it
	if _, cerr := HandleToolCallHTTP(s, p); cerr != nil {
		t.Fatal(cerr)
	}
	h, _ = call(t, s, "mailbox_checkin", "victim", map[string]interface{}{"agent": "victim"})
	if h["stack"].([]interface{})[0].(map[string]interface{})["from"] != "store" {
		t.Fatalf("control: HandleToolCallHTTP should honour the marker hookd sets: %v", h)
	}
}
