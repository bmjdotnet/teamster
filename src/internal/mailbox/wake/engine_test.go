package wake_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

type fakeWaker struct {
	mu        sync.Mutex
	bindErr   error
	verifyOK  bool
	verifyWhy string
	wakeErr   error
	transient bool
	reach     string
	startFn   func(pid int) uint64
	verifyFn  func(t mailbox.WakeTarget) wake.VerifyResult
	verifies  int
	texts     []string
}

func (f *fakeWaker) Reach() string {
	if f.reach != "" {
		return f.reach
	}
	return mailbox.ReachSocket
}
func (f *fakeWaker) Bind(ctx context.Context, t *mailbox.WakeTarget) error {
	t.PIDStartTime = 1
	if f.startFn != nil {
		t.PIDStartTime = f.startFn(t.PID)
	}
	return f.bindErr
}
func (f *fakeWaker) Verify(ctx context.Context, t mailbox.WakeTarget) wake.VerifyResult {
	f.mu.Lock()
	f.verifies++
	f.mu.Unlock()
	if f.verifyFn != nil {
		return f.verifyFn(t)
	}
	return wake.VerifyResult{OK: f.verifyOK, Reason: f.verifyWhy, Transient: f.transient}
}
func (f *fakeWaker) Wake(ctx context.Context, t mailbox.WakeTarget, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakeErr != nil {
		return f.wakeErr
	}
	f.texts = append(f.texts, text)
	return nil
}
func (f *fakeWaker) wrote() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.texts) }

type fakeDir struct{ ok bool }

func (d fakeDir) Pokeable(ctx context.Context, root, name string) (bool, error) { return d.ok, nil }

type rig struct {
	e   *wake.Engine
	st  *sqlite.Store
	w   *fakeWaker
	clk *clock
	ctx context.Context
}

func newRig(t *testing.T, mut func(*wake.Config)) *rig {
	t.Helper()
	clk := &clock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	st, err := sqlite.New(":memory:", sqlite.WithClock(clk.now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := wake.DefaultConfig()
	if mut != nil {
		mut(&cfg)
	}
	w := &fakeWaker{verifyOK: true}
	e := wake.New(st, fakeDir{ok: true}, cfg, w)
	e.SetClock(clk.now)
	return &rig{e: e, st: st, w: w, clk: clk, ctx: context.Background()}
}

func (r *rig) register(t *testing.T, name string) {
	t.Helper()
	if err := r.e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: 4242}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) queue(t *testing.T, name, class string) (wake.QueueOutcome, mailbox.QueueResult) {
	t.Helper()
	p := r.e.Plan(r.ctx, "root", name, class)
	res, err := r.st.QueueWithWake(r.ctx, &mailbox.Mail{SessionRoot: "root", ToName: name, FromName: "lead", Body: "x", Class: class}, p.Claim)
	if err != nil {
		t.Fatal(err)
	}
	return r.e.AfterQueue(r.ctx, "root", name, p, res), res
}

func (r *rig) lastRow(t *testing.T, name, trigger string) mailbox.WakeLogRow {
	t.Helper()
	rows, err := r.st.WakeLog(r.ctx, "root", name, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Trigger == trigger {
			return rows[i]
		}
	}
	t.Fatalf("no %s row in %+v", trigger, rows)
	return mailbox.WakeLogRow{}
}

func TestWakeTextPinned(t *testing.T) {
	got, ok := wake.WakeText(3, true, "store")
	want := `mailbox: 3 item(s) waiting, including a STOP request — call mailbox_checkin(agent="store")`
	if !ok || got != want {
		t.Fatalf("%q", got)
	}
	got, _ = wake.WakeText(1, false, "a.b-c_1")
	if got != `mailbox: 1 item(s) waiting — call mailbox_checkin(agent="a.b-c_1")` {
		t.Fatalf("%q", got)
	}
	for _, bad := range []string{"", "Store", "a b", "x\"y", strings.Repeat("a", 65)} {
		if _, ok := wake.WakeText(1, false, bad); ok {
			t.Fatalf("%q must fail NameRe", bad)
		}
	}
}

func TestQueueWakesIdleRecipient(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	out, _ := r.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeSent || out.Reason != "pane" || out.Poke {
		t.Fatalf("%+v", out)
	}
	if r.w.wrote() != 1 || !strings.HasPrefix(r.w.texts[0], `mailbox: 1 item(s) waiting — call mailbox_checkin(agent="store") [wake `) {
		t.Fatalf("%v", r.w.texts)
	}
	out, _ = r.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeInFlight || r.w.wrote() != 1 {
		t.Fatalf("second queue must be in_flight and silent: %+v", out)
	}
}

func TestUnregisteredIsUnreachable(t *testing.T) {
	r := newRig(t, nil)
	out, _ := r.queue(t, "store", mailbox.ClassNormal)
	if out.Wake != mailbox.WakeUnreachable || out.Reason != "not_registered" || !out.Poke {
		t.Fatalf("%+v", out)
	}
	cfg := newRig(t, func(c *wake.Config) { c.Enabled = false })
	cfg.register(t, "store")
	if out, _ = cfg.queue(t, "store", mailbox.ClassNormal); out.Reason != mailbox.ReasonChannelOff {
		t.Fatalf("%+v", out)
	}
	off := newRig(t, func(c *wake.Config) { c.CCSocket = false })
	off.register(t, "store")
	if out, _ = off.queue(t, "store", mailbox.ClassNormal); out.Reason != mailbox.ReasonChannelOff || off.w.wrote() != 0 {
		t.Fatalf("%+v", out)
	}
}

func TestPokeRule01s7(t *testing.T) {
	ctx := context.Background()
	mk := func(pokeable bool) *rig {
		r := newRig(t, nil)
		r.e = wake.New(r.st, fakeDir{ok: pokeable}, wake.DefaultConfig(), r.w)
		r.e.SetClock(r.clk.now)
		if err := r.e.Register(ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "store", Runtime: mailbox.RuntimeClaudeCode,
			Backend: "in_process", Reach: mailbox.ReachNone, Reason: mailbox.ReasonInProcess}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	stamp := func(r *rig) { r.st.SetLastPokeAt(ctx, "root", "store", r.clk.now()) }

	t.Run("a no poke yet", func(t *testing.T) {
		r := mk(true)
		if out, _ := r.queue(t, "store", ""); !out.Poke || out.Reason != mailbox.ReasonInProcess {
			t.Fatalf("%+v", out)
		}
	})
	t.Run("b recent poke covers oldest undelivered", func(t *testing.T) {
		r := mk(true)
		r.queue(t, "store", "")
		r.clk.advance(time.Second)
		stamp(r)
		r.clk.advance(time.Second)
		if out, _ := r.queue(t, "store", ""); out.Poke {
			t.Fatal("a fresh poke already covers M1; no second poke")
		}
	})
	t.Run("c stale poke race", func(t *testing.T) {
		r := mk(true)
		r.queue(t, "store", "")
		r.clk.advance(time.Second)
		stamp(r)
		r.clk.advance(time.Second)
		r.st.Checkin(ctx, "root", "store", 0)
		r.clk.advance(time.Second)
		if out, _ := r.queue(t, "store", ""); !out.Poke {
			t.Fatal("M2 was queued after the poke: poke required")
		}
	})
	t.Run("d poke older than TTL", func(t *testing.T) {
		r := mk(true)
		r.queue(t, "store", "")
		r.clk.advance(time.Second)
		stamp(r)
		r.clk.advance(11 * time.Minute)
		if out, _ := r.queue(t, "store", ""); !out.Poke {
			t.Fatal("expired poke must re-poke")
		}
	})
	t.Run("e not pokeable", func(t *testing.T) {
		r := mk(false)
		if out, _ := r.queue(t, "store", ""); out.Poke {
			t.Fatal("no poke for a non-pokeable recipient")
		}
	})
	t.Run("f non-unreachable outcome", func(t *testing.T) {
		r := newRig(t, nil)
		r.register(t, "store")
		if out, _ := r.queue(t, "store", ""); out.Wake != mailbox.WakeSent || out.Poke {
			t.Fatalf("%+v", out)
		}
		r.e.TurnStarted("root", "store", r.clk.now())
		if out, _ := r.queue(t, "store", ""); out.Wake == mailbox.WakeUnreachable || out.Poke {
			t.Fatalf("%+v", out)
		}
	})
}

func TestIdleSemantics(t *testing.T) {
	r := newRig(t, nil)
	now := r.clk.now()
	if !r.e.Idle("root", "x", now) {
		t.Fatal("unknown is idle")
	}
	r.e.TurnStarted("root", "x", now)
	if r.e.Idle("root", "x", now.Add(time.Second)) {
		t.Fatal("fresh processing is busy")
	}
	r.e.Seen("root", "x", now.Add(200*time.Second))
	if r.e.Idle("root", "x", now.Add(400*time.Second)) {
		t.Fatal("recent event keeps a turn alive")
	}
	if !r.e.Idle("root", "x", now.Add(600*time.Second)) {
		t.Fatal("stale processing is idle (D2)")
	}
	r.e.TurnEnded("root", "x", now.Add(601*time.Second))
	if !r.e.Idle("root", "x", now.Add(602*time.Second)) {
		t.Fatal("ended turn is idle")
	}
}

func TestBlockedStopIsNotATurnEnd(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.e.TurnStarted("root", "store", r.clk.now())
	if out, _ := r.queue(t, "store", ""); out.Wake != mailbox.WakeBusy {
		t.Fatalf("%+v", out)
	}
	block, reason := r.e.StopDecision(r.ctx, "root", "store", false)
	if !block || !strings.Contains(reason, `mailbox_checkin(agent="store")`) {
		t.Fatalf("%v %q", block, reason)
	}
	// the caller did NOT call TurnEnded because it blocked
	p := r.e.Plan(r.ctx, "root", "store", "")
	if p.Outcome != mailbox.WakeBusy {
		t.Fatalf("still busy after a blocked stop: %+v", p)
	}
	rows, _ := r.st.WakeLog(r.ctx, "root", "store", nil)
	var stops int
	for _, row := range rows {
		if row.Outcome == mailbox.OutcomeStopBlock && row.Trigger == mailbox.TriggerStop {
			stops++
		}
	}
	if stops != 1 {
		t.Fatalf("stop_block rows=%d", stops)
	}
}

func TestStopDecisionGuards(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.queue(t, "store", "")
	if b, _ := r.e.StopDecision(r.ctx, "root", "store", true); b {
		t.Fatal("stop_hook_active must never block")
	}
	if b, _ := r.e.StopDecision(r.ctx, "root", "empty", false); b {
		t.Fatal("empty box must not block")
	}
	if b, _ := r.e.StopDecision(r.ctx, "root", "Bad Name", false); b {
		t.Fatal("invalid name must not block")
	}
	if b, _ := r.e.StopDecision(r.ctx, "root", "store", false); !b {
		t.Fatal("undelivered mail blocks")
	}
}

func TestStopMailWhileBusyIsWritten(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.e.TurnStarted("root", "store", r.clk.now())
	p := r.e.Plan(r.ctx, "root", "store", mailbox.ClassStop)
	if !p.Claim.Want || !p.Claim.BypassInFlight {
		t.Fatalf("%+v", p)
	}
	out, _ := r.queue(t, "store", mailbox.ClassStop)
	if out.Wake != mailbox.WakeSent || r.w.wrote() != 1 || !strings.Contains(r.w.texts[0], "STOP") {
		t.Fatalf("%+v %v", out, r.w.texts)
	}
	// and again while in flight (once per STOP mail)
	if out, _ = r.queue(t, "store", mailbox.ClassStop); out.Wake != mailbox.WakeSent {
		t.Fatalf("%+v", out)
	}
}

func TestStaleProcessingIsWakeable(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.e.TurnStarted("root", "store", r.clk.now())
	r.clk.advance(301 * time.Second)
	if out, _ := r.queue(t, "store", ""); out.Wake != mailbox.WakeSent {
		t.Fatalf("%+v", out)
	}
}

func TestNameInvalidNeverWritten(t *testing.T) {
	r := newRig(t, nil)
	if err := r.e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "Bad Name", Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: 4242}); err != nil {
		t.Fatal(err)
	}
	out, _ := r.queue(t, "Bad Name", "")
	if out.Wake != mailbox.WakeUnreachable || out.Reason != mailbox.ReasonNameInvalid || r.w.wrote() != 0 {
		t.Fatalf("%+v", out)
	}
}

func TestRateLimit(t *testing.T) {
	r := newRig(t, func(c *wake.Config) { c.MaxPerHour = 2 })
	r.register(t, "store")
	for i := 0; i < 2; i++ {
		if out, _ := r.queue(t, "store", ""); out.Wake != mailbox.WakeSent {
			t.Fatalf("%d: %+v", i, out)
		}
		r.clk.advance(181 * time.Second)
	}
	out, _ := r.queue(t, "store", "")
	if out.Wake != mailbox.WakeUnreachable || out.Reason != "rate_limited" || r.w.wrote() != 2 {
		t.Fatalf("%+v", out)
	}
	if row := r.lastRow(t, "store", mailbox.TriggerQueue); row.Outcome != mailbox.OutcomeRateLimited {
		t.Fatalf("%+v", row)
	}
}

func TestVerifyFailureEvictsAndReleases(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.w.verifyOK, r.w.verifyWhy = false, mailbox.ReasonIdentity
	out, _ := r.queue(t, "store", "")
	if out.Wake != mailbox.WakeUnreachable || out.Reason != mailbox.ReasonEvicted || r.w.wrote() != 0 {
		t.Fatalf("%+v", out)
	}
	tg, _ := r.st.GetWakeTarget(r.ctx, "root", "store")
	if tg.Reach != mailbox.ReachNone || tg.Reason != mailbox.ReasonIdentity {
		t.Fatalf("%+v", tg)
	}
	ds, _ := r.st.Depth(r.ctx, "root", "store")
	if ds[0].Wake.InFlight {
		t.Fatal("claim must be released")
	}
}

func TestWriteFailureReleases(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.w.wakeErr = errors.New("boom")
	out, _ := r.queue(t, "store", "")
	if out.Wake != mailbox.WakeUnreachable || out.Reason != "write_failed" {
		t.Fatalf("%+v", out)
	}
	r.w.wakeErr = nil
	if out, _ = r.queue(t, "store", ""); out.Wake != mailbox.WakeSent {
		t.Fatalf("released claim must be retryable: %+v", out)
	}
}

func TestRegisterBindFailureIsIdentityMismatch(t *testing.T) {
	r := newRig(t, nil)
	r.w.bindErr = errors.New("argv")
	r.register(t, "store")
	tg, _ := r.st.GetWakeTarget(r.ctx, "root", "store")
	if tg.Reach != mailbox.ReachNone || tg.Reason != mailbox.ReasonIdentity {
		t.Fatalf("%+v", tg)
	}
}

func TestRegisterSkipsUnchangedWrite(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	first, _ := r.st.GetWakeTarget(r.ctx, "root", "store")
	r.clk.advance(time.Minute)
	r.register(t, "store")
	second, _ := r.st.GetWakeTarget(r.ctx, "root", "store")
	if !first.UpdatedAt.Equal(second.UpdatedAt) {
		t.Fatal("an unchanged registration must not rewrite the row")
	}
	if first.PIDStartTime != 1 {
		t.Fatalf("Bind must fill PIDStartTime: %d", first.PIDStartTime)
	}
}

func TestSweep(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	if _, _, err := r.st.Queue(r.ctx, &mailbox.Mail{SessionRoot: "root", ToName: "store", FromName: "lead", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	count := func(outcome string) int {
		rows, _ := r.st.WakeLog(r.ctx, "root", "store", nil)
		n := 0
		for _, row := range rows {
			if row.Outcome == outcome && row.Trigger == mailbox.TriggerSweep {
				n++
			}
		}
		return n
	}
	// SweepMinIdle: just seen => skipped
	r.e.Seen("root", "store", r.clk.now())
	r.e.SweepOnce(r.ctx)
	if r.w.wrote() != 0 {
		t.Fatal("sweep must respect SweepMinIdle")
	}
	r.clk.advance(16 * time.Second)
	// a processing recipient is never swept
	r.e.TurnStarted("root", "store", r.clk.now())
	r.clk.advance(20 * time.Second)
	r.e.SweepOnce(r.ctx)
	if r.w.wrote() != 0 {
		t.Fatal("sweep must not touch a processing recipient")
	}
	r.e.TurnEnded("root", "store", r.clk.now())
	r.clk.advance(16 * time.Second)
	for i := 0; i < 2; i++ {
		r.e.SweepOnce(r.ctx)
		r.clk.advance(181 * time.Second)
	}
	if r.w.wrote() != 2 || count(mailbox.OutcomeSent) != 2 {
		t.Fatalf("wrote=%d sent-rows=%d", r.w.wrote(), count(mailbox.OutcomeSent))
	}
	for i := 0; i < 3; i++ {
		r.e.SweepOnce(r.ctx)
		r.clk.advance(181 * time.Second)
	}
	if r.w.wrote() != 2 {
		t.Fatalf("sweep must stop at K, wrote=%d", r.w.wrote())
	}
	if count(mailbox.OutcomeExhausted) != 1 {
		t.Fatalf("exhausted must be logged once, got %d", count(mailbox.OutcomeExhausted))
	}
}

func TestSweepSkipsUnreachable(t *testing.T) {
	r := newRig(t, nil)
	r.e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "store", Runtime: mailbox.RuntimeClaudeCode,
		Backend: "in_process", Reach: mailbox.ReachNone, Reason: mailbox.ReasonInProcess})
	r.st.Queue(r.ctx, &mailbox.Mail{SessionRoot: "root", ToName: "store", FromName: "lead", Body: "x"})
	r.e.SweepOnce(r.ctx)
	if r.w.wrote() != 0 {
		t.Fatal("unreachable targets are never swept")
	}
}

func TestTransientVerifyKeepsRowDefinitiveEvicts(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.w.verifyOK, r.w.verifyWhy, r.w.transient = false, "app_server_unreachable", true
	out, _ := r.queue(t, "store", "")
	if out.Wake != mailbox.WakeUnreachable || out.Reason != "write_failed" || r.w.wrote() != 0 {
		t.Fatalf("%+v", out)
	}
	tg, _ := r.st.GetWakeTarget(r.ctx, "root", "store")
	if tg.Reach != mailbox.ReachSocket {
		t.Fatalf("a transient verify failure must keep the row: %+v", tg)
	}
	ds, _ := r.st.Depth(r.ctx, "root", "store")
	if ds[0].Wake.InFlight {
		t.Fatal("claim must be released")
	}
	if last := r.lastRow(t, "store", mailbox.TriggerQueue); last.Outcome != mailbox.OutcomeWriteFailed || last.Detail != "app_server_unreachable" {
		t.Fatalf("%+v", last)
	}
	// the sweep can still reach it once verify recovers
	r.w.verifyOK, r.w.transient = true, false
	if out, _ = r.queue(t, "store", ""); out.Wake != mailbox.WakeSent {
		t.Fatalf("%+v", out)
	}
	// definitive failure evicts
	r2 := newRig(t, nil)
	r2.register(t, "store")
	r2.w.verifyOK, r2.w.verifyWhy = false, mailbox.ReasonIdentity
	r2.queue(t, "store", "")
	tg, _ = r2.st.GetWakeTarget(r2.ctx, "root", "store")
	if tg.Reach != mailbox.ReachNone {
		t.Fatalf("definitive failure must evict: %+v", tg)
	}
}

func TestSweepSkipsStaleCodexTarget(t *testing.T) {
	r := newRig(t, nil)
	cw := &fakeWaker{verifyOK: true, reach: mailbox.ReachAppServer}
	e := wake.New(r.st, fakeDir{ok: true}, wake.DefaultConfig(), r.w, cw)
	e.SetClock(r.clk.now)
	if err := e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "cx", Runtime: mailbox.RuntimeCodex,
		Backend: "codex", Reach: mailbox.ReachAppServer, SessionID: "thread"}); err != nil {
		t.Fatal(err)
	}
	r.st.Queue(r.ctx, &mailbox.Mail{SessionRoot: "root", ToName: "cx", FromName: "lead", Body: "x"})
	r.clk.advance(31 * time.Minute) // past CodexLive (30 min), and hookd "restarted": no presence
	e.SweepOnce(r.ctx)
	if cw.wrote() != 0 {
		t.Fatal("sweep must not write to a stale Codex target (M7)")
	}
	ds, _ := r.st.Depth(r.ctx, "root", "cx")
	if ds[0].Wake.Rewakes != 0 {
		t.Fatalf("no claim must have been made: %+v", ds[0].Wake)
	}
	// positive control: a live Codex target is swept
	e.Seen("root", "cx", r.clk.now())
	r.clk.advance(20 * time.Second)
	e.SweepOnce(r.ctx)
	if cw.wrote() != 1 {
		t.Fatalf("live Codex target must be swept, wrote=%d", cw.wrote())
	}
}

func TestRegisterBindFailureIsNotCached(t *testing.T) {
	r := newRig(t, nil)
	r.w.bindErr = errors.New("transient /proc glitch")
	r.register(t, "store")
	tg, _ := r.st.GetWakeTarget(r.ctx, "root", "store")
	if tg.Reach != mailbox.ReachNone {
		t.Fatalf("%+v", tg)
	}
	r.w.bindErr = nil
	r.register(t, "store") // identical event: must NOT be skipped by a stale cache
	tg, _ = r.st.GetWakeTarget(r.ctx, "root", "store")
	if tg.Reach != mailbox.ReachSocket {
		t.Fatalf("recovered registration must be written: %+v", tg)
	}
}

func TestRegisterPrefersNewerProcessUnlessSessionStart(t *testing.T) {
	r := newRig(t, nil)
	r.w.startFn = func(pid int) uint64 { return uint64(pid) } // starttime == pid for the fake
	reg := func(pid int, sessionStart bool) {
		t.Helper()
		if err := r.e.RegisterAt(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "x", Runtime: mailbox.RuntimeClaudeCode,
			Backend: "pane", Reach: mailbox.ReachSocket, PID: pid}, sessionStart); err != nil {
			t.Fatal(err)
		}
	}
	pidOf := func() int { tg, _ := r.st.GetWakeTarget(r.ctx, "root", "x"); return tg.PID }
	reg(200, false)
	reg(100, false) // older process, plain event: must not steal the row
	if pidOf() != 200 {
		t.Fatalf("older process took the row: pid=%d", pidOf())
	}
	reg(200, false)
	reg(100, false)
	if pidOf() != 200 {
		t.Fatalf("flip-flop: pid=%d", pidOf())
	}
	reg(100, true) // SessionStart always wins
	if pidOf() != 100 {
		t.Fatalf("SessionStart must take the row: pid=%d", pidOf())
	}
	reg(300, false) // newer process wins on any event
	if pidOf() != 300 {
		t.Fatalf("newer process must take the row: pid=%d", pidOf())
	}
}

func registerPID(t *testing.T, r *rig, pid int, sessionStart bool) {
	t.Helper()
	if err := r.e.RegisterAt(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "x", Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: pid}, sessionStart); err != nil {
		t.Fatal(err)
	}
}

func storedPID(r *rig) int {
	tg, _ := r.st.GetWakeTarget(r.ctx, "root", "x")
	return tg.PID
}

func TestRegisterDeadNewerRowDoesNotBlockOlderProcess(t *testing.T) {
	r := newRig(t, nil)
	r.w.startFn = func(pid int) uint64 { return uint64(pid) }
	dead := map[int]bool{}
	r.w.verifyFn = func(tg mailbox.WakeTarget) wake.VerifyResult {
		return wake.VerifyResult{OK: !dead[tg.PID]}
	}
	registerPID(t, r, 200, false)
	dead[200] = true // the newer process exited; the older one is still firing events
	registerPID(t, r, 100, false)
	if storedPID(r) != 100 {
		t.Fatalf("a dead newer row must not out-rank a live process: pid=%d", storedPID(r))
	}
}

func TestRegisterCrossBootRowDoesNotBlockNewProcess(t *testing.T) {
	r := newRig(t, nil)
	r.w.startFn = func(pid int) uint64 {
		if pid == 9000 {
			return 4_000_000_000 // pre-reboot process: large ticks since ITS boot
		}
		return 50 // post-reboot process
	}
	r.w.verifyFn = func(tg mailbox.WakeTarget) wake.VerifyResult {
		return wake.VerifyResult{OK: tg.PID != 9000} // pid 9000 does not exist after the reboot
	}
	registerPID(t, r, 9000, false)
	registerPID(t, r, 10, false)
	if storedPID(r) != 10 {
		t.Fatalf("pre-reboot row must not refuse a post-reboot process: pid=%d", storedPID(r))
	}
}

func TestRegisterRefusalIsCached(t *testing.T) {
	r := newRig(t, nil)
	r.w.startFn = func(pid int) uint64 { return uint64(pid) }
	r.w.verifyOK = true
	registerPID(t, r, 200, false)
	registerPID(t, r, 100, false) // refused: one Verify on the current row
	base := r.w.verifies
	for i := 0; i < 5; i++ {
		registerPID(t, r, 100, false)
	}
	if r.w.verifies != base {
		t.Fatalf("repeat events from the refused process must not re-verify: %d -> %d", base, r.w.verifies)
	}
	if storedPID(r) != 200 {
		t.Fatalf("pid=%d", storedPID(r))
	}
	// the refusal expires, so a newer process dying does not strand the older one
	r.clk.advance(31 * time.Second)
	r.w.verifyFn = func(tg mailbox.WakeTarget) wake.VerifyResult { return wake.VerifyResult{OK: tg.PID != 200} }
	registerPID(t, r, 100, false)
	if storedPID(r) != 100 {
		t.Fatalf("expired refusal must be re-evaluated: pid=%d", storedPID(r))
	}
	// SessionStart bypasses a cached refusal
	r2 := newRig(t, nil)
	r2.w.startFn = func(pid int) uint64 { return uint64(pid) }
	r2.w.verifyOK = true
	registerPID(t, r2, 200, false)
	registerPID(t, r2, 100, false)
	registerPID(t, r2, 100, true)
	if storedPID(r2) != 100 {
		t.Fatalf("SessionStart must bypass the refusal cache: pid=%d", storedPID(r2))
	}
}

func TestEvictionClearsRefusalSoOlderProcessRegistersAtOnce(t *testing.T) {
	r := newRig(t, nil)
	r.w.startFn = func(pid int) uint64 { return uint64(pid) }
	r.w.verifyOK = true
	registerPID(t, r, 200, false)
	registerPID(t, r, 100, false) // refused and cached: 200 verifies
	if storedPID(r) != 200 {
		t.Fatalf("pid=%d", storedPID(r))
	}
	r.w.verifyOK, r.w.verifyWhy = false, mailbox.ReasonEvicted // 200 dies; the next queue evicts it
	r.queue(t, "x", "")
	if tg, _ := r.st.GetWakeTarget(r.ctx, "root", "x"); tg.Reach != mailbox.ReachNone {
		t.Fatalf("queue must have evicted the dead row: %+v", tg)
	}
	r.w.verifyOK = true
	registerPID(t, r, 100, false) // same instant: no 30 s wait for the refusal to lapse
	if storedPID(r) != 100 {
		t.Fatalf("eviction must clear the refusal cache: pid=%d", storedPID(r))
	}
}

func mailTo(name string) *mailbox.Mail {
	return &mailbox.Mail{SessionRoot: "root", ToName: name, FromName: "lead", Body: "x"}
}

func TestTurnStartBetweenPlanAndClaimIsBusy(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "x")
	if out, _ := r.queue(t, "x", ""); out.Wake != mailbox.WakeSent || r.w.wrote() != 1 {
		t.Fatalf("first queue must wake: %+v", out)
	}
	p := r.e.Plan(r.ctx, "root", "x", mailbox.ClassNormal) // plans Want: presence still idle
	if !p.Claim.Want {
		t.Fatalf("setup: plan must want a wake: %+v", p)
	}
	r.clk.advance(time.Millisecond)
	r.e.TurnStarted("root", "x", r.clk.now()) // the woken turn's UserPromptSubmit lands now
	res, err := r.st.QueueWithWake(r.ctx, mailTo("x"), p.Claim)
	if err != nil {
		t.Fatal(err)
	}
	out := r.e.AfterQueue(r.ctx, "root", "x", p, res)
	if res.Claimed || res.InFlight || !res.TurnRaced {
		t.Fatalf("claim must be refused as turn_raced: %+v", res)
	}
	if out.Wake != mailbox.WakeBusy || out.Poke || r.w.wrote() != 1 {
		t.Fatalf("want busy, no poke, still one write: %+v wrote=%d", out, r.w.wrote())
	}
	rows, _ := r.st.WakeLog(r.ctx, "root", "x", nil)
	if last := rows[len(rows)-1]; last.Outcome != mailbox.OutcomeBusy || last.Detail != "turn_raced" {
		t.Fatalf("%+v", last)
	}
}

func TestTurnStartBeforePlanIsBusy(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "x")
	r.queue(t, "x", "")
	r.clk.advance(time.Millisecond)
	r.e.TurnStarted("root", "x", r.clk.now())
	p := r.e.Plan(r.ctx, "root", "x", mailbox.ClassNormal)
	if p.Outcome != mailbox.WakeBusy {
		t.Fatalf("a turn started before the plan is busy at Plan: %+v", p)
	}
}

func TestStalePresenceStillWakesAfterGuard(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "x")
	r.e.TurnStarted("root", "x", r.clk.now())
	r.clk.advance(301 * time.Second) // stuck "processing", no new UserPromptSubmit
	out, _ := r.queue(t, "x", "")
	if out.Wake != mailbox.WakeSent || r.w.wrote() != 1 {
		t.Fatalf("D2: a stale turn is idle and the guard must not refuse it: %+v", out)
	}
}

// rewakeHook runs fn just before delegating ClaimRewake: the sweep's
// Idle-then-claim window.
type rewakeHook struct {
	mailbox.MailboxStore
	fn func()
}

func (h rewakeHook) ClaimRewake(ctx context.Context, root, agent string, max int, observed int64) (bool, time.Time, *time.Time, error) {
	h.fn()
	return h.MailboxStore.ClaimRewake(ctx, root, agent, max, observed)
}

func TestSweepTurnStartBetweenIdleAndClaim(t *testing.T) {
	r := newRig(t, nil)
	var e *wake.Engine
	hs := rewakeHook{MailboxStore: r.st, fn: func() {
		r.clk.advance(time.Millisecond)
		e.TurnStarted("root", "x", r.clk.now()) // a turn starts after the sweep's Idle read
	}}
	e = wake.New(hs, fakeDir{ok: true}, wake.DefaultConfig(), r.w)
	e.SetClock(r.clk.now)
	if err := e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "x", Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: 4242}); err != nil {
		t.Fatal(err)
	}
	r.st.Queue(r.ctx, mailTo("x"))
	e.SweepOnce(r.ctx)
	if r.w.wrote() != 0 {
		t.Fatal("sweep must not write into a turn that started between its Idle read and the claim")
	}
	ds, _ := r.st.Depth(r.ctx, "root", "x")
	if ds[0].Wake.Rewakes != 0 || ds[0].Wake.InFlight {
		t.Fatalf("no rewake may be consumed: %+v", ds[0].Wake)
	}
}

var wakeSuffixRe = regexp.MustCompile(` \[wake ([0-9a-f]{8})\]$`)

func TestConsecutiveWakesAreNeverIdentical(t *testing.T) {
	t.Run("queue then queue after a checkin", func(t *testing.T) {
		r := newRig(t, nil)
		r.register(t, "store")
		r.queue(t, "store", "")
		r.st.Checkin(r.ctx, "root", "store", 0)
		r.clk.advance(time.Second)
		r.queue(t, "store", "")
		if r.w.wrote() != 2 || r.w.texts[0] == r.w.texts[1] {
			t.Fatalf("CC drops an identical text within ~30 s: %q", r.w.texts)
		}
	})
	t.Run("queue then sweep", func(t *testing.T) {
		r := newRig(t, nil)
		r.register(t, "store")
		r.queue(t, "store", "")
		r.clk.advance(31 * time.Second) // in-flight TTL (30 s) lapsed: the wake was swallowed
		r.e.SweepOnce(r.ctx)
		if r.w.wrote() != 2 || r.w.texts[0] == r.w.texts[1] {
			t.Fatalf("sweep re-wake must differ from the original: %q", r.w.texts)
		}
		base, _ := wake.WakeText(1, false, "store")
		for _, x := range r.w.texts {
			if !strings.HasPrefix(x, base+" [wake ") {
				t.Fatalf("line must be WakeText + suffix: %q", x)
			}
		}
	})
	t.Run("STOP bypass re-wake", func(t *testing.T) {
		r := newRig(t, nil)
		r.register(t, "store")
		r.queue(t, "store", mailbox.ClassStop)
		r.queue(t, "store", mailbox.ClassStop) // bypasses in-flight: same depth/stop would be identical text
		if r.w.wrote() != 2 || r.w.texts[0] == r.w.texts[1] {
			t.Fatalf("%q", r.w.texts)
		}
	})
}

func TestDedupGuardRegeneratesIdenticalLine(t *testing.T) {
	r := newRig(t, nil)
	seq := []string{"aaaaaaaa", "aaaaaaaa", "bbbbbbbb"}
	calls := 0
	r.e.SetIDFunc(func() string { id := seq[min(calls, len(seq)-1)]; calls++; return id })
	r.register(t, "store")
	r.queue(t, "store", "")
	r.st.Checkin(r.ctx, "root", "store", 0)
	r.clk.advance(time.Second)
	r.queue(t, "store", "")
	m1 := wakeSuffixRe.FindStringSubmatch(r.w.texts[0])
	m2 := wakeSuffixRe.FindStringSubmatch(r.w.texts[1])
	if m1 == nil || m2 == nil || m1[1] != "aaaaaaaa" || m2[1] != "bbbbbbbb" || calls != 3 {
		t.Fatalf("an identical line within the guard must regenerate its id: %q calls=%d", r.w.texts, calls)
	}
}

func TestDedupGuardExpires(t *testing.T) {
	r := newRig(t, nil)
	calls := 0
	r.e.SetIDFunc(func() string { calls++; return "cccccccc" })
	r.register(t, "store")
	r.queue(t, "store", "")
	r.st.Checkin(r.ctx, "root", "store", 0)
	r.clk.advance(wake.DedupGuard + time.Second)
	r.queue(t, "store", "")
	if r.w.wrote() != 2 || r.w.texts[0] != r.w.texts[1] || calls != 2 {
		t.Fatalf("past the guard an identical line is fine and needs no regeneration: %q calls=%d", r.w.texts, calls)
	}
}

func TestSuffixOnWakerPathsNotOnNudgeOrStopBlock(t *testing.T) {
	r := newRig(t, nil)
	cw := &fakeWaker{verifyOK: true, reach: mailbox.ReachAppServer}
	e := wake.New(r.st, fakeDir{ok: true}, wake.DefaultConfig(), r.w, cw)
	e.SetClock(r.clk.now)
	if err := e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "cx", Runtime: mailbox.RuntimeCodex,
		Backend: "codex", Reach: mailbox.ReachAppServer, SessionID: "thread"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Register(r.ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "store", Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: 1}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"cx", "store"} {
		p := e.Plan(r.ctx, "root", n, "")
		res, err := r.st.QueueWithWake(r.ctx, mailTo(n), p.Claim)
		if err != nil {
			t.Fatal(err)
		}
		if out := e.AfterQueue(r.ctx, "root", n, p, res); out.Wake != mailbox.WakeSent {
			t.Fatalf("%s: %+v", n, out)
		}
	}
	for name, w := range map[string]*fakeWaker{"codex_appserver": cw, "cc_socket": r.w} {
		if w.wrote() != 1 || wakeSuffixRe.FindString(w.texts[0]) == "" {
			t.Fatalf("%s path must carry the unique suffix: %q", name, w.texts)
		}
	}
	block, reason := e.StopDecision(r.ctx, "root", "cx", false)
	want, _ := wake.WakeText(1, false, "cx")
	if !block || reason != want || strings.Contains(reason, "[wake") {
		t.Fatalf("Stop-block reason must stay byte-identical to WakeText: %q", reason)
	}
}

func TestWakeIDRecordedInWakeLog(t *testing.T) {
	r := newRig(t, nil)
	r.register(t, "store")
	r.queue(t, "store", "")
	id := wakeSuffixRe.FindStringSubmatch(r.w.texts[0])[1]
	rows, _ := r.st.WakeLog(r.ctx, "root", "store", nil)
	if last := rows[len(rows)-1]; last.Outcome != mailbox.OutcomeSent || last.Detail != "wake_id="+id {
		t.Fatalf("queue sent row must carry the wake id %q: %+v", id, last)
	}
	// and the sweep's sent row
	r.clk.advance(31 * time.Second)
	r.e.SweepOnce(r.ctx)
	id2 := wakeSuffixRe.FindStringSubmatch(r.w.texts[1])[1]
	rows, _ = r.st.WakeLog(r.ctx, "root", "store", nil)
	if last := rows[len(rows)-1]; last.Trigger != mailbox.TriggerSweep || last.Detail != "wake_id="+id2 {
		t.Fatalf("sweep sent row must carry the wake id %q: %+v", id2, last)
	}
}

type failingTargetStore struct{ *sqlite.Store }

func (failingTargetStore) GetWakeTarget(context.Context, string, string) (*mailbox.WakeTarget, error) {
	return nil, errors.New("disk I/O error")
}

func TestPlanSplitsStoreErrorFromNotRegistered(t *testing.T) {
	r := newRig(t, nil)
	e := wake.New(failingTargetStore{r.st}, fakeDir{ok: true}, wake.DefaultConfig(), r.w)
	if p := e.Plan(r.ctx, "root", "ghost", ""); p.Reason != mailbox.ReasonStoreError {
		t.Fatalf("a failed lookup must not read as a registration miss: %+v", p)
	}
	if p := r.e.Plan(r.ctx, "root", "ghost", ""); p.Reason != mailbox.ReasonNotRegistered {
		t.Fatalf("a missing row is not_registered: %+v", p)
	}
}

func TestUnreadPoke(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	ttl := 10 * time.Minute
	for _, c := range []struct {
		name          string
		poke, checkin *time.Time
		want          bool
	}{
		{"no poke", nil, nil, false},
		{"fresh poke no checkin", at(-time.Minute), nil, true},
		{"checkin after poke", at(-time.Minute), at(-time.Second), false},
		{"checkin before poke", at(-time.Second), at(-time.Minute), true},
		{"poke past ttl", at(-ttl), nil, false},
		{"just inside ttl", at(-ttl + time.Second), nil, true},
		{"checkin equals poke", at(-time.Minute), at(-time.Minute), false},
	} {
		if got := wake.UnreadPoke(now, ttl, c.poke, c.checkin); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestPokeHintAndRows(t *testing.T) {
	ctx := context.Background()
	mk := func(pokeable bool) *rig {
		r := newRig(t, nil)
		r.e = wake.New(r.st, fakeDir{ok: pokeable}, wake.DefaultConfig(), r.w)
		r.e.SetClock(r.clk.now)
		if err := r.e.Register(ctx, mailbox.WakeTarget{SessionRoot: "root", AgentName: "store", Runtime: mailbox.RuntimeClaudeCode,
			Backend: "in_process", Reach: mailbox.ReachNone, Reason: mailbox.ReasonInProcess}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("issued then pending", func(t *testing.T) {
		r := mk(true)
		out, res := r.queue(t, "store", "")
		if out.Hint != mailbox.HintPokeRequired || !out.Poke {
			t.Fatalf("%+v", out)
		}
		row := r.lastRow(t, "store", mailbox.TriggerPoke)
		if row.Outcome != mailbox.OutcomePokeIssued || row.MailID == nil || *row.MailID != res.ID ||
			!strings.Contains(row.Detail, "reason=in_process") || !strings.Contains(row.Detail, "idle=1") {
			t.Fatalf("%+v", row)
		}
		r.clk.advance(time.Second)
		r.st.SetLastPokeAt(ctx, "root", "store", r.clk.now())
		r.clk.advance(time.Second)
		out, _ = r.queue(t, "store", "")
		if out.Hint != mailbox.HintPokePending || out.Poke {
			t.Fatalf("%+v", out)
		}
		if row := r.lastRow(t, "store", mailbox.TriggerPoke); row.Outcome != mailbox.OutcomePokeSuppressed ||
			!strings.Contains(row.Detail, "last_checkin_age_s=none") {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("a quiescent poke does not cover later mail", func(t *testing.T) {
		r := mk(true)
		r.st.SetLastPokeAt(ctx, "root", "store", r.clk.now())
		r.clk.advance(time.Second)
		if out, _ := r.queue(t, "store", ""); !out.Poke || out.Hint != mailbox.HintPokeRequired {
			t.Fatalf("mail queued after a poke that covered nothing must be poked: %+v", out)
		}
	})
	t.Run("a busy unreachable recipient is still poked", func(t *testing.T) {
		r := mk(true)
		r.e.TurnStarted("root", "store", r.clk.now())
		if r.e.Idle("root", "store", r.clk.now()) {
			t.Fatal("precondition: the recipient must be mid-turn")
		}
		if out, _ := r.queue(t, "store", ""); !out.Poke || out.Hint != mailbox.HintPokeRequired {
			t.Fatalf("in-process recipients get no Stop-block, so suppressing their poke while busy can strand mail: %+v", out)
		}
	})
	t.Run("not pokeable", func(t *testing.T) {
		r := mk(false)
		out, _ := r.queue(t, "store", "")
		if out.Hint != mailbox.HintNoDeliveryPath || out.Poke || out.Reason != mailbox.ReasonInProcess {
			t.Fatalf("%+v", out)
		}
		if row := r.lastRow(t, "store", mailbox.TriggerPoke); row.Outcome != mailbox.OutcomePokeNotPokeable {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("woken recipients write no poke row", func(t *testing.T) {
		r := newRig(t, nil)
		r.register(t, "store")
		out, _ := r.queue(t, "store", "")
		if out.Hint != mailbox.HintWillWake {
			t.Fatalf("%+v", out)
		}
		rows, _ := r.st.WakeLog(r.ctx, "root", "store", nil)
		for _, row := range rows {
			if row.Trigger == mailbox.TriggerPoke {
				t.Fatalf("unexpected poke row %+v", row)
			}
		}
	})
	t.Run("poke sent", func(t *testing.T) {
		r := mk(true)
		r.e.PokeSent(ctx, "root", "store", "")
		r.e.PokeSent(ctx, "root", "store", "dup")
		rows, _ := r.st.WakeLog(r.ctx, "root", "store", nil)
		if len(rows) != 2 || rows[0].Outcome != mailbox.OutcomePokeSent || rows[0].Detail != "advisory=none" ||
			rows[1].Detail != "advisory=unread_poke" {
			t.Fatalf("%+v", rows)
		}
	})
}
