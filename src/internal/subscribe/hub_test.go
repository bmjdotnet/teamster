package subscribe

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newHub(t *testing.T, o Options) *Hub {
	t.Helper()
	if o.Hold == 0 {
		o.Hold = 2 * time.Second
	}
	if o.AckTimeout == 0 {
		o.AckTimeout = 500 * time.Millisecond
	}
	if o.RedialWait == 0 {
		o.RedialWait = 300 * time.Millisecond
	}
	h := NewHub(o)
	t.Cleanup(h.Close)
	return h
}

func ak(w Wake, delivered bool, reason string) Ack {
	return Ack{WakeID: w.WakeID, AckNonce: w.AckNonce, Delivered: delivered, Reason: reason}
}

var live = ClientInfo{Kind: "test", Interactive: true}

type polled struct{ res PollResult }

func poll(h *Hub, sess string, acks ...Ack) <-chan polled {
	ch := make(chan polled, 1)
	go func() { ch <- polled{h.Poll(context.Background(), PollRequest{Gen: 1, Session: sess, Client: live, Acks: acks})} }()
	return ch
}

func waitParked(t *testing.T, h *Hub, sess string) {
	t.Helper()
	var st Status
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if st = h.Verify(context.Background(), sess, 0); st.State == Parked {
			return
		}
	}
	t.Fatalf("not parked: %+v", st)
}

func TestDeliverJoinAAndJoinB(t *testing.T) {
	for _, tc := range []struct {
		name, agent, kind string
	}{{"join A in-process teammate", "aworker-0123", KindAgent}, {"join B lead or pane teammate", "", KindSession}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHub(t, Options{})
			p := poll(h, "s1")
			waitParked(t, h, "s1")
			done := make(chan error, 1)
			go func() {
				_, err := h.Deliver(context.Background(), Target{SessionID: "s1", AgentID: tc.agent}, "check in")
				done <- err
			}()
			r := (<-p).res
			if len(r.Wakes) != 1 {
				t.Fatalf("wakes = %+v", r.Wakes)
			}
			w := r.Wakes[0]
			if w.Kind != tc.kind || w.AgentID != tc.agent || w.SessionID != "s1" || w.Text != "check in" || w.Attempt != 1 {
				t.Fatalf("wake = %+v", w)
			}
			h.Ack("s1", 1, []Ack{ak(w, true, "")})
			if err := <-done; err != nil {
				t.Fatalf("deliver: %v", err)
			}
		})
	}
}

func TestNotDeliveredAckCarriesReason(t *testing.T) {
	h := newHub(t, Options{})
	p := poll(h, "s1")
	waitParked(t, h, "s1")
	done := make(chan error, 1)
	go func() { _, err := h.Deliver(context.Background(), Target{SessionID: "s1", AgentID: "a1"}, "x"); done <- err }()
	w := (<-p).res.Wakes[0]
	h.Ack("s1", 1, []Ack{ak(w, false, "unknown_agent")})
	var nd *NotDelivered
	if err := <-done; !errors.As(err, &nd) || nd.Reason != "unknown_agent" {
		t.Fatalf("err = %v", err)
	}
}

func TestAckTimeoutThenLateAckIsRecorded(t *testing.T) {
	h := newHub(t, Options{AckTimeout: 100 * time.Millisecond})
	p := poll(h, "s1")
	waitParked(t, h, "s1")
	done := make(chan error, 1)
	go func() { _, err := h.Deliver(context.Background(), Target{SessionID: "s1"}, "x"); done <- err }()
	w := (<-p).res.Wakes[0]
	if err := <-done; !errors.Is(err, ErrAckTimeout) {
		t.Fatalf("err = %v", err)
	}
	h.Ack("s1", 1, []Ack{ak(w, true, "")})
	si := h.Snapshot()[0]
	if si.LateAcks != 1 || si.UnknownAcks != 0 || si.Acked != 0 {
		t.Fatalf("snapshot = %+v", si)
	}
}

// An unacked wake whose held request ended is re-offered to the next one,
// within the window Deliver is still waiting. This is the "recoverable" half.
func TestUnackedWakeIsReofferedOnRedial(t *testing.T) {
	h := newHub(t, Options{AckTimeout: 2 * time.Second})
	p := poll(h, "s1")
	waitParked(t, h, "s1")
	done := make(chan error, 1)
	go func() { _, err := h.Deliver(context.Background(), Target{SessionID: "s1"}, "x"); done <- err }()
	first := (<-p).res.Wakes[0]
	// The consumer never saw that response. It re-dials.
	second := (<-poll(h, "s1")).res.Wakes
	if len(second) != 1 || second[0].WakeID != first.WakeID || second[0].Attempt != 2 {
		t.Fatalf("redelivery = %+v", second)
	}
	// Acks may also ride on the next poll body.
	poll(h, "s1", ak(second[0], true, ""))
	if err := <-done; err != nil {
		t.Fatalf("deliver: %v", err)
	}
}

func TestAckIsIdempotentAndSessionScoped(t *testing.T) {
	h := newHub(t, Options{})
	pa := poll(h, "A")
	poll(h, "B")
	waitParked(t, h, "A")
	waitParked(t, h, "B")
	done := make(chan error, 1)
	go func() { _, err := h.Deliver(context.Background(), Target{SessionID: "A"}, "x"); done <- err }()
	w := (<-pa).res.Wakes[0]
	// B's credential cannot complete A's wake.
	if n := h.Ack("B", 1, []Ack{ak(w, true, "")}); n != 0 {
		t.Fatalf("B acked A's wake: accepted=%d", n)
	}
	select {
	case err := <-done:
		t.Fatalf("deliver completed on a foreign ack: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if n := h.Ack("A", 1, []Ack{ak(w, true, "")}); n != 1 {
		t.Fatalf("A ack accepted=%d", n)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := h.Ack("A", 1, []Ack{ak(w, true, "")}); n != 0 {
		t.Fatalf("duplicate ack accepted=%d", n)
	}
}

// Entitlement: a wake addressed to session A is never handed to B's request.
func TestWakeIsRoutedBySessionOnly(t *testing.T) {
	h := newHub(t, Options{AckTimeout: 100 * time.Millisecond, RedialWait: 100 * time.Millisecond})
	pa := poll(h, "A")
	pb := poll(h, "B")
	waitParked(t, h, "A")
	waitParked(t, h, "B")
	go h.Deliver(context.Background(), Target{SessionID: "A"}, "for A")
	if w := (<-pa).res.Wakes; len(w) != 1 || w[0].Text != "for A" {
		t.Fatalf("A got %+v", w)
	}
	h.Bye("B", 1)
	if r := (<-pb).res; len(r.Wakes) != 0 {
		t.Fatalf("B was handed a wake addressed to A: %+v", r.Wakes)
	}
}

func TestEntitledChecksJoinAOnly(t *testing.T) {
	calls := 0
	h := newHub(t, Options{AckTimeout: 100 * time.Millisecond, Entitled: func(_ context.Context, s, a string) (bool, error) {
		calls++
		return a == "amine", nil
	}})
	poll(h, "s1")
	waitParked(t, h, "s1")
	if _, err := h.Deliver(context.Background(), Target{SessionID: "s1", AgentID: "astranger"}, "x"); !errors.Is(err, ErrNotEntitled) {
		t.Fatalf("stranger: %v", err)
	}
	if h.Snapshot()[0].Pending != 0 {
		t.Fatal("refused wake was queued")
	}
	if _, err := h.Deliver(context.Background(), Target{SessionID: "s1"}, "x"); errors.Is(err, ErrNotEntitled) {
		t.Fatal("join B must not consult the agent membership check")
	}
	if calls != 1 {
		t.Fatalf("Entitled calls = %d", calls)
	}
}

func TestVerifyStatesAndGrace(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := newHub(t, Options{Now: c.now, Grace: 90 * time.Second})
	ctx := context.Background()

	if st := h.Verify(ctx, "ghost", 0); st.State != Disconnected || st.Reason != "boot_grace" {
		t.Fatalf("inside boot grace: %+v", st)
	}
	c.add(91 * time.Second)
	if st := h.Verify(ctx, "ghost", 0); st.State != Absent || st.Reason != "never_seen" {
		t.Fatalf("never seen: %+v", st)
	}

	p := poll(h, "s1")
	waitParked(t, h, "s1")
	h.Bye("s1", 1)
	<-p
	if st := h.Verify(ctx, "s1", 0); st.State != Absent || st.Reason != "closed" {
		t.Fatalf("after bye: %+v", st)
	}

	// A hold that simply ended: seen, not parked, inside grace.
	done := make(chan PollResult, 1)
	go func() {
		done <- h.Poll(ctx, PollRequest{Gen: 1, Session: "s2", Client: live, Hold: 50 * time.Millisecond})
	}()
	<-done
	if st := h.Verify(ctx, "s2", 0); st.State != Disconnected || !st.Transient() {
		t.Fatalf("inside grace: %+v", st)
	}
	c.add(89 * time.Second)
	if st := h.Verify(ctx, "s2", 0); st.State != Disconnected {
		t.Fatalf("89s: %+v", st)
	}
	c.add(2 * time.Second)
	if st := h.Verify(ctx, "s2", 0); st.State != Absent || st.Transient() || st.Reason != "past_grace" {
		t.Fatalf("past grace: %+v", st)
	}
}

func TestVerifyWaitsForRedialGap(t *testing.T) {
	h := newHub(t, Options{})
	h.Poll(context.Background(), PollRequest{Gen: 1, Session: "s1", Client: live, Hold: -1}) // seen, not parked
	if st := h.Verify(context.Background(), "s1", 0); st.State != Disconnected {
		t.Fatalf("precondition: %+v", st)
	}
	go func() { time.Sleep(80 * time.Millisecond); poll(h, "s1") }()
	start := time.Now()
	st := h.Verify(context.Background(), "s1", time.Second)
	if st.State != Parked || time.Since(start) > 600*time.Millisecond {
		t.Fatalf("verify = %+v after %v", st, time.Since(start))
	}
}

func TestVerifyWaitGivesUpAsDisconnected(t *testing.T) {
	h := newHub(t, Options{})
	h.Poll(context.Background(), PollRequest{Gen: 1, Session: "s1", Client: live, Hold: -1})
	if st := h.Verify(context.Background(), "s1", 100*time.Millisecond); st.State != Disconnected {
		t.Fatalf("verify = %+v", st)
	}
}

func TestDeliverWithoutRedialIsWithdrawn(t *testing.T) {
	h := newHub(t, Options{RedialWait: 100 * time.Millisecond})
	h.Poll(context.Background(), PollRequest{Gen: 1, Session: "s1", Client: live, Hold: -1})
	_, err := h.Deliver(context.Background(), Target{SessionID: "s1"}, "x")
	if !errors.Is(err, ErrNotHanded) {
		t.Fatalf("err = %v", err)
	}
	if si := h.Snapshot()[0]; si.Pending != 0 || si.Inflight != 0 {
		t.Fatalf("stale wake left behind: %+v", si)
	}
	// And a later dial must not be handed the withdrawn wake.
	if r := h.Poll(context.Background(), PollRequest{Gen: 1, Session: "s1", Client: live, Hold: 30 * time.Millisecond}); len(r.Wakes) != 0 {
		t.Fatalf("a withdrawn wake was handed to the next dial: %+v", r.Wakes)
	}
}

func TestDeliverToUnknownSessionIsNotSubscribed(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := newHub(t, Options{Now: c.now})
	c.add(time.Hour)
	if _, err := h.Deliver(context.Background(), Target{SessionID: "nobody"}, "x"); !errors.Is(err, ErrNotSubscribed) {
		t.Fatalf("err = %v", err)
	}
}

func TestNewerPollSupersedesOlder(t *testing.T) {
	h := newHub(t, Options{})
	old := poll(h, "s1")
	waitParked(t, h, "s1")
	cur := poll(h, "s1")
	if r := (<-old).res; !r.Superseded {
		t.Fatalf("old = %+v", r)
	}
	waitParked(t, h, "s1")
	go h.Deliver(context.Background(), Target{SessionID: "s1"}, "x")
	if r := (<-cur).res; len(r.Wakes) != 1 {
		t.Fatalf("cur = %+v", r)
	}
}

func TestBackpressure(t *testing.T) {
	h := newHub(t, Options{MaxPending: 2, RedialWait: 50 * time.Millisecond})
	h.Poll(context.Background(), PollRequest{Gen: 1, Session: "s1", Client: live, Hold: -1})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); h.Deliver(context.Background(), Target{SessionID: "s1"}, "x") }()
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := h.Deliver(context.Background(), Target{SessionID: "s1"}, "x"); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("err = %v", err)
	}
	wg.Wait()
}

func TestHoldIsClampedBelowFetchCap(t *testing.T) {
	h := newHub(t, Options{})
	if got := h.holdFor(10 * time.Minute); got != DefaultMaxHold || got >= 30*time.Second {
		t.Fatalf("clamp = %v", got)
	}
	if got := h.holdFor(0); got != 2*time.Second {
		t.Fatalf("default = %v", got)
	}
}

func TestClientGoneUnparks(t *testing.T) {
	h := newHub(t, Options{Hold: 10 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Poll(ctx, PollRequest{Gen: 1, Session: "s1", Client: live}); close(done) }()
	waitParked(t, h, "s1")
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poll did not return after client cancel")
	}
	if st := h.Verify(context.Background(), "s1", 0); st.State == Parked {
		t.Fatal("still parked after client left")
	}
}

func TestCloseReleasesParkedPolls(t *testing.T) {
	h := NewHub(Options{Hold: 10 * time.Second})
	p := poll(h, "s1")
	waitParked(t, h, "s1")
	h.Close()
	select {
	case r := <-p:
		if !r.res.Closed {
			t.Fatalf("res = %+v", r.res)
		}
	case <-time.After(time.Second):
		t.Fatal("close did not release the poll")
	}
}

// Entitlement has three answers. "Don't know" (store error) must be retryable:
// it may never come back as ErrNotEntitled, which the engine turns into an
// eviction that costs the teammate its wake path.
func TestEntitlementUnknownIsRetryableNeverNotEntitled(t *testing.T) {
	h := newHub(t, Options{RedialWait: 50 * time.Millisecond, Entitled: func(context.Context, string, string) (bool, error) {
		return false, errors.New("store down")
	}})
	poll(h, "s1")
	waitParked(t, h, "s1")
	_, err := h.Deliver(context.Background(), Target{SessionID: "s1", AgentID: "a1"}, "x")
	if !errors.Is(err, ErrEntitlementUnknown) || errors.Is(err, ErrNotEntitled) || errors.Is(err, ErrNotSubscribed) {
		t.Fatalf("err = %v", err)
	}
	if si := h.Snapshot()[0]; si.Pending != 0 || si.Inflight != 0 {
		t.Fatalf("a wake was queued without a membership answer: %+v", si)
	}
}

// Inside hookd's boot grace a never-seen session is Disconnected (retry), and
// Deliver must agree with Verify even when no earlier Verify created the slot.
// The engine masks this today only because Verify(wait>0) creates the slot as a
// side effect; this test deliberately calls Deliver first so it cannot be masked.
func TestDeliverInsideBootGraceAgreesWithVerifyWithoutAPriorVerify(t *testing.T) {
	h := newHub(t, Options{RedialWait: 50 * time.Millisecond})
	_, err := h.Deliver(context.Background(), Target{SessionID: "never-seen"}, "x")
	if errors.Is(err, ErrNotSubscribed) {
		t.Fatalf("Deliver evicted a session Verify reports as retryable boot_grace: %v", err)
	}
	if !errors.Is(err, ErrNotHanded) {
		t.Fatalf("want ErrNotHanded (retry), got %v", err)
	}
	if st := h.Verify(context.Background(), "never-seen", 0); st.State != Disconnected || st.Reason != "boot_grace" {
		t.Fatalf("verify = %+v", st)
	}
}
