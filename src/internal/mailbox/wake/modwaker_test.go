package wake_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

type fakeChan struct {
	mu       sync.Mutex
	state    wake.ModState
	err      error
	detail   string
	verifies int
	sessions []string
	agents   []string
	texts    []string
}

func (f *fakeChan) Verify(_ context.Context, _ string, _ time.Duration) wake.ModState {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifies++
	return f.state
}

func (f *fakeChan) Deliver(_ context.Context, session, agentID, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	f.sessions, f.agents, f.texts = append(f.sessions, session), append(f.agents, agentID), append(f.texts, text)
	return f.detail, nil
}

func (f *fakeChan) delivered() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.texts) }

func joinA(name string) mailbox.WakeTarget {
	return mailbox.WakeTarget{SessionRoot: "root", AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
		Backend: mailbox.BackendInProcess, Reach: mailbox.ReachMod, SessionID: "S1", AgentID: "a" + name + "-0123"}
}

func TestModWakerJoins(t *testing.T) {
	ctx := context.Background()
	ch := &fakeChan{}
	w := wake.NewModWaker(ch)

	bind := func(mut func(*mailbox.WakeTarget)) error {
		tt := joinA("store")
		mut(&tt)
		return w.Bind(ctx, &tt)
	}
	for name, c := range map[string]struct {
		mut func(*mailbox.WakeTarget)
		ok  bool
	}{
		"join A in-process with agent id": {func(*mailbox.WakeTarget) {}, true},
		"join A without agent id":         {func(t *mailbox.WakeTarget) { t.AgentID = "" }, false},
		"join A without session":          {func(t *mailbox.WakeTarget) { t.SessionID = "" }, false},
		"join B lead, empty agent id":     {func(t *mailbox.WakeTarget) { t.Backend, t.AgentID = mailbox.BackendLead, "" }, true},
		"join B pane, empty agent id":     {func(t *mailbox.WakeTarget) { t.Backend, t.AgentID = mailbox.BackendPane, "" }, true},
		"join B pane carrying agent id":   {func(t *mailbox.WakeTarget) { t.Backend = mailbox.BackendPane }, false},
		"subagent has no join":            {func(t *mailbox.WakeTarget) { t.Backend = "subagent" }, false},
	} {
		if err := bind(c.mut); (err == nil) != c.ok {
			t.Errorf("%s: Bind err=%v, want ok=%v", name, err, c.ok)
		}
	}

	// a row of any runtime but claude_code fails closed at Bind, Verify and Wake
	for _, rt := range []string{mailbox.RuntimeCodex, ""} {
		cx := joinA("store")
		cx.Runtime = rt
		if err := w.Bind(ctx, &cx); err == nil {
			t.Errorf("runtime %q: Bind accepted a cc_mod row", rt)
		}
		if vr := w.Verify(ctx, cx); vr.OK || vr.Transient {
			t.Errorf("runtime %q: Verify %+v", rt, vr)
		}
		before := ch.delivered()
		var ev *wake.EvictError
		if err := w.Wake(ctx, cx, "x"); !errors.As(err, &ev) || ch.delivered() != before {
			t.Errorf("runtime %q: Wake err=%v delivered %d->%d", rt, err, before, ch.delivered())
		}
	}

	// the address the channel is handed is the row's, never inferred
	if err := w.Wake(ctx, joinA("store"), "line-a"); err != nil {
		t.Fatal(err)
	}
	lead := joinA("team-lead")
	lead.Backend, lead.AgentID = mailbox.BackendLead, ""
	if err := w.Wake(ctx, lead, "line-b"); err != nil {
		t.Fatal(err)
	}
	if ch.sessions[0] != "S1" || ch.agents[0] != "astore-0123" || ch.agents[1] != "" || ch.sessions[1] != "S1" {
		t.Fatalf("sessions=%v agents=%v", ch.sessions, ch.agents)
	}

	// a Join A row that lost its agent id must not degrade into a wake for
	// the session's main conversation
	bad := joinA("store")
	bad.AgentID = ""
	var ev *wake.EvictError
	if err := w.Wake(ctx, bad, "x"); !errors.As(err, &ev) || ch.delivered() != 2 {
		t.Fatalf("err=%v delivered=%d", err, ch.delivered())
	}
}

func TestModWakerVerifyTable(t *testing.T) {
	ch := &fakeChan{}
	w := wake.NewModWaker(ch)
	tt := joinA("store")
	for _, c := range []struct {
		state wake.ModState
		want  wake.VerifyResult
	}{
		{wake.ModParked, wake.VerifyResult{OK: true}},
		{wake.ModDisconnected, wake.VerifyResult{Reason: mailbox.ReasonModDisconnected, Transient: true}},
		{wake.ModAbsent, wake.VerifyResult{Reason: mailbox.ReasonModAbsent}},
	} {
		ch.state = c.state
		if got := w.Verify(context.Background(), tt); got != c.want {
			t.Errorf("state %d: %+v, want %+v", c.state, got, c.want)
		}
	}
}

// A consumer's assertion or a rejected ack never deletes a row. Each is a
// retryable error whose text starts with the reason, so the wake_log detail is
// attributable (and the alert-worthy ack_unattributable is distinguishable from
// the benign ack_stale_handout).
func TestModWakerNeverEvictsOnConsumerAssertionOrRejectedAck(t *testing.T) {
	ch := &fakeChan{}
	w := wake.NewModWaker(ch)
	for name, c := range map[string]struct {
		err    error
		prefix string
	}{
		"unknown agent assertion": {&wake.ModNotDelivered{Reason: "unknown_agent"}, mailbox.ReasonModUnknownAgent},
		"ack unattributable":      {wake.ErrModAckUnattributable, mailbox.ReasonModAckUnattributable},
		"ack stale hand-out":      {wake.ErrModAckStaleHandout, mailbox.ReasonModAckStaleHandout},
		"unexpected displacement": {wake.ErrModUnexpectedDisplacement, mailbox.ReasonModUnexpectedDisplacement},
		"stale generation dial":   {wake.ErrModSlotStaleGeneration, mailbox.ReasonModSlotStaleGeneration},
		// several causes at once: the alert must not be hidden behind a benign one
		"stale handout plus displacement": {errors.Join(wake.ErrModAckStaleHandout, wake.ErrModUnexpectedDisplacement), mailbox.ReasonModUnexpectedDisplacement},
		// the hub reports a rejection on an ack timeout as BOTH; the rejection wins
		"rejection joined with a timeout": {errors.Join(errors.New("subscribe: no ack for handed wake"), wake.ErrModAckUnattributable), mailbox.ReasonModAckUnattributable},
	} {
		ch.err = c.err
		err := w.Wake(context.Background(), joinA("store"), "x")
		var ev *wake.EvictError
		if err == nil || errors.As(err, &ev) {
			t.Errorf("%s: err=%v, want a retryable error", name, err)
			continue
		}
		if !strings.HasPrefix(err.Error(), c.prefix+":") {
			t.Errorf("%s: %q does not lead with %q", name, err.Error(), c.prefix)
		}
	}
}

func TestModWakerErrorClassification(t *testing.T) {
	ch := &fakeChan{}
	w := wake.NewModWaker(ch)
	for name, c := range map[string]struct {
		err   error
		evict string
	}{
		"not subscribed":     {wake.ErrModNotSubscribed, mailbox.ReasonModAbsent},
		"not entitled":       {wake.ErrModNotEntitled, mailbox.ReasonModNotEntitled},
		"consumer send fail": {&wake.ModNotDelivered{Reason: "send_failed"}, ""},
		"ack timeout":        {errors.New("no ack"), ""},
	} {
		ch.err = c.err
		err := w.Wake(context.Background(), joinA("store"), "x")
		var ev *wake.EvictError
		switch {
		case c.evict != "" && (!errors.As(err, &ev) || ev.Reason != c.evict):
			t.Errorf("%s: err=%v, want evict %s", name, err, c.evict)
		case c.evict == "" && (err == nil || errors.As(err, &ev)):
			t.Errorf("%s: err=%v, want a retryable error", name, err)
		}
	}
}

type modRig struct {
	*rig
	ch *fakeChan
}

func newModRig(t *testing.T, mod bool) *modRig {
	t.Helper()
	clk := &clock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	st, err := sqlite.New(":memory:", sqlite.WithClock(clk.now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := wake.DefaultConfig()
	cfg.Mod = mod
	ch := &fakeChan{state: wake.ModParked}
	e := wake.New(st, fakeDir{ok: true}, cfg, wake.NewModWaker(ch))
	e.SetClock(clk.now)
	r := &rig{e: e, st: st, w: &fakeWaker{}, clk: clk, ctx: context.Background()}
	return &modRig{rig: r, ch: ch}
}

func (m *modRig) registerMod(t *testing.T, name string) {
	t.Helper()
	if err := m.e.Register(m.ctx, joinA(name)); err != nil {
		t.Fatal(err)
	}
}

func (m *modRig) rows(t *testing.T, name string) []mailbox.WakeLogRow {
	t.Helper()
	rows, err := m.st.WakeLog(m.ctx, "root", name, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestModT1SentThroughChannel(t *testing.T) {
	m := newModRig(t, true)
	m.registerMod(t, "store")
	out, _ := m.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeSent || out.Poke {
		t.Fatalf("%+v", out)
	}
	if m.ch.delivered() != 1 || m.ch.agents[0] != "astore-0123" || m.ch.sessions[0] != "S1" {
		t.Fatalf("delivered=%d agents=%v", m.ch.delivered(), m.ch.agents)
	}
	row := m.lastRow(t, "store", mailbox.TriggerQueue)
	if row.Outcome != mailbox.OutcomeSent || row.Reach != mailbox.ReachMod || row.Reason != "" {
		t.Fatalf("%+v", row)
	}
	got, err := m.st.GetWakeTarget(m.ctx, "root", "store")
	if err != nil || got.AgentID != "astore-0123" || got.SessionID != "S1" {
		t.Fatalf("stored target %+v err %v", got, err)
	}
}

func TestModFlagOffRefusesTheArm(t *testing.T) {
	m := newModRig(t, false)
	m.registerMod(t, "store")
	out, _ := m.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeUnreachable || out.Reason != mailbox.ReasonChannelOff || !out.Poke || m.ch.delivered() != 0 || m.ch.verifies != 0 {
		t.Fatalf("%+v delivered=%d verifies=%d", out, m.ch.delivered(), m.ch.verifies)
	}
}

// T2: a missing channel is visible in the response the sender is reading, and
// no sent row exists.
func TestModT2AbsentIsVisibleNotSilent(t *testing.T) {
	m := newModRig(t, true)
	m.ch.state = wake.ModAbsent
	m.registerMod(t, "store")
	out, _ := m.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeUnreachable || out.Reason != mailbox.ReasonModAbsent || !out.Poke || out.Hint != mailbox.HintPokeRequired {
		t.Fatalf("%+v", out)
	}
	row := m.lastRow(t, "store", mailbox.TriggerQueue)
	if row.Outcome != mailbox.OutcomeEvicted || row.Reason != mailbox.ReasonModAbsent || row.Reach != mailbox.ReachMod {
		t.Fatalf("%+v", row)
	}
	for _, r := range m.rows(t, "store") {
		if r.Outcome == mailbox.OutcomeSent {
			t.Fatalf("a sent row exists: %+v", r)
		}
	}
	if m.ch.delivered() != 0 {
		t.Fatal("nothing may be handed to an absent channel")
	}
	// the row is evicted, so the next queue answers from the store without
	// touching the channel
	v := m.ch.verifies
	out, _ = m.queue(t, "store", mailbox.ClassNormal)
	if out.Reason != mailbox.ReasonModAbsent || !out.Poke || m.ch.verifies != v {
		t.Fatalf("%+v verifies %d->%d", out, v, m.ch.verifies)
	}
}

// T3: inside grace the row is kept and the sweep retries it; this is the retry
// path an in-process teammate never had.
func TestModT3DisconnectedKeepsRowAndSweepRetries(t *testing.T) {
	m := newModRig(t, true)
	m.ch.state = wake.ModDisconnected
	m.registerMod(t, "store")
	out, _ := m.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeUnreachable || out.Reason != mailbox.ReasonWriteFailed || !out.Poke {
		t.Fatalf("%+v", out)
	}
	row := m.lastRow(t, "store", mailbox.TriggerQueue)
	if row.Outcome != mailbox.OutcomeWriteFailed || row.Reason != mailbox.ReasonWriteFailed || row.Detail != mailbox.ReasonModDisconnected {
		t.Fatalf("%+v", row)
	}
	if got, _ := m.st.GetWakeTarget(m.ctx, "root", "store"); got.Reach != mailbox.ReachMod {
		t.Fatalf("row must be kept, got %+v", got)
	}
	m.ch.state = wake.ModParked
	m.clk.advance(2 * time.Minute)
	m.e.SweepOnce(m.ctx)
	if m.ch.delivered() != 1 {
		t.Fatalf("sweep did not retry through the channel, delivered=%d", m.ch.delivered())
	}
	if r := m.lastRow(t, "store", mailbox.TriggerSweep); r.Outcome != mailbox.OutcomeSent || r.Reach != mailbox.ReachMod {
		t.Fatalf("%+v", r)
	}
}

func TestModEvictsOnWakeTimeProof(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		reason string
	}{
		"not entitled": {wake.ErrModNotEntitled, mailbox.ReasonModNotEntitled},
		"lost race":    {wake.ErrModNotSubscribed, mailbox.ReasonModAbsent},
	} {
		m := newModRig(t, true)
		m.ch.err = c.err
		m.registerMod(t, "store")
		out, _ := m.queue(t, "store", mailbox.ClassNormal)
		if out.Reason != c.reason || !out.Poke {
			t.Errorf("%s: %+v", name, out)
		}
		if got, _ := m.st.GetWakeTarget(m.ctx, "root", "store"); got.Reach != mailbox.ReachNone || got.Reason != c.reason {
			t.Errorf("%s: row %+v", name, got)
		}
		if row := m.lastRow(t, "store", mailbox.TriggerQueue); row.Outcome != mailbox.OutcomeEvicted || row.Reason != c.reason {
			t.Errorf("%s: %+v", name, row)
		}
	}
	// a consumer's word or a rejected ack is retryable, not an eviction: the
	// row survives, the log says why, and the sweep can retry it
	for name, c := range map[string]struct {
		err    error
		detail string
	}{
		"consumer send failure": {&wake.ModNotDelivered{Reason: "send_failed"}, "send_failed"},
		"unknown_agent claim":   {&wake.ModNotDelivered{Reason: "unknown_agent"}, mailbox.ReasonModUnknownAgent},
		"ack unattributable":    {wake.ErrModAckUnattributable, mailbox.ReasonModAckUnattributable},
		"ack stale hand-out":    {wake.ErrModAckStaleHandout, mailbox.ReasonModAckStaleHandout},
	} {
		m := newModRig(t, true)
		m.ch.err = c.err
		m.registerMod(t, "store")
		out, _ := m.queue(t, "store", mailbox.ClassNormal)
		if out.Wake != mailbox.WakeUnreachable || out.Reason != mailbox.ReasonWriteFailed {
			t.Errorf("%s: %+v", name, out)
		}
		if got, _ := m.st.GetWakeTarget(m.ctx, "root", "store"); got.Reach != mailbox.ReachMod {
			t.Errorf("%s: a retryable failure evicted the row: %+v", name, got)
		}
		row := m.lastRow(t, "store", mailbox.TriggerQueue)
		if row.Outcome != mailbox.OutcomeWriteFailed || !strings.Contains(row.Detail, c.detail) {
			t.Errorf("%s: %+v", name, row)
		}
	}
	// and a hostile consumer asserting unknown_agent on every attempt cannot
	// delete the row however many times the sweep retries
	m := newModRig(t, true)
	m.ch.err = &wake.ModNotDelivered{Reason: "unknown_agent"}
	m.registerMod(t, "store")
	m.queue(t, "store", mailbox.ClassNormal)
	for i := 0; i < 5; i++ {
		m.clk.advance(3 * time.Minute)
		m.e.SweepOnce(m.ctx)
	}
	if got, _ := m.st.GetWakeTarget(m.ctx, "root", "store"); got.Reach != mailbox.ReachMod {
		t.Fatalf("repeated unknown_agent evicted the row: %+v", got)
	}
}

// T5: two wakes inside the in-flight TTL cannot double-send.
func TestModT5NoDoubleSend(t *testing.T) {
	m := newModRig(t, true)
	m.registerMod(t, "store")
	a, _ := m.queue(t, "store", mailbox.ClassNormal)
	b, _ := m.queue(t, "store", mailbox.ClassNormal)
	if a.Wake != mailbox.WakeSent || b.Wake != mailbox.WakeInFlight || m.ch.delivered() != 1 {
		t.Fatalf("%+v %+v delivered=%d", a, b, m.ch.delivered())
	}
}

// A changed agent id is a new registration even when everything else matches.
func TestModAgentIDChangeReRegisters(t *testing.T) {
	m := newModRig(t, true)
	m.registerMod(t, "store")
	next := joinA("store")
	next.AgentID = "astore-beef"
	if err := m.e.Register(m.ctx, next); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.st.GetWakeTarget(m.ctx, "root", "store"); got.AgentID != "astore-beef" {
		t.Fatalf("stored agent id %q", got.AgentID)
	}
}

// The reason column: every refused wake records why, not only that.
func TestWakeLogRecordsReasonForRefusals(t *testing.T) {
	r := newRig(t, nil)
	out, _ := r.queue(t, "store", mailbox.ClassNormal)
	if out.Reason != mailbox.ReasonNotRegistered {
		t.Fatalf("%+v", out)
	}
	if row := r.lastRow(t, "store", mailbox.TriggerQueue); row.Outcome != mailbox.OutcomeUnreachable || row.Reason != mailbox.ReasonNotRegistered {
		t.Fatalf("queue row %+v", row)
	}
	if row := r.lastRow(t, "store", mailbox.TriggerPoke); row.Reason != mailbox.ReasonNotRegistered {
		t.Fatalf("poke row %+v", row)
	}
	r.register(t, "ok")
	r.queue(t, "ok", mailbox.ClassNormal)
	if row := r.lastRow(t, "ok", mailbox.TriggerQueue); row.Outcome != mailbox.OutcomeSent || row.Reason != "" {
		t.Fatalf("a sent row must carry no reason: %+v", row)
	}
}

// Rotation accounting (a newer credential generation acked) is recorded where
// an operator reads, the detail of
// the sent row in wake_log, produced by the engine, not only the hub's own log.
func TestModGenerationNoteIsRecordedInWakeLog(t *testing.T) {
	m := newModRig(t, true)
	m.ch.detail = mailbox.ReasonModGenerationChanged
	m.registerMod(t, "store")
	out, _ := m.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeSent {
		t.Fatalf("a displaced-but-acked wake is still delivered: %+v", out)
	}
	row := m.lastRow(t, "store", mailbox.TriggerQueue)
	if row.Outcome != mailbox.OutcomeSent || !strings.Contains(row.Detail, mailbox.ReasonModGenerationChanged) || !strings.Contains(row.Detail, "wake_id=") {
		t.Fatalf("%+v", row)
	}
	// and a wake with no generation change carries no such note
	m2 := newModRig(t, true)
	m2.registerMod(t, "store")
	m2.queue(t, "store", mailbox.ClassNormal)
	if row := m2.lastRow(t, "store", mailbox.TriggerQueue); strings.Contains(row.Detail, mailbox.ReasonModGenerationChanged) {
		t.Fatalf("%+v", row)
	}
}
