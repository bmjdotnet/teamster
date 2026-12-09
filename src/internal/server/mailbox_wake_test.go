package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
)

type fakeWaker struct {
	mu     sync.Mutex
	reach  string
	bound  []mailbox.WakeTarget
	woken  []mailbox.WakeTarget
	texts  []string
	verify bool
	werr   error
}

func (f *fakeWaker) Reach() string { return f.reach }
func (f *fakeWaker) Bind(_ context.Context, t *mailbox.WakeTarget) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t.PIDStartTime = 777
	f.bound = append(f.bound, *t)
	return nil
}
func (f *fakeWaker) Verify(context.Context, mailbox.WakeTarget) wake.VerifyResult {
	return wake.VerifyResult{OK: f.verify, Reason: "gone"}
}
func (f *fakeWaker) Wake(_ context.Context, t mailbox.WakeTarget, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.woken = append(f.woken, t)
	f.texts = append(f.texts, text)
	return f.werr
}
func (f *fakeWaker) wokenCount() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.woken) }

type wakeHarness struct {
	s  *Server
	ms mailbox.MailboxStore
	fw *fakeWaker
	cx *fakeWaker
}

func newWakeHarness(t *testing.T) *wakeHarness {
	t.Helper()
	s := newTestServer(t)
	ms, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	s.mailboxStore = ms
	fw := &fakeWaker{reach: mailbox.ReachSocket, verify: true}
	cx := &fakeWaker{reach: mailbox.ReachAppServer, verify: true}
	s.cfg.Mailbox.Wake = wake.DefaultConfig()
	s.wakeEngine = wake.New(ms, rosterDirectory{s}, s.cfg.Mailbox.Wake, fw, cx)
	mcpmailbox.SetWakeEngine(s.wakeEngine)
	t.Cleanup(func() { mcpmailbox.SetWakeEngine(nil) })
	return &wakeHarness{s: s, ms: ms, fw: fw, cx: cx}
}

func (h *wakeHarness) post(t *testing.T, remote string, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/event", bytes.NewReader(b))
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.s.handleEvent(rec, req)
	if rec.Code != 200 {
		t.Fatalf("event: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func (h *wakeHarness) local(t *testing.T, body map[string]interface{}) map[string]interface{} {
	return h.post(t, "127.0.0.1:5555", body)
}

func (h *wakeHarness) target(t *testing.T, root, name string) *mailbox.WakeTarget {
	t.Helper()
	wt, err := h.ms.GetWakeTarget(context.Background(), root, name)
	if errors.Is(err, mailbox.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func (h *wakeHarness) queue(t *testing.T, root, to, class string) map[string]interface{} {
	t.Helper()
	args := map[string]interface{}{"to": to, "body": "work"}
	if class != "" {
		args["class"] = class
	}
	out := mailboxRPC(t, h.s, "tools/call", map[string]interface{}{
		"name": "mailbox_queue", "arguments": args,
		"_meta": map[string]interface{}{"session_id": root, "agent_type": "sender"},
	})
	if out["error"] != nil {
		t.Fatalf("queue: %v", out)
	}
	text := out["result"].(map[string]interface{})["content"].([]interface{})[0].(map[string]interface{})["text"].(string)
	var resp map[string]interface{}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	return resp
}

func leadPrompt(session string, extra map[string]interface{}) map[string]interface{} {
	m := map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": session, "_claude_pid": 4242}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestWake_SubagentAndInProcessNeverOverwriteLead(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	lead := h.target(t, "L", "team-lead")
	if lead == nil || lead.PID != 4242 || lead.Reach != mailbox.ReachSocket || lead.PIDStartTime != 777 {
		t.Fatalf("lead target = %+v", lead)
	}
	before := *lead

	h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
		"agent_type": "Explore", "agent_id": "ag-1", "_claude_pid": 4242})
	h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
		"agent_type": "store", "agent_id": "ag-2", "_claude_pid": 4242, "_task_kind": "in_process_teammate"})
	h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
		"agent_id": "ag-3", "_claude_pid": 4242})

	after := h.target(t, "L", "team-lead")
	if after == nil || *after != before {
		t.Fatalf("lead row changed:\nbefore %+v\nafter  %+v", before, after)
	}
	for _, n := range []string{"explore", "store"} {
		got := h.target(t, "L", n)
		if got == nil || got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonInProcess || got.PID != 0 {
			t.Fatalf("row for %q = %+v, want unreachable/in_process with no pid", n, got)
		}
	}
	if got := h.target(t, "L", "general-purpose"); got != nil {
		t.Fatalf("unexpected row: %+v", got)
	}
	resp := h.queue(t, "L", "store", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != "in_process" {
		t.Fatalf("in-process queue = %v", resp)
	}
	if h.fw.wokenCount() != 0 {
		t.Fatal("in-process teammate must never be written to a socket")
	}
}

func TestWake_TeammateIdleAndTaskCompletedNeverRegisterOnLeadSocket(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	before := *h.target(t, "L", "team-lead")
	for _, ev := range []string{"TeammateIdle", "TaskCompleted"} {
		h.local(t, map[string]interface{}{"hook_event_name": ev, "session_id": "L", "teammate_name": "store", "_claude_pid": 4242})
	}
	if got := h.target(t, "L", "store"); got != nil {
		t.Fatalf("(L, store) row created from the lead's process: %+v", got)
	}
	if after := h.target(t, "L", "team-lead"); after == nil || *after != before {
		t.Fatalf("lead row changed: %+v -> %+v", before, after)
	}
	resp := h.queue(t, "L", "store", "")
	if resp["wake"] == "sent" || h.fw.wokenCount() != 0 {
		t.Fatalf("store must never be woken via the lead socket: %v", resp)
	}
}

func TestWake_RemoteEventNeverReplacesLiveLocalRow(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	h.post(t, "203.0.113.9:1", leadPrompt("L", map[string]interface{}{"_host": "elsewhere"}))
	after := h.target(t, "L", "team-lead")
	if after == nil || after.Reach != mailbox.ReachSocket || after.Reason != "" || after.PID != 4242 {
		t.Fatalf("remote event replaced the live local row: %+v", after)
	}
}

func TestWake_DisabledRegistersNothing(t *testing.T) {
	h := newWakeHarness(t)
	h.s.cfg.Mailbox.Wake.Enabled = false
	h.local(t, leadPrompt("L", nil))
	if got := h.target(t, "L", "team-lead"); got != nil {
		t.Fatalf("registered while disabled: %+v", got)
	}
}

func TestWake_UnmarkedStopNeverBlocks(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	h.s.turnStates.StartTurn("L", "")
	if _, _, err := h.ms.Queue(context.Background(), &mailbox.Mail{SessionRoot: "L", ToName: "team-lead", FromName: "x", Class: mailbox.ClassNormal, Body: "m"}); err != nil {
		t.Fatal(err)
	}
	resp := h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "stop_hook_active": false})
	if _, has := resp["decision"]; has {
		t.Fatalf("unmarked Stop must not block: %v", resp)
	}
	if !h.s.wakeEngine.Idle("L", "team-lead", time.Now()) || h.s.turnStates.IsProcessing("L", "") {
		t.Fatal("unmarked Stop must end the turn")
	}
	rows, _ := h.ms.WakeLog(context.Background(), "L", "team-lead", nil)
	for _, r := range rows {
		if r.Outcome == mailbox.OutcomeStopBlock {
			t.Fatalf("stop_block row logged for an unmarked Stop: %+v", r)
		}
	}
}

func TestWake_PaneStopResolvesToMailboxKey(t *testing.T) {
	h := newWakeHarness(t)
	pane := func(ev string) map[string]interface{} {
		return map[string]interface{}{"hook_event_name": ev, "session_id": "P1", "agent_type": "general-purpose",
			"_agent_name": "@store", "_agent_name_src": "argv", "_parent_session_id": "L", "_claude_pid": 5151}
	}
	h.local(t, pane("UserPromptSubmit"))
	now := time.Now()
	if h.s.wakeEngine.Idle("L", "store", now) {
		t.Fatal("pane teammate should be processing after UserPromptSubmit")
	}
	tg := h.target(t, "L", "store")
	if tg == nil || tg.Backend != BackendPane || tg.ParentSessionID != "L" || tg.PID != 5151 {
		t.Fatalf("pane target = %+v", tg)
	}
	h.local(t, pane("Stop"))
	if !h.s.wakeEngine.Idle("L", "store", time.Now()) {
		t.Fatal("pane Stop must end the turn under the mailbox key (L, store)")
	}
	if got := h.target(t, "L", "general-purpose"); got != nil {
		t.Fatalf("row under agent_type name: %+v", got)
	}
}

func TestWake_BlockedStopIsNotATurnEnd(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	h.s.turnStates.StartTurn("L", "")
	if _, _, err := h.ms.Queue(context.Background(), &mailbox.Mail{SessionRoot: "L", ToName: "team-lead", FromName: "x", Class: mailbox.ClassNormal, Body: "m"}); err != nil {
		t.Fatal(err)
	}

	resp := h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": false})
	if resp["decision"] != "block" || !strings.Contains(resp["reason"].(string), `mailbox_checkin(agent="team-lead")`) {
		t.Fatalf("first Stop resp = %v", resp)
	}
	if h.s.wakeEngine.Idle("L", "team-lead", time.Now()) {
		t.Fatal("blocked Stop must leave presence processing")
	}
	if !h.s.turnStates.IsProcessing("L", "") {
		t.Fatal("blocked Stop must not end the hookd turn state")
	}

	resp = h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": true})
	if resp["decision"] != nil {
		t.Fatalf("second Stop must not block: %v", resp)
	}
	if !h.s.wakeEngine.Idle("L", "team-lead", time.Now()) {
		t.Fatal("second Stop must end the turn")
	}
	if h.s.turnStates.IsProcessing("L", "") {
		t.Fatal("second Stop must end hookd turn state")
	}
}

func TestWake_PathNeverFromWire(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", map[string]interface{}{
		"_socket_path":                    "/tmp/evil.sock",
		"messagingSocketPath":             "/tmp/evil2.sock",
		"CLAUDE_CODE_MESSAGING_SOCKET":    "/tmp/evil3.sock",
		"CLAUDE_CODE_MESSAGING_TOKEN":     "tok-secret",
		"hook_event_name_unused_path_key": "/tmp/evil4",
	}))
	h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": true})
	resp := h.queue(t, "L", "team-lead", "")
	if resp["wake"] != "sent" {
		t.Fatalf("queue resp = %v", resp)
	}
	var all []mailbox.WakeTarget
	all = append(all, h.fw.bound...)
	all = append(all, h.fw.woken...)
	if len(all) == 0 {
		t.Fatal("waker never invoked")
	}
	raw, _ := json.Marshal(all)
	for _, bad := range []string{"evil", "tok-secret", ".sock"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("wire path/credential %q reached the waker: %s", bad, raw)
		}
	}
	if h.fw.woken[0].PID != 4242 {
		t.Fatalf("pid = %d", h.fw.woken[0].PID)
	}
}

func TestWake_HubLocal(t *testing.T) {
	h := newWakeHarness(t)
	h.s.localAddrs.lookup = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.9.8.7"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	cases := []struct {
		name, remote string
		host         interface{}
		want         bool
	}{
		{"loopback", "127.0.0.1:1", nil, true},
		{"loopback v6", "[::1]:1", nil, true},
		{"own host fqdn", "127.0.0.1:1", "testhost.example.net", true},
		{"foreign host", "127.0.0.1:1", "elsewhere", false},
		{"non-local addr", "203.0.113.9:1", nil, false},
		{"lan ip that is a local interface", "10.9.8.7:1", nil, true},
		{"other lan ip", "10.9.8.8:1", nil, false},
	}
	for _, c := range cases {
		data := map[string]interface{}{}
		if c.host != nil {
			data["_host"] = c.host
		}
		req := httptest.NewRequest("POST", "/event", nil)
		req.RemoteAddr = c.remote
		if got := h.s.hubLocal(req, data); got != c.want {
			t.Errorf("%s: hubLocal = %v, want %v", c.name, got, c.want)
		}
	}

	// A non-hub-local agent registers its full identity with Reach none: the
	// hub cannot reach the host, but the pid is valid THERE and is what a
	// host-side transport would consume. Reach none is the whole of the
	// behavioural contract; the identity is recorded, not acted on.
	h.post(t, "203.0.113.9:1", leadPrompt("R1", map[string]interface{}{"_host": "elsewhere"}))
	got := h.target(t, "R1", "team-lead")
	if got == nil || got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonHubNotLocal {
		t.Fatalf("remote target = %+v", got)
	}
	if got.PID != 4242 || got.SessionID != "R1" || got.Host != "elsewhere" {
		t.Fatalf("remote target lost the identity it was told: %+v", got)
	}
	h.post(t, "203.0.113.9:1", leadPrompt("R2", nil))
	if got := h.target(t, "R2", "team-lead"); got == nil || got.Reason != mailbox.ReasonHubNotLocal || got.PID != 4242 {
		t.Fatalf("non-local addr target = %+v", got)
	}
}

func TestWake_BypassPermissionsIsUnreachableWithPoke(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", map[string]interface{}{"permission_mode": "bypassPermissions"}))
	h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": true, "permission_mode": "bypassPermissions"})
	resp := h.queue(t, "L", "team-lead", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonBypass {
		t.Fatalf("resp = %v", resp)
	}
	if resp["poke"] == nil {
		t.Fatalf("pokeable recipient must get a poke: %v", resp)
	}
	if h.fw.wokenCount() != 0 {
		t.Fatal("bypass recipient must never be written to")
	}
}

func TestWake_UnregisteredNameGetsNoPoke(t *testing.T) {
	h := newWakeHarness(t)
	resp := h.queue(t, "L", "ghost", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != "not_registered" {
		t.Fatalf("resp = %v", resp)
	}
	if _, has := resp["poke"]; has {
		t.Fatalf("unknown name must not get a poke: %v", resp)
	}
}

func TestWake_QueueResponseGolden(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))

	busy := h.queue(t, "L", "team-lead", "")
	if busy["wake"] != "busy" {
		t.Fatalf("processing lead: %v", busy)
	}
	if _, has := busy["poke"]; has {
		t.Fatalf("busy must omit poke: %v", busy)
	}

	h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": true})
	sent := h.queue(t, "L", "team-lead", "")
	if sent["wake"] != "sent" || sent["wake_reason"] != "lead" {
		t.Fatalf("idle lead: %v", sent)
	}
	if _, has := sent["poke"]; has {
		t.Fatalf("sent must omit poke: %v", sent)
	}
	if len(h.fw.texts) != 1 || !strings.HasPrefix(h.fw.texts[0], "mailbox: ") {
		t.Fatalf("wake text = %v", h.fw.texts)
	}

	inflight := h.queue(t, "L", "team-lead", "")
	if inflight["wake"] != "in_flight" {
		t.Fatalf("second queue: %v", inflight)
	}

	un := h.queue(t, "L", "ghost", "")
	if un["wake"] != "unreachable" {
		t.Fatalf("ghost: %v", un)
	}
	for _, k := range []string{"id", "depth", "recipient", "wake", "wake_reason"} {
		if _, ok := sent[k]; !ok {
			t.Fatalf("response missing %q: %v", k, sent)
		}
	}
}

func TestWake_NoEngineIsLegacyShape(t *testing.T) {
	h := newWakeHarness(t)
	mcpmailbox.SetWakeEngine(nil)
	resp := h.queue(t, "L", "store", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != "channel_disabled" || resp["poke"] == nil {
		t.Fatalf("legacy resp = %v", resp)
	}
}

func TestWake_DepthShowsWakeState(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": true})
	h.queue(t, "L", "team-lead", "")
	out := mailboxRPC(t, h.s, "tools/call", map[string]interface{}{
		"name": "mailbox_depth", "arguments": map[string]interface{}{"agent": "team-lead"},
		"_meta": map[string]interface{}{"session_id": "L"},
	})
	text := out["result"].(map[string]interface{})["content"].([]interface{})[0].(map[string]interface{})["text"].(string)
	if !strings.Contains(text, `"wake":{"reach":"cc_socket"`) || !strings.Contains(text, `"in_flight":true`) {
		t.Fatalf("depth = %s", text)
	}
}

func TestWake_CodexPostToolUseNudgeOnlyForCodex(t *testing.T) {
	h := newWakeHarness(t)
	if _, _, err := h.ms.Queue(context.Background(), &mailbox.Mail{SessionRoot: "C1", ToName: "team-lead", FromName: "x", Class: mailbox.ClassNormal, Body: "m"}); err != nil {
		t.Fatal(err)
	}
	post := func(sess, rt string) string {
		ev := map[string]interface{}{"hook_event_name": "PostToolUse", "session_id": sess, "tool_name": "Bash"}
		if rt != "" {
			ev["_runtime"] = rt
		}
		ctx, _ := h.local(t, ev)["additionalContext"].(string)
		return ctx
	}
	if got := post("C1", ""); strings.Contains(got, "mailbox:") {
		t.Fatalf("CC PostToolUse must not nudge: %q", got)
	}
	pre := h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "C1", "tool_name": "Bash", "_runtime": "codex"})
	if ctx, _ := pre["additionalContext"].(string); strings.Contains(ctx, "mailbox:") {
		t.Fatalf("codex PreToolUse must not consume the nudge: %q", ctx)
	}
	if got := post("C1", "codex"); !strings.Contains(got, "mailbox: 1 item(s) waiting") {
		t.Fatalf("codex PostToolUse after PreToolUse must carry the nudge: %q", got)
	}
}

func TestWake_CodexRegistration(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": "thr-1", "_runtime": "codex"})
	tg := h.target(t, "thr-1", "team-lead")
	if tg == nil || tg.Reach != mailbox.ReachAppServer || tg.Runtime != mailbox.RuntimeCodex || tg.SessionID != "thr-1" {
		t.Fatalf("codex target = %+v", tg)
	}
	h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "thr-2", "_runtime": "codex", "agent_id": "sub-1", "tool_name": "Bash"})
	sub := h.target(t, "thr-2", "team-lead")
	if sub != nil {
		t.Fatalf("codex subagent must register nothing (it may share the parent's key): %+v", sub)
	}
	before := *h.target(t, "thr-1", "team-lead")
	h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "thr-1", "_runtime": "codex", "agent_id": "sub-2", "tool_name": "Bash"})
	if after := h.target(t, "thr-1", "team-lead"); after == nil || *after != before {
		t.Fatalf("codex subagent overwrote the parent row: %+v", after)
	}
}

type countingStore struct {
	mailbox.MailboxStore
	mu   sync.Mutex
	gets int
}

func (c *countingStore) GetWakeTarget(ctx context.Context, root, name string) (*mailbox.WakeTarget, error) {
	c.mu.Lock()
	c.gets++
	c.mu.Unlock()
	return c.MailboxStore.GetWakeTarget(ctx, root, name)
}

func (c *countingStore) count() int { c.mu.Lock(); defer c.mu.Unlock(); return c.gets }

func TestWake_RepeatedWeakEventsDoNotReadTheStore(t *testing.T) {
	h := newWakeHarness(t)
	cs := &countingStore{MailboxStore: h.ms}
	h.s.mailboxStore = cs
	inProc := map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
		"agent_type": "store", "agent_id": "ag-2", "_claude_pid": 4242, "_task_kind": "in_process_teammate"}
	h.local(t, inProc)
	first := cs.count()
	for i := 0; i < 20; i++ {
		h.local(t, inProc)
		h.post(t, "203.0.113.9:1", leadPrompt("R9", map[string]interface{}{"_host": "elsewhere"}))
	}
	// the remote key is evaluated once; the in-process key not again
	if got := cs.count() - first; got > 1 {
		t.Fatalf("store reads after repeated identical weak events = %d, want <= 1 (one for the first remote key)", got)
	}
	if h.target(t, "L", "store") == nil {
		t.Fatal("in-process registration lost")
	}
}

func TestWake_UnmarkedDuplicateStopDoesNotEndABlockedTurn(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	h.s.turnStates.StartTurn("L", "")
	if _, _, err := h.ms.Queue(context.Background(), &mailbox.Mail{SessionRoot: "L", ToName: "team-lead", FromName: "x", Class: mailbox.ClassNormal, Body: "m"}); err != nil {
		t.Fatal(err)
	}
	marked := h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "_stop_block": 1, "stop_hook_active": false})
	if marked["decision"] != "block" {
		t.Fatalf("marked Stop = %v", marked)
	}
	dup := h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "stop_hook_active": false})
	if _, has := dup["decision"]; has {
		t.Fatalf("unmarked Stop must not carry a decision: %v", dup)
	}
	if h.s.wakeEngine.Idle("L", "team-lead", time.Now()) || !h.s.turnStates.IsProcessing("L", "") {
		t.Fatal("unmarked duplicate Stop within the window must not end the blocked turn")
	}

	// outside the window the unmarked Stop is a real turn end
	h.s.stopLedger.noteBlocked("L|team-lead", time.Now().Add(-2*blockedStopWindow))
	h.local(t, map[string]interface{}{"hook_event_name": "Stop", "session_id": "L", "stop_hook_active": false})
	if !h.s.wakeEngine.Idle("L", "team-lead", time.Now()) || h.s.turnStates.IsProcessing("L", "") {
		t.Fatal("unmarked Stop after the window must end the turn")
	}
}

// A3. A non-hub-local agent records every datum a host-side transport would
// need, and still wakes nothing. Both halves matter: the identity is the point
// of the change, and Reach none is the contract the change must not break.
func TestWake_NonLocalTargetRecordsIdentityButWakesNothing(t *testing.T) {
	h := newWakeHarness(t)
	h.post(t, "203.0.113.9:1", leadPrompt("R", map[string]interface{}{
		"_host": "elsewhere", "permission_mode": "auto"}))

	got := h.target(t, "R", "team-lead")
	if got == nil {
		t.Fatal("no row for a non-local lead: the queue cannot tell this apart from an agent that never posted")
	}
	if got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonHubNotLocal {
		t.Fatalf("reach/reason = %q/%q, want unreachable/%s", got.Reach, got.Reason, mailbox.ReasonHubNotLocal)
	}
	if got.PID != 4242 || got.SessionID != "R" || got.PermissionMode != "auto" || got.Host != "elsewhere" {
		t.Fatalf("identity not captured: %+v", got)
	}
	// Reach none means Bind never ran, so no /proc read was attempted against
	// a pid that is only valid on the other host.
	if got.PIDStartTime != 0 {
		t.Fatalf("a non-local target must not be bound: PIDStartTime = %d", got.PIDStartTime)
	}
	if len(h.fw.bound) != 0 {
		t.Fatalf("waker bound a non-local target: %+v", h.fw.bound)
	}

	resp := h.queue(t, "R", "team-lead", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonHubNotLocal {
		t.Fatalf("queue = %v, want unreachable/%s", resp, mailbox.ReasonHubNotLocal)
	}
	if resp["poke"] == nil {
		t.Fatalf("the poke must still be issued for a non-local target: %v", resp)
	}
	if h.fw.wokenCount() != 0 {
		t.Fatal("nothing may become wakeable: a non-local target was written to")
	}
}

// A3, pane backend. A non-local pane teammate's parent session id is part of
// the identity ccsock pins, so it must be captured too.
func TestWake_NonLocalPaneTeammateCapturesParentSession(t *testing.T) {
	h := newWakeHarness(t)
	h.post(t, "203.0.113.9:1", map[string]interface{}{
		"hook_event_name": "UserPromptSubmit", "session_id": "P1", "_host": "elsewhere",
		"agent_type": "general-purpose", "_agent_name": "@store", "_agent_name_src": "argv",
		"_parent_session_id": "L", "_claude_pid": 5151})

	// A pane teammate's mailbox key is (parent session, name), not its own
	// session id — see TestWake_PaneStopResolvesToMailboxKey.
	got := h.target(t, "L", "store")
	if got == nil || got.Backend != BackendPane {
		t.Fatalf("pane row = %+v", got)
	}
	if got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonHubNotLocal {
		t.Fatalf("reach/reason = %q/%q", got.Reach, got.Reason)
	}
	if got.PID != 5151 || got.ParentSessionID != "L" {
		t.Fatalf("pane identity not captured: %+v", got)
	}
}

// B3. An Agent-tool subagent has no channel of its own, but "subagent" and
// "not_registered" are different facts and the queue must be able to say which.
func TestWake_SubagentRegistersItsOwnReason(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, leadPrompt("L", nil))
	// hookd normally stamps _spawner_type from the spawner's Agent PreToolUse
	// FIFO; setting it directly drives resolveIdentity the same way (see
	// identity_test.go).
	h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
		"agent_type": "Explore", "agent_id": "ag-1", "_spawner_type": "team-lead", "_claude_pid": 4242})

	got := h.target(t, "L", "explore")
	if got == nil {
		t.Fatal("no row for an Agent-tool subagent: the queue reports not_registered, same as an unknown agent")
	}
	if got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonSubagent {
		t.Fatalf("reach/reason = %q/%q, want unreachable/%s", got.Reach, got.Reason, mailbox.ReasonSubagent)
	}
	// _claude_pid is the SPAWNER's pid for a subagent thread. Recording it
	// would name a process that is not this agent.
	if got.PID != 0 {
		t.Fatalf("subagent row carries a pid that is not its own: %+v", got)
	}

	resp := h.queue(t, "L", "explore", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonSubagent {
		t.Fatalf("queue = %v, want unreachable/%s", resp, mailbox.ReasonSubagent)
	}
	if h.fw.wokenCount() != 0 {
		t.Fatal("a subagent must never be written to a socket")
	}
	// And it must not have displaced the lead, whose pid it shares.
	if lead := h.target(t, "L", "team-lead"); lead == nil || lead.Reach != mailbox.ReachSocket {
		t.Fatalf("lead row damaged by the subagent registration: %+v", lead)
	}
}

// B5. A hub-local agent whose client could not report a pid has no socket to
// address. Record the cause; do not drop the registration silently.
func TestWake_MissingClaudePIDRecordsNoPIDAndNeverDisplacesALiveRow(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": "N"})

	got := h.target(t, "N", "team-lead")
	if got == nil {
		t.Fatal("no row and no reason for a failed pid walk: the fact is lost")
	}
	if got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonNoPID {
		t.Fatalf("reach/reason = %q/%q, want unreachable/%s", got.Reach, got.Reason, mailbox.ReasonNoPID)
	}
	resp := h.queue(t, "N", "team-lead", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonNoPID {
		t.Fatalf("queue = %v, want unreachable/%s", resp, mailbox.ReasonNoPID)
	}
	if h.fw.wokenCount() != 0 {
		t.Fatal("a target with no pid must never be written to")
	}

	// weakReason: a pid-less event says nothing about an agent already known
	// to be reachable, so it must not take the live row.
	h2 := newWakeHarness(t)
	h2.local(t, leadPrompt("L", nil))
	live := *h2.target(t, "L", "team-lead")
	h2.local(t, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": "L"})
	after := h2.target(t, "L", "team-lead")
	if after == nil {
		t.Fatal("pid-less event deleted the live row")
	}
	// TurnStartedAt moves because the second prompt legitimately starts a
	// turn; what must not move is anything that decides reachability.
	if after.Reach != live.Reach || after.Reason != live.Reason || after.PID != live.PID ||
		after.PIDStartTime != live.PIDStartTime || after.SessionID != live.SessionID {
		t.Fatalf("pid-less event replaced the live row:\nbefore %+v\nafter  %+v", live, after)
	}
}

// bypassPermissions is a property of the session the event states outright, so
// it outranks "we could not find a pid" on an event that carries none —
// otherwise a Stop without a pid rewrites the honest reason.
func TestWake_BypassOutranksMissingPID(t *testing.T) {
	h := newWakeHarness(t)
	h.local(t, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": "B",
		"permission_mode": "bypassPermissions"})
	got := h.target(t, "B", "team-lead")
	if got == nil || got.Reason != mailbox.ReasonBypass {
		t.Fatalf("reach/reason = %+v, want %s even with no pid", got, mailbox.ReasonBypass)
	}
}
