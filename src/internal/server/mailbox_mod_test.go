package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/subscribe"
)

func teammateEvent(agentID string) map[string]interface{} {
	m := map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
		"agent_type": "mate", "_claude_pid": 4242, "_task_kind": "in_process_teammate"}
	if agentID != "" {
		m["agent_id"] = agentID
	}
	return m
}

// modHarness is a wake harness whose engine also holds a ModWaker over a real
// subscription hub.
func modHarness(t *testing.T, mod bool, hubOpt subscribe.Options) *wakeHarness {
	t.Helper()
	h := newWakeHarness(t)
	h.s.cfg.Mailbox.Wake.Mod = mod
	if hubOpt.Entitled == nil {
		hubOpt.Entitled = h.s.subscribeEntitled
	}
	h.s.subHub = subscribe.NewHub(hubOpt)
	t.Cleanup(h.s.subHub.Close)
	h.s.wakeEngine = wake.New(h.ms, rosterDirectory{h.s}, h.s.cfg.Mailbox.Wake, h.fw, h.cx, wake.NewModWaker(modChannel{h.s.subHub}))
	mcpmailbox.SetWakeEngine(h.s.wakeEngine)
	return h
}

func TestModRegistration(t *testing.T) {
	t.Run("on: teammate registers on Join A and a changed agent id lands at once", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, teammateEvent("amate-aaaa"))
		got := h.target(t, "L", "mate")
		if got == nil || got.Reach != mailbox.ReachMod || got.SessionID != "L" || got.AgentID != "amate-aaaa" || got.Backend != mailbox.BackendInProcess || got.PID != 0 {
			t.Fatalf("row %+v", got)
		}
		// The weak-registration recheck window (30 s) must not apply to this
		// row: a different agent id inside it is a new registration.
		h.local(t, teammateEvent("amate-bbbb"))
		if got = h.target(t, "L", "mate"); got.AgentID != "amate-bbbb" {
			t.Fatalf("agent id stale after a change: %+v", got)
		}
	})
	t.Run("on: an event without an agent id cannot demote the live row", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, teammateEvent("amate-aaaa"))
		h.local(t, teammateEvent(""))
		if got := h.target(t, "L", "mate"); got.Reach != mailbox.ReachMod || got.AgentID != "amate-aaaa" {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("on: an Agent-tool subagent is not registered on the channel", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "Bash",
			"agent_type": "Explore", "agent_id": "ag-1", "_claude_pid": 4242})
		if got := h.target(t, "L", "explore"); got == nil || got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonInProcess {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("on: the lead stays on its socket (no Join B registration is emitted)", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, leadPrompt("L", nil))
		if got := h.target(t, "L", "team-lead"); got == nil || got.Reach != mailbox.ReachSocket || got.AgentID != "" {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("on: a remote teammate registers its identity with no reach (hub_not_local)", func(t *testing.T) {
		for name, post := range map[string]func(*wakeHarness, map[string]interface{}){
			"foreign TCP source": func(h *wakeHarness, ev map[string]interface{}) { h.post(t, "203.0.113.9:1", ev) },
			"foreign host claim": func(h *wakeHarness, ev map[string]interface{}) {
				ev["_host"] = "elsewhere"
				h.local(t, ev)
			},
			// the claimed host is the hub's own but the packet is not: the
			// claim alone must not buy a subscription
			"local host claim from a foreign source": func(h *wakeHarness, ev map[string]interface{}) {
				ev["_host"] = "testhost"
				h.post(t, "203.0.113.9:1", ev)
			},
		} {
			h := modHarness(t, true, subscribe.Options{})
			post(h, teammateEvent("amate-aaaa"))
			got := h.target(t, "L", "mate")
			if got == nil || got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonHubNotLocal ||
				got.SessionID != "L" || got.AgentID != "amate-aaaa" || got.Backend != mailbox.BackendInProcess {
				t.Errorf("%s: row %+v", name, got)
			}
		}
		// the same event from this host registers on the channel: the fixture
		// can fail in both directions
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, teammateEvent("amate-aaaa"))
		if got := h.target(t, "L", "mate"); got == nil || got.Reach != mailbox.ReachMod {
			t.Fatalf("hub-local control row %+v", got)
		}
	})
	t.Run("on: a remote row never replaces a live hub-local ReachMod row", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, teammateEvent("amate-aaaa"))
		h.post(t, "203.0.113.9:1", teammateEvent("amate-aaaa"))
		if got := h.target(t, "L", "mate"); got.Reach != mailbox.ReachMod {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("off: teammate keeps the weak in_process row", func(t *testing.T) {
		h := modHarness(t, false, subscribe.Options{})
		h.local(t, teammateEvent("amate-aaaa"))
		if got := h.target(t, "L", "mate"); got == nil || got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonInProcess || got.AgentID != "" {
			t.Fatalf("row %+v", got)
		}
	})
}

// consume plays the mod: park on the session, return the first wake, ack it.
func consume(t *testing.T, hub *subscribe.Hub, session string, delivered bool, reason string) <-chan subscribe.Wake {
	t.Helper()
	out := make(chan subscribe.Wake, 1)
	go func() {
		res := hub.Poll(context.Background(), subscribe.PollRequest{Session: session, Gen: 1, Hold: 5 * time.Second,
			Client: subscribe.ClientInfo{Interactive: true}})
		if len(res.Wakes) == 0 {
			close(out)
			return
		}
		out <- res.Wakes[0]
		hub.Ack(session, 1, []subscribe.Ack{{WakeID: res.Wakes[0].WakeID, AckNonce: res.Wakes[0].AckNonce, Delivered: delivered, Reason: reason}})
	}()
	return out
}

func waitParked(t *testing.T, hub *subscribe.Hub, session string) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if hub.Verify(context.Background(), session, 0).State == subscribe.Parked {
			return
		}
	}
	t.Fatal("subscriber never parked")
}

func rosterMate(t *testing.T, h *wakeHarness, agentID string) {
	t.Helper()
	st, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	sid := "L"
	for _, e := range []store.RosterEntry{
		{RosterID: "r-lead", SessionID: &sid, Backend: store.BackendLead},
		{RosterID: "r-mate", SessionID: &sid, AgentName: "@mate", Backend: store.BackendInProcess, AgentID: agentID},
	} {
		e.Host, e.Runtime, e.CreatedAt = "testhost", "claude_code", time.Now()
		if err := st.UpsertRosterEntry(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	h.s.obsStore = st
}

// The whole of Join A, through the real hub and the real registration path.
func TestModEndToEndJoinA(t *testing.T) {
	h := modHarness(t, true, subscribe.Options{})
	h.local(t, teammateEvent("amate-aaaa"))
	rosterMate(t, h, "amate-aaaa")
	waitFor := consume(t, h.s.subHub, "L", true, "")
	waitParked(t, h.s.subHub, "L")

	resp := h.queue(t, "L", "mate", "")
	if resp["wake"] != "sent" {
		t.Fatalf("queue = %v", resp)
	}
	w := <-waitFor
	if w.Kind != subscribe.KindAgent || w.AgentID != "amate-aaaa" || w.SessionID != "L" || w.Text == "" {
		t.Fatalf("wake %+v", w)
	}
	rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
	var sent bool
	for _, r := range rows {
		sent = sent || (r.Trigger == mailbox.TriggerQueue && r.Outcome == mailbox.OutcomeSent && r.Reach == mailbox.ReachMod)
	}
	if !sent {
		t.Fatalf("no sent/cc_mod row: %+v", rows)
	}
	if h.fw.wokenCount() != 0 {
		t.Fatal("a teammate must never be written to the socket waker")
	}
}

func TestModEndToEndAbsentAndEntitlement(t *testing.T) {
	t.Run("no subscriber past grace is mod_absent with a poke", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{Grace: time.Millisecond})
		h.local(t, teammateEvent("amate-aaaa"))
		rosterMate(t, h, "amate-aaaa")
		time.Sleep(20 * time.Millisecond)
		resp := h.queue(t, "L", "mate", "")
		if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonModAbsent {
			t.Fatalf("queue = %v", resp)
		}
		if _, has := resp["poke"]; !has {
			t.Fatalf("no poke object: %v", resp)
		}
	})
	t.Run("an agent id outside the roster is evicted as not entitled", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, teammateEvent("aimpostor-ffff"))
		rosterMate(t, h, "amate-aaaa")
		consume(t, h.s.subHub, "L", true, "")
		waitParked(t, h.s.subHub, "L")
		resp := h.queue(t, "L", "mate", "")
		if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonModNotEntitled {
			t.Fatalf("queue = %v", resp)
		}
	})
	t.Run("a consumer asserting unknown_agent does not evict the row", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{})
		h.local(t, teammateEvent("amate-aaaa"))
		rosterMate(t, h, "amate-aaaa")
		consume(t, h.s.subHub, "L", false, "unknown_agent")
		waitParked(t, h.s.subHub, "L")
		resp := h.queue(t, "L", "mate", "")
		if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonWriteFailed {
			t.Fatalf("queue = %v", resp)
		}
		if got := h.target(t, "L", "mate"); got == nil || got.Reach != mailbox.ReachMod {
			t.Fatalf("row after a consumer assertion: %+v", got)
		}
		rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
		var found bool
		for _, r := range rows {
			found = found || (r.Trigger == mailbox.TriggerQueue && r.Outcome == mailbox.OutcomeWriteFailed && strings.Contains(r.Detail, mailbox.ReasonModUnknownAgent))
		}
		if !found {
			t.Fatalf("no write_failed row naming mod_unknown_agent: %+v", rows)
		}
	})
}

func TestModChannelVerifyMapsHubStates(t *testing.T) {
	ctx := context.Background()

	// inside the boot grace a never-seen session is Disconnected (transient)
	hub := subscribe.NewHub(subscribe.Options{Grace: time.Hour})
	t.Cleanup(hub.Close)
	if got := (modChannel{hub}).Verify(ctx, "S", 0); got != wake.ModDisconnected {
		t.Fatalf("boot grace: %v", got)
	}

	// past grace with no subscriber it is Absent
	hub2 := subscribe.NewHub(subscribe.Options{Grace: time.Millisecond})
	t.Cleanup(hub2.Close)
	time.Sleep(20 * time.Millisecond)
	if got := (modChannel{hub2}).Verify(ctx, "S", 0); got != wake.ModAbsent {
		t.Fatalf("never seen past grace: %v", got)
	}

	// a parked poll is Parked
	consume(t, hub2, "S", true, "")
	waitParked(t, hub2, "S")
	if got := (modChannel{hub2}).Verify(ctx, "S", 0); got != wake.ModParked {
		t.Fatalf("parked: %v", got)
	}
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// An ack timeout abandons the wake; the sweep's retry must hand the channel a
// NEW wake: a new wake_id, and a different text. A re-sent identical text would
// hit Claude Code's ~35 s identical-text drop and fail silently, which is what
// DedupGuard exists to prevent. The id func is forced to repeat once so the
// guard is actually exercised (random ids would differ regardless).
func TestModAckTimeoutRetryIsAFreshWake(t *testing.T) {
	h := modHarness(t, true, subscribe.Options{AckTimeout: 150 * time.Millisecond})
	h.local(t, teammateEvent("amate-aaaa"))
	rosterMate(t, h, "amate-aaaa")

	clk := &testClock{t: time.Now()}
	eng := h.s.wakeEngine
	eng.SetClock(clk.now)
	ids := []string{"dup", "dup", "fresh"}
	var idMu sync.Mutex
	eng.SetIDFunc(func() string {
		idMu.Lock()
		defer idMu.Unlock()
		id := ids[0]
		if len(ids) > 1 {
			ids = ids[1:]
		}
		return id
	})

	// consumer 1 takes the wake and never acks
	first := make(chan subscribe.Wake, 1)
	go func() {
		res := h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: 1, Hold: 5 * time.Second,
			Client: subscribe.ClientInfo{Interactive: true}})
		if len(res.Wakes) > 0 {
			first <- res.Wakes[0]
		}
		close(first)
	}()
	waitParked(t, h.s.subHub, "L")
	resp := h.queue(t, "L", "mate", "")
	if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonWriteFailed {
		t.Fatalf("ack timeout must read as write_failed, got %v", resp)
	}
	w1, ok := <-first
	if !ok {
		t.Fatal("first consumer was never handed a wake")
	}

	// consumer 2 (the same mod re-dialling) collects what the sweep sends
	var second []subscribe.Wake
	done := make(chan struct{})
	go func() {
		defer close(done)
		res := h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: 1, Hold: 3 * time.Second,
			Client: subscribe.ClientInfo{Interactive: true}})
		second = res.Wakes
		for _, w := range res.Wakes {
			h.s.subHub.Ack("L", 1, []subscribe.Ack{{WakeID: w.WakeID, AckNonce: w.AckNonce, Delivered: true}})
		}
	}()
	waitParked(t, h.s.subHub, "L")
	clk.advance(16 * time.Second) // past SweepMinIdle (15 s), inside DedupGuard (35 s)
	eng.SweepOnce(context.Background())
	<-done

	if len(second) != 1 {
		t.Fatalf("the abandoned wake must not be re-offered and the sweep must send exactly one: got %d (%+v)", len(second), second)
	}
	w2 := second[0]
	if w2.WakeID == w1.WakeID {
		t.Fatalf("retry reused wake_id %s", w1.WakeID)
	}
	if w2.Text == w1.Text {
		t.Fatalf("retry re-sent identical text %q (would be dropped by Claude Code's dedup)", w1.Text)
	}
	rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
	var sweepSent bool
	for _, r := range rows {
		sweepSent = sweepSent || (r.Trigger == mailbox.TriggerSweep && r.Outcome == mailbox.OutcomeSent && r.Reach == mailbox.ReachMod)
	}
	if !sweepSent {
		t.Fatalf("no sweep sent row: %+v", rows)
	}
}

// A rejected ack must neither complete the wake nor delete the row, and the
// reason must be attributable: ack_unattributable (the alert-worthy one) and
// ack_stale_handout (the benign race) are distinct in wake_log.
func TestModRejectedAcksAreRetryableAndAttributable(t *testing.T) {
	findDetail := func(h *wakeHarness, want string) bool {
		rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
		for _, r := range rows {
			if r.Trigger == mailbox.TriggerQueue && r.Outcome == mailbox.OutcomeWriteFailed && strings.HasPrefix(r.Detail, want+":") {
				return true
			}
		}
		return false
	}

	t.Run("forged nonce is ack_unattributable", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{AckTimeout: 300 * time.Millisecond})
		h.local(t, teammateEvent("amate-aaaa"))
		rosterMate(t, h, "amate-aaaa")
		go func() {
			res := h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: 1, Hold: 5 * time.Second,
				Client: subscribe.ClientInfo{Interactive: true}})
			for _, w := range res.Wakes {
				h.s.subHub.Ack("L", 1, []subscribe.Ack{{WakeID: w.WakeID, AckNonce: "forged", Delivered: true}})
			}
		}()
		waitParked(t, h.s.subHub, "L")
		resp := h.queue(t, "L", "mate", "")
		if resp["wake"] != "unreachable" || resp["wake_reason"] != mailbox.ReasonWriteFailed {
			t.Fatalf("a forged ack must not read as sent: %v", resp)
		}
		if !findDetail(h, mailbox.ReasonModAckUnattributable) {
			rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
			t.Fatalf("no write_failed row naming ack_unattributable: %+v", rows)
		}
		if got := h.target(t, "L", "mate"); got == nil || got.Reach != mailbox.ReachMod {
			t.Fatalf("row after a forged ack: %+v", got)
		}
	})

	t.Run("a different principal's ack is ack_unattributable", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{AckTimeout: 300 * time.Millisecond})
		h.local(t, teammateEvent("amate-aaaa"))
		rosterMate(t, h, "amate-aaaa")
		go func() {
			res := h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: 1, Hold: 5 * time.Second,
				Client: subscribe.ClientInfo{Interactive: true}})
			for _, w := range res.Wakes {
				// the real nonce, but presented under another credential generation
				h.s.subHub.Ack("L", 2, []subscribe.Ack{{WakeID: w.WakeID, AckNonce: w.AckNonce, Delivered: true}})
			}
		}()
		waitParked(t, h.s.subHub, "L")
		resp := h.queue(t, "L", "mate", "")
		if resp["wake"] != "unreachable" || !findDetail(h, mailbox.ReasonModAckUnattributable) {
			t.Fatalf("queue = %v", resp)
		}
	})

	t.Run("an honest ack of a superseded hand-out is benign ack_stale_handout", func(t *testing.T) {
		h := modHarness(t, true, subscribe.Options{AckTimeout: 1500 * time.Millisecond})
		h.local(t, teammateEvent("amate-aaaa"))
		rosterMate(t, h, "amate-aaaa")
		poll := func() subscribe.Wake {
			res := h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: 1, Hold: 5 * time.Second,
				Client: subscribe.ClientInfo{Interactive: true}})
			if len(res.Wakes) == 0 {
				return subscribe.Wake{}
			}
			return res.Wakes[0]
		}
		got := make(chan error, 1)
		go func() {
			first := poll()  // takes the wake, does not ack yet
			second := poll() // the re-dial is re-offered the same wake with a new nonce
			if first.AckNonce == "" || second.AckNonce == "" || first.WakeID != second.WakeID || first.AckNonce == second.AckNonce {
				got <- fmt.Errorf("re-offer shape wrong: %+v / %+v", first, second)
				return
			}
			// the consumer finally acks its FIRST receipt: honest, stale
			h.s.subHub.Ack("L", 1, []subscribe.Ack{{WakeID: first.WakeID, AckNonce: first.AckNonce, Delivered: true}})
			got <- nil
		}()
		waitParked(t, h.s.subHub, "L")
		resp := h.queue(t, "L", "mate", "")
		if err := <-got; err != nil {
			t.Fatal(err)
		}
		if resp["wake"] != "unreachable" || !findDetail(h, mailbox.ReasonModAckStaleHandout) {
			rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
			t.Fatalf("queue = %v rows=%+v", resp, rows)
		}
		if findDetail(h, mailbox.ReasonModAckUnattributable) {
			t.Fatal("a benign stale hand-out must not be reported as the alert-worthy ack_unattributable")
		}
		if got := h.target(t, "L", "mate"); got == nil || got.Reach != mailbox.ReachMod {
			t.Fatalf("row: %+v", got)
		}
	})
}

// Through the real hub: a wake queued while generation 1 was parked and acked by
// generation 2 is delivered, and the rotation accounting is recorded in wake_log (the
// log an operator reads), not only in the hub's own log.
func TestModGenerationChangeReachesWakeLog(t *testing.T) {
	h := modHarness(t, true, subscribe.Options{AckTimeout: 3 * time.Second})
	h.local(t, teammateEvent("amate-aaaa"))
	rosterMate(t, h, "amate-aaaa")
	dial := func(gen uint64) subscribe.Wake {
		res := h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: gen, Hold: 5 * time.Second,
			Client: subscribe.ClientInfo{Interactive: true}})
		if len(res.Wakes) == 0 {
			return subscribe.Wake{}
		}
		return res.Wakes[0]
	}
	done := make(chan error, 1)
	go func() {
		first := dial(1)  // generation 1 is handed the wake and never acks
		second := dial(2) // a newer generation displaces and is re-offered it
		if first.WakeID == "" || first.WakeID != second.WakeID {
			done <- fmt.Errorf("re-offer shape: %+v / %+v", first, second)
			return
		}
		h.s.subHub.Ack("L", 2, []subscribe.Ack{{WakeID: second.WakeID, AckNonce: second.AckNonce, Delivered: true}})
		done <- nil
	}()
	waitParked(t, h.s.subHub, "L")
	resp := h.queue(t, "L", "mate", "")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if resp["wake"] != "sent" {
		t.Fatalf("queue = %v", resp)
	}
	rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
	var seen bool
	for _, r := range rows {
		seen = seen || (r.Trigger == mailbox.TriggerQueue && r.Outcome == mailbox.OutcomeSent && strings.Contains(r.Detail, mailbox.ReasonModGenerationChanged))
	}
	if !seen {
		t.Fatalf("generation change not in wake_log: %+v", rows)
	}
}

func TestModTranslatesEveryHubCause(t *testing.T) {
	for name, c := range map[string]struct {
		hub  error
		want []error
	}{
		"stale generation":        {fmt.Errorf("%w; %w", subscribe.ErrNotHanded, subscribe.ErrSlotStaleGeneration), []error{wake.ErrModSlotStaleGeneration}},
		"unexpected displacement": {fmt.Errorf("%w; %w", subscribe.ErrAckTimeout, subscribe.ErrUnexpectedDisplacement), []error{wake.ErrModUnexpectedDisplacement}},
		"unattributable":          {fmt.Errorf("%w; %w", subscribe.ErrAckTimeout, subscribe.ErrAckUnattributable), []error{wake.ErrModAckUnattributable}},
		"stale handout":           {fmt.Errorf("%w; %w", subscribe.ErrAckTimeout, subscribe.ErrAckStaleHandout), []error{wake.ErrModAckStaleHandout}},
		"all causes survive":      {fmt.Errorf("%w; %w; %w", subscribe.ErrAckTimeout, subscribe.ErrAckStaleHandout, subscribe.ErrUnexpectedDisplacement), []error{wake.ErrModAckStaleHandout, wake.ErrModUnexpectedDisplacement}},
		"not subscribed evicts":   {subscribe.ErrNotSubscribed, []error{wake.ErrModNotSubscribed}},
		"not entitled evicts":     {subscribe.ErrNotEntitled, []error{wake.ErrModNotEntitled}},
	} {
		got := translateDeliverError(c.hub)
		for _, w := range c.want {
			if !errors.Is(got, w) {
				t.Errorf("%s: %v does not carry %v", name, got, w)
			}
		}
	}
	// a plain timeout and an entitlement-unknown stay plain retryable errors
	for _, e := range []error{subscribe.ErrAckTimeout, subscribe.ErrEntitlementUnknown} {
		got := translateDeliverError(e)
		if errors.Is(got, wake.ErrModNotSubscribed) || errors.Is(got, wake.ErrModNotEntitled) {
			t.Errorf("%v must not evict: %v", e, got)
		}
	}
}

// The alert: a second PROCESS taking a parked slot with the same credential
// generation. It rides the sent row's detail, in wake_log, apart from routine
// rotation accounting.
func TestModUnexpectedDisplacementReachesWakeLog(t *testing.T) {
	run := func(t *testing.T, pid2 int) []mailbox.WakeLogRow {
		h := modHarness(t, true, subscribe.Options{AckTimeout: 3 * time.Second})
		h.local(t, teammateEvent("amate-aaaa"))
		rosterMate(t, h, "amate-aaaa")
		poll := func(pid int) subscribe.PollResult {
			return h.s.subHub.Poll(context.Background(), subscribe.PollRequest{Session: "L", Gen: 1, Hold: 5 * time.Second,
				Client: subscribe.ClientInfo{Interactive: true, PID: pid}})
		}
		first := make(chan subscribe.PollResult, 1)
		go func() { first <- poll(100) }()
		waitParked(t, h.s.subHub, "L")
		go func() {
			res := poll(pid2) // displaces the parked request, same generation
			for _, w := range res.Wakes {
				h.s.subHub.Ack("L", 1, []subscribe.Ack{{WakeID: w.WakeID, AckNonce: w.AckNonce, Delivered: true}})
			}
		}()
		if res := <-first; !res.Superseded {
			t.Fatalf("first request was not superseded: %+v", res)
		}
		waitParked(t, h.s.subHub, "L")
		if resp := h.queue(t, "L", "mate", ""); resp["wake"] != "sent" {
			t.Fatalf("queue = %v", resp)
		}
		rows, _ := h.ms.WakeLog(context.Background(), "L", "mate", nil)
		return rows
	}
	has := func(rows []mailbox.WakeLogRow, s string) bool {
		for _, r := range rows {
			if r.Outcome == mailbox.OutcomeSent && strings.Contains(r.Detail, s) {
				return true
			}
		}
		return false
	}
	if rows := run(t, 200); !has(rows, mailbox.ReasonModUnexpectedDisplacement) || has(rows, mailbox.ReasonModGenerationChanged) {
		t.Fatalf("a second process on the same generation must be flagged, and is not a rotation: %+v", rows)
	}
	// the same process reconnecting is not flagged: the control that lets the red fail
	if rows := run(t, 100); has(rows, mailbox.ReasonModUnexpectedDisplacement) {
		t.Fatalf("same-process reconnect flagged: %+v", rows)
	}
}
