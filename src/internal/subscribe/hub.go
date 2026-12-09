// Package subscribe is hookd's client-initiated subscription channel.
//
// A consumer (the mod waker today, a host-side daemon or sidecar later) dials
// in, authenticates, and parks a held request. hookd hands wakes to the parked
// request and the consumer acknowledges delivery. The package knows nothing
// about Claude Code mods: the consumer is whatever holds a roster token.
//
// Why dial-in: hookd cannot reach into a Claude process, and a mod's only
// egress is $.http.fetch with a hard 30 s cap it cannot cancel. A held request
// must therefore return well inside that, and a re-dial must be cheap and
// stateless. Every request carries its own credentials and its own acks; the
// only server-side state is the per-session slot below.
//
// The parked request is the liveness signal. There is no heartbeat protocol:
// Verify answers "is a request parked for this session right now", with a grace
// window for the gap between one held request ending and the next beginning.
package subscribe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Defaults. Hold + the consumer's own overhead must stay under the 30 s fetch cap.
const (
	DefaultHold       = 20 * time.Second
	DefaultMaxHold    = 25 * time.Second
	DefaultGrace      = 90 * time.Second
	DefaultAckTimeout = 2 * time.Second
	DefaultRedialWait = 3 * time.Second
	DefaultMaxPending = 64
	// lateAckWindow is how long an abandoned wake is remembered so a late ack
	// can be recorded rather than counted as unknown.
	lateAckWindow = 30 * time.Second
)

// Wake kinds. Kind is explicit so a consumer never infers the join from an
// empty AgentID.
const (
	// KindAgent is Join A: wake one in-process teammate of the session, addressed by agent_id.
	KindAgent = "agent"
	// KindSession is Join B: wake the session's own main conversation (the lead, a pane teammate).
	KindSession = "session"
)

// Options tunes a Hub. Zero values take the defaults above.
type Options struct {
	Hold       time.Duration
	MaxHold    time.Duration
	Grace      time.Duration
	AckTimeout time.Duration
	// RedialWait bounds how long Deliver waits for a subscriber that is between
	// held requests to come back and be handed the wake.
	RedialWait time.Duration
	MaxPending int
	// Entitled reports whether agentID is a member of session. It is consulted
	// only for Join A (non-empty AgentID); Join B is entitled by the slot itself,
	// because the slot exists only for the session its token named.
	//
	// Three answers, not two: (true, nil) entitled; (false, nil) the roster
	// affirmatively says agentID is not in session; (_, err) "do not know"
	// (store down, store not open). Only the second may lead to eviction.
	Entitled func(ctx context.Context, session, agentID string) (bool, error)
	Now      func() time.Time
}

// Target addresses one wake.
//
// Join A: SessionID + AgentID, in-process teammates; AgentID is the roster agent_id `a<name>-<hex>`.
// Join B: SessionID alone (AgentID empty), the lead and pane teammates, whose roster agent_id is "".
// name@team is never a key: the roster has no column holding it.
type Target struct {
	SessionID string
	AgentID   string
}

// Wake is what a consumer is handed.
type Wake struct {
	WakeID    string `json:"wake_id"`
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id,omitempty"`
	Text      string `json:"text"`
	// Attempt is 1 on first hand-out and grows on each re-offer. A consumer
	// must treat wake_id as the idempotency key: a re-offered wake it already
	// handled is re-acked with the recorded outcome, never sent twice.
	Attempt int `json:"attempt"`
	// AckNonce is minted at each hand-out and returned only in the poll
	// response that carried the wake. An ack must echo it: it is what ties an
	// ack to the receipt it answers, because the ack arrives on a different
	// request than the poll. A re-offer is a new hand-out with a new nonce.
	AckNonce string `json:"ack_nonce"`
}

// Ack is a consumer's report on one wake.
type Ack struct {
	WakeID    string `json:"wake_id"`
	AckNonce  string `json:"ack_nonce"`
	Delivered bool   `json:"delivered"`
	Reason    string `json:"reason,omitempty"`
}

// Receipt is what Deliver returns on success.
type Receipt struct {
	WakeID   string
	Attempts int
	// Detail is a space-separated set of notes, empty when there are none:
	//   mod_generation_changed   the generation that received the wake differs
	//                            from the one parked when it was queued: a
	//                            rotation happened. Accounting, not an alert.
	//   unexpected_displacement  a second dialer took a parked request with no
	//                            rotation behind it. The one worth alerting on.
	Detail string
}

// Reasons the channel can surface. These are strings a caller may store.
const (
	// ReasonSlotStaleGeneration: a dial (or goodbye) presenting an OLDER
	// credential generation than the parked request's was refused (HTTP 409).
	// Benign: it only stops a stale credential taking the slot back.
	ReasonSlotStaleGeneration = "slot_stale_generation"
	// ReasonGenerationChanged is rotation accounting. It fires on every session
	// about every 8 h, because that is what a rotation looks like.
	ReasonGenerationChanged = "mod_generation_changed"
	// ReasonUnexpectedDisplacement: a dial took a parked request, presenting the
	// SAME generation from a different process, so neither a rotation nor a
	// reconnect of the same process explains it (a resumed twin, or a second
	// holder of the credential file).
	ReasonUnexpectedDisplacement = "unexpected_displacement"
	ReasonAckUnattributable      = "ack_unattributable"
	ReasonAckStaleHandout        = "ack_stale_handout"
)

// Errors Deliver returns. Use errors.Is / errors.As.
var (
	// ErrNotSubscribed: no subscriber is known for the session, or it has been
	// gone longer than Grace, or it said goodbye. Maps to mod_absent.
	ErrNotSubscribed = errors.New("subscribe: no subscriber for session")
	// ErrNotEntitled: the roster affirmatively says the agent is not a member
	// of the session. Evicts.
	ErrNotEntitled = errors.New("subscribe: agent not entitled in session")
	// ErrEntitlementUnknown: membership could not be determined (a store error
	// or no store). Retryable; never an eviction.
	ErrEntitlementUnknown = errors.New("subscribe: could not determine agent membership")
	// ErrNotHanded: the subscriber is known but did not come back within
	// RedialWait. The wake was withdrawn. Maps to mod_disconnected.
	ErrNotHanded = errors.New("subscribe: subscriber did not re-dial in time")
	// ErrAckTimeout: the wake was handed out but no ack arrived. It may still
	// have been delivered; the engine's retry sends a fresh wake.
	ErrAckTimeout = errors.New("subscribe: no ack for handed wake")
	// ErrBackpressure: too many unacknowledged wakes for the session.
	ErrBackpressure = errors.New("subscribe: session outbox full")
	// ErrClosed: the subscriber said goodbye while the wake was outstanding.
	ErrClosed = errors.New("subscribe: subscriber closed")
	// ErrSlotStaleGeneration: a dial presenting an older generation was refused
	// while a newer one was parked. Returned by Deliver as an additional cause
	// when a refusal is recorded against the session. Benign, retryable.
	ErrSlotStaleGeneration = errors.New("subscribe: " + ReasonSlotStaleGeneration)
	// ErrUnexpectedDisplacement: a second dialer took the slot without a
	// rotation behind it (see ReasonUnexpectedDisplacement). Additional cause on
	// a failed Deliver; on a delivered wake it is a Receipt.Detail note.
	ErrUnexpectedDisplacement = errors.New("subscribe: " + ReasonUnexpectedDisplacement)
	// ErrAckUnattributable: an ack named the wake but presented the wrong
	// principal, or a nonce that was never issued for it. The one worth alerting on.
	ErrAckUnattributable = errors.New("subscribe: " + ReasonAckUnattributable)
	// ErrAckStaleHandout: an ack presented a nonce from a superseded hand-out
	// of the same wake to the same principal. Benign; counted.
	ErrAckStaleHandout = errors.New("subscribe: " + ReasonAckStaleHandout)
)

// causes is an error that carries several: Deliver's timeout errors satisfy
// errors.Is for ErrAckTimeout / ErrNotHanded AND for the more specific cause.
type causes struct {
	msg  string
	errs []error
}

func (c *causes) Error() string   { return c.msg }
func (c *causes) Unwrap() []error { return c.errs }

func withCauses(base error, extra ...error) error {
	errs := []error{base}
	msg := base.Error()
	for _, e := range extra {
		if e != nil {
			errs = append(errs, e)
			msg += " (" + e.Error() + ")"
		}
	}
	if len(errs) == 1 {
		return base
	}
	return &causes{msg: msg, errs: errs}
}

// NotDelivered is returned when the consumer acked the wake as not delivered
// (for example Reason "unknown_agent": the mod could not find the agent).
type NotDelivered struct {
	WakeID string
	Reason string
}

func (e *NotDelivered) Error() string {
	return fmt.Sprintf("subscribe: consumer reported not delivered: %s", e.Reason)
}

// State is a subscriber's liveness as Verify sees it.
type State int

const (
	// Absent: never seen (and past hookd's boot grace), gone past Grace, or said goodbye.
	Absent State = iota
	// Disconnected: not parked right now but inside Grace; keep the row.
	Disconnected
	// Parked: a held request is open for the session.
	Parked
)

func (s State) String() string {
	switch s {
	case Parked:
		return "parked"
	case Disconnected:
		return "disconnected"
	default:
		return "absent"
	}
}

// Status is Verify's answer.
type Status struct {
	State    State
	Reason   string
	LastSeen time.Time
	Client   ClientInfo
	// Refused is ReasonSlotStaleGeneration when a dial was refused since the
	// last successful hand-out; RefusedAt is when.
	Refused   string
	RefusedAt time.Time
	// UnexpectedDisplacements counts unexpected displacements of this session's
	// slot since hookd started; DisplacedAt is the latest.
	UnexpectedDisplacements int
	DisplacedAt             time.Time
}

// Transient reports whether a failure should keep the registry row
// (Disconnected) rather than evict it (Absent).
func (s Status) Transient() bool { return s.State == Disconnected }

// ClientInfo is what the consumer says about itself. It is diagnostic only and
// never used for routing or entitlement.
type ClientInfo struct {
	Kind        string `json:"kind,omitempty"`
	Version     string `json:"version,omitempty"`
	PID         int    `json:"pid,omitempty"`
	// Instance is a random id the consumer generates once per load and sends
	// on every request. A mod cannot learn its pid, so this is how two holders
	// of one credential are told apart. Empty means unknown (an older client).
	Instance string `json:"instance,omitempty"`
	Host        string `json:"host,omitempty"`
	Interactive bool   `json:"interactive"`
}

// PollRequest is one held request. Session is derived from the credential by
// the caller of Poll, never taken from the consumer.
type PollRequest struct {
	Session string
	// Gen is the credential generation the request authenticated with, from
	// the authenticator's issuance order. It is the principal.
	Gen    uint64
	Client ClientInfo
	Hold   time.Duration
	Acks   []Ack
}

// PollResult is what a held request returns.
type PollResult struct {
	Wakes []Wake
	// Superseded: a newer request for the same session replaced this one.
	Superseded bool
	// Closed: the hub closed the subscription (goodbye or shutdown).
	Closed bool
	// Refused is ReasonSlotStaleGeneration when the dial was refused: a newer
	// credential generation holds a parked request for the session.
	Refused string
	Hold    time.Duration
}

type ackResult struct {
	delivered bool
	reason    string
	err       error
}

type wakeRec struct {
	w          Wake
	done       chan ackResult
	handed     chan struct{}
	handedAt   time.Time
	abandoned  bool
	hasHanded  bool
	enqueueGen uint64
	handedGen  uint64
	nonce      string
	oldNonces  map[string]bool
	// rejection is the strongest ack rejection seen: unattributable beats stale.
	rejection error
}

type parker struct {
	notify     chan struct{}
	superseded bool
	closed     bool
	gen        uint64
	pid        int
	instance   string
}

func (p *parker) signal() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

type slot struct {
	session  string
	parked   *parker
	lastSeen time.Time
	everSeen bool
	closed   bool
	gen      uint64
	client   ClientInfo
	refused  string
	refusedAt time.Time
	// unexpected counts displacements no rotation or same-process reconnect
	// explains; unreported is set until a Deliver has reported one.
	unexpected  int
	displacedAt time.Time
	unreported  bool
	rotated     bool
	pending  []*wakeRec
	inflight map[string]*wakeRec
	waiters  []chan struct{}

	polls, handed, redelivered, acked, lateAcks, unknownAcks, superseded int
	refusals, staleHandouts, unattributable, genChanges                  int
}

// Hub is the routing registry and the wake/ack protocol.
type Hub struct {
	opt    Options
	bootAt time.Time
	epoch  string

	mu     sync.Mutex
	slots  map[string]*slot
	lastGC time.Time
	shut   bool
}

// NewHub builds a hub. hookd restarts lose all slots; the boot grace in Verify
// keeps that from reading as mass absence.
func NewHub(opt Options) *Hub {
	if opt.Hold <= 0 {
		opt.Hold = DefaultHold
	}
	if opt.MaxHold <= 0 {
		opt.MaxHold = DefaultMaxHold
	}
	if opt.Grace <= 0 {
		opt.Grace = DefaultGrace
	}
	if opt.AckTimeout <= 0 {
		opt.AckTimeout = DefaultAckTimeout
	}
	if opt.RedialWait <= 0 {
		opt.RedialWait = DefaultRedialWait
	}
	if opt.MaxPending <= 0 {
		opt.MaxPending = DefaultMaxPending
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	h := &Hub{opt: opt, slots: map[string]*slot{}, epoch: randID("e")}
	h.bootAt = opt.Now()
	return h
}

// Epoch identifies this hub instance; a consumer that sees it change knows hookd restarted.
func (h *Hub) Epoch() string { return h.epoch }

// Options returns the effective options.
func (h *Hub) Options() Options { return h.opt }

func randID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s%016x", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b[:])
}

func (h *Hub) slotLocked(session string) *slot {
	sl := h.slots[session]
	if sl == nil {
		sl = &slot{session: session, inflight: map[string]*wakeRec{}}
		h.slots[session] = sl
	}
	return sl
}

func (h *Hub) clampHold(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d > h.opt.MaxHold {
		return h.opt.MaxHold
	}
	return d
}

// holdFor is the hold applied: the default when a request asks for none.
func (h *Hub) holdFor(req time.Duration) time.Duration {
	if req <= 0 {
		return h.opt.Hold
	}
	return h.clampHold(req)
}

// collectLocked moves everything ready for hand-out into the in-flight set and
// returns it. Unacknowledged in-flight wakes whose Deliver is still waiting are
// re-offered: a held request that ended may or may not have reached its client.
func (h *Hub) collectLocked(sl *slot, now time.Time, gen uint64) []Wake {
	var out []Wake
	for _, rec := range sl.inflight {
		if rec.abandoned {
			continue
		}
		rec.w.Attempt++
		h.newNonceLocked(rec)
		rec.handedGen = gen
		sl.redelivered++
		out = append(out, rec.w)
	}
	for _, rec := range sl.pending {
		rec.w.Attempt = 1
		h.newNonceLocked(rec)
		rec.handedGen = gen
		rec.handedAt = now
		rec.hasHanded = true
		close(rec.handed)
		sl.inflight[rec.w.WakeID] = rec
		sl.handed++
		out = append(out, rec.w)
	}
	sl.pending = nil
	if len(out) > 0 {
		sl.refused, sl.refusedAt = "", time.Time{}
	}
	return out
}

// newNonceLocked mints the nonce for a hand-out, remembering the previous one
// so a stale-but-honest ack can be told apart from a forged one.
func (h *Hub) newNonceLocked(rec *wakeRec) {
	if rec.nonce != "" {
		if rec.oldNonces == nil {
			rec.oldNonces = map[string]bool{}
		}
		rec.oldNonces[rec.nonce] = true
	}
	rec.nonce = randID("n")
	rec.w.AckNonce = rec.nonce
}

// applyAcksLocked applies acks presented by principal gen. An ack completes a
// wake only if it names an in-flight wake of this slot, comes from the
// principal the wake was handed to, and echoes the nonce of the CURRENT hand-out.
// Otherwise it is rejected and the rejection recorded on the wake:
// ack_stale_handout for a superseded nonce of the same wake from the same
// principal (benign), ack_unattributable for a wrong principal or a nonce never
// issued for the wake (the alert-worthy one). Returns the number accepted.
func (h *Hub) applyAcksLocked(sl *slot, gen uint64, acks []Ack) (accepted int) {
	for _, a := range acks {
		rec := sl.inflight[a.WakeID]
		if rec == nil {
			sl.unknownAcks++
			continue
		}
		switch {
		case gen != rec.handedGen:
			sl.unattributable++
			rec.rejection = ErrAckUnattributable
			slog.Warn("subscribe: ack from a different credential generation than the hand-out",
				"session", sl.session, "wake_id", a.WakeID, "handed_gen", rec.handedGen, "ack_gen", gen)
			continue
		case a.AckNonce != rec.nonce:
			if rec.oldNonces[a.AckNonce] {
				sl.staleHandouts++
				if rec.rejection == nil {
					rec.rejection = ErrAckStaleHandout
				}
				continue
			}
			sl.unattributable++
			rec.rejection = ErrAckUnattributable
			slog.Warn("subscribe: ack with a nonce never issued for the wake",
				"session", sl.session, "wake_id", a.WakeID, "gen", gen)
			continue
		}
		accepted++
		delete(sl.inflight, a.WakeID)
		if rec.abandoned {
			sl.lateAcks++
			continue
		}
		sl.acked++
		rec.done <- ackResult{delivered: a.Delivered, reason: a.Reason}
	}
	return accepted
}

// Ack applies acknowledgements for session. A wake id belonging to any other
// session is not found in this slot and is counted as unknown, which is what
// keeps a consumer from acking, and so completing, another session's wake.
func (h *Hub) Ack(session string, gen uint64, acks []Ack) (accepted int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sl := h.slots[session]
	if sl == nil {
		return 0
	}
	return h.applyAcksLocked(sl, gen, acks)
}

// Poll serves one held request. It returns immediately if wakes are ready,
// otherwise parks for up to the hold and returns early if a wake arrives.
// ctx is the request context: cancelling it (client gone) unparks.
func (h *Hub) Poll(ctx context.Context, req PollRequest) PollResult {
	now := h.opt.Now()
	h.mu.Lock()
	if h.shut {
		h.mu.Unlock()
		return PollResult{Closed: true}
	}
	h.gcLocked(now)
	sl := h.slotLocked(req.Session)
	// Displacement is authenticated. While a request is parked, a dial from the
	// same credential generation may displace it (a dropped connection, a
	// restart, a resumed twin), and so may a strictly newer generation, which is
	// the authenticator's own issuance order. An older or otherwise different
	// generation is refused, recorded, and changes nothing else about the slot.
	if sl.parked != nil && req.Gen < sl.gen {
		sl.refusals++
		sl.refused, sl.refusedAt = ReasonSlotStaleGeneration, now
		slog.Warn("subscribe: dial refused, a newer credential generation holds the slot",
			"session", req.Session, "held_gen", sl.gen, "dial_gen", req.Gen)
		h.mu.Unlock()
		return PollResult{Refused: ReasonSlotStaleGeneration}
	}
	if sl.parked != nil {
		switch {
		case req.Gen > sl.parked.gen:
			// A newer generation: a rotation. Accounting only.
			sl.genChanges++
			sl.rotated = true
		case differentHolder(sl.parked, req.Client):
			// Same generation, a different holder, no rotation: not the dropped
			// connection of the same mod. The identifiers are self-reported, so
			// this is an alert to look at, not proof; an unreported holder is not
			// flagged. A mod reload gets a new instance id and so reads as a new
			// holder, which is the conservative reading.
			sl.unexpected++
			sl.displacedAt = now
			sl.unreported = true
			slog.Warn("subscribe: unexpected displacement, same credential generation from a different process",
				"session", req.Session, "gen", req.Gen, "parked_instance", sl.parked.instance, "dial_instance", req.Client.Instance,
				"parked_pid", sl.parked.pid, "dial_pid", req.Client.PID)
		}
	}
	sl.gen = req.Gen
	sl.closed = false
	sl.everSeen = true
	sl.lastSeen = now
	sl.client = req.Client
	sl.polls++
	h.applyAcksLocked(sl, req.Gen, req.Acks)

	hold := h.holdFor(req.Hold)
	if wakes := h.collectLocked(sl, now, req.Gen); len(wakes) > 0 {
		h.mu.Unlock()
		return PollResult{Wakes: wakes, Hold: hold}
	}
	if req.Hold < 0 {
		h.mu.Unlock()
		return PollResult{Hold: 0}
	}

	p := &parker{notify: make(chan struct{}, 1), gen: req.Gen, pid: req.Client.PID, instance: req.Client.Instance}
	if old := sl.parked; old != nil {
		old.superseded = true
		sl.superseded++
		old.signal()
	}
	sl.parked = p
	for _, w := range sl.waiters {
		close(w)
	}
	sl.waiters = nil
	h.mu.Unlock()

	timer := time.NewTimer(hold)
	select {
	case <-p.notify:
	case <-timer.C:
	case <-ctx.Done():
	}
	timer.Stop()

	h.mu.Lock()
	defer h.mu.Unlock()
	now = h.opt.Now()
	if sl.parked == p {
		sl.parked = nil
		sl.lastSeen = now
	}
	res := PollResult{Hold: hold, Superseded: p.superseded, Closed: p.closed}
	if p.superseded || p.closed {
		return res
	}
	res.Wakes = h.collectLocked(sl, now, p.gen)
	return res
}

// Bye ends the session's subscription now: the next Verify answers Absent
// without waiting out Grace, and outstanding wakes fail with ErrClosed.
//
// A goodbye from a generation older than the one holding a parked request is
// refused, for the same reason a dial is: it is not the principal.
func (h *Hub) Bye(session string, gen uint64) (ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sl := h.slots[session]
	if sl == nil {
		return true
	}
	if sl.parked != nil && gen < sl.gen {
		sl.refusals++
		sl.refused, sl.refusedAt = ReasonSlotStaleGeneration, h.opt.Now()
		return false
	}
	sl.closed = true
	h.failAllLocked(sl, ErrClosed)
	if sl.parked != nil {
		sl.parked.closed = true
		sl.parked.signal()
	}
	return true
}

func (h *Hub) failAllLocked(sl *slot, err error) {
	for _, rec := range sl.pending {
		rec.done <- ackResult{err: err}
	}
	sl.pending = nil
	for id, rec := range sl.inflight {
		if !rec.abandoned {
			rec.done <- ackResult{err: err}
		}
		delete(sl.inflight, id)
	}
}

// Close releases every parked request so shutdown does not wait out a hold.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shut = true
	for _, sl := range h.slots {
		h.failAllLocked(sl, ErrClosed)
		if sl.parked != nil {
			sl.parked.closed = true
			sl.parked.signal()
		}
	}
}

// Verify answers whether a subscription is parked for session. If the
// subscriber is between held requests (seen inside Grace) it waits up to wait
// for the next one to park, so the gap between two requests does not read as a
// failure. wait <= 0 does not wait.
func (h *Hub) Verify(ctx context.Context, session string, wait time.Duration) Status {
	deadline := h.opt.Now().Add(wait)
	for {
		h.mu.Lock()
		st, w := h.statusLocked(session, h.opt.Now())
		if st.State != Disconnected || w == nil || wait <= 0 {
			h.mu.Unlock()
			return st
		}
		ch := make(chan struct{})
		sl := h.slotLocked(session)
		sl.waiters = append(sl.waiters, ch)
		h.mu.Unlock()

		remaining := deadline.Sub(h.opt.Now())
		if remaining <= 0 {
			h.mu.Lock()
			st, _ = h.statusLocked(session, h.opt.Now())
			h.mu.Unlock()
			return st
		}
		t := time.NewTimer(remaining)
		select {
		case <-ch:
			t.Stop()
		case <-t.C:
			h.mu.Lock()
			st, _ = h.statusLocked(session, h.opt.Now())
			h.mu.Unlock()
			return st
		case <-ctx.Done():
			t.Stop()
			h.mu.Lock()
			st, _ = h.statusLocked(session, h.opt.Now())
			h.mu.Unlock()
			return st
		}
	}
}

// statusLocked returns the status and, for Disconnected, a non-nil marker that
// waiting for a re-park is meaningful.
func (h *Hub) statusLocked(session string, now time.Time) (Status, *struct{}) {
	sl := h.slots[session]
	if sl != nil && sl.parked != nil {
		return Status{State: Parked, Reason: "parked", LastSeen: now, Client: sl.client, Refused: sl.refused, RefusedAt: sl.refusedAt,
			UnexpectedDisplacements: sl.unexpected, DisplacedAt: sl.displacedAt}, nil
	}
	if sl != nil && sl.closed {
		return Status{State: Absent, Reason: "closed", LastSeen: sl.lastSeen, Client: sl.client}, nil
	}
	if sl != nil && sl.everSeen {
		if now.Sub(sl.lastSeen) <= h.opt.Grace {
			return Status{State: Disconnected, Reason: "disconnected", LastSeen: sl.lastSeen, Client: sl.client, Refused: sl.refused, RefusedAt: sl.refusedAt,
			UnexpectedDisplacements: sl.unexpected, DisplacedAt: sl.displacedAt}, &struct{}{}
		}
		return Status{State: Absent, Reason: "past_grace", LastSeen: sl.lastSeen, Client: sl.client}, nil
	}
	if now.Sub(h.bootAt) <= h.opt.Grace {
		return Status{State: Disconnected, Reason: "boot_grace"}, &struct{}{}
	}
	return Status{State: Absent, Reason: "never_seen"}, nil
}

// Deliver hands text to the subscriber for t.SessionID and waits for its ack.
// nil means the consumer reported isDelivered:true. Anything else is an error
// the caller maps to write_failed (ErrNotHanded, ErrAckTimeout, *NotDelivered,
// ErrBackpressure) or to eviction (ErrNotSubscribed, ErrNotEntitled).
//
// Routing is by t.SessionID alone: only the subscriber authenticated for that
// session can ever be handed the wake.
func (h *Hub) Deliver(ctx context.Context, t Target, text string) (Receipt, error) {
	if t.SessionID == "" {
		return Receipt{}, ErrNotSubscribed
	}
	if t.AgentID != "" && h.opt.Entitled != nil {
		ok, err := h.opt.Entitled(ctx, t.SessionID, t.AgentID)
		if err != nil {
			return Receipt{}, fmt.Errorf("%w: %v", ErrEntitlementUnknown, err)
		}
		if !ok {
			return Receipt{}, ErrNotEntitled
		}
	}
	kind := KindSession
	if t.AgentID != "" {
		kind = KindAgent
	}
	rec := &wakeRec{
		w:      Wake{WakeID: randID("w"), Kind: kind, SessionID: t.SessionID, AgentID: t.AgentID, Text: text},
		done:   make(chan ackResult, 1),
		handed: make(chan struct{}),
	}

	now := h.opt.Now()
	h.mu.Lock()
	st, _ := h.statusLocked(t.SessionID, now)
	if st.State == Absent {
		h.mu.Unlock()
		return Receipt{}, ErrNotSubscribed
	}
	// Disconnected includes "never seen, inside hookd's boot grace", which has
	// no slot yet. It must be retryable here exactly as Verify reports it, so
	// the slot is created rather than the wake refused as not subscribed.
	sl := h.slotLocked(t.SessionID)
	if len(sl.pending)+len(sl.inflight) >= h.opt.MaxPending {
		h.mu.Unlock()
		return Receipt{}, ErrBackpressure
	}
	rec.enqueueGen = sl.gen
	sl.pending = append(sl.pending, rec)
	if sl.parked != nil {
		sl.parked.signal()
	}
	h.mu.Unlock()

	hand := time.NewTimer(h.opt.RedialWait)
	defer hand.Stop()
	select {
	case <-rec.handed:
	case r := <-rec.done:
		// Failed while still waiting to be handed out (Bye or Close).
		return h.finish(sl, rec, r)
	case <-hand.C:
		return h.withdraw(sl, rec, ErrNotHanded)
	case <-ctx.Done():
		return h.withdraw(sl, rec, ctx.Err())
	}

	ack := time.NewTimer(h.opt.AckTimeout)
	defer ack.Stop()
	select {
	case r := <-rec.done:
		return h.finish(sl, rec, r)
	case <-ack.C:
	case <-ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case r := <-rec.done:
		return h.finishLocked(sl, rec, r)
	default:
	}
	rec.abandoned = true
	return Receipt{WakeID: rec.w.WakeID}, h.timeoutErrLocked(sl, rec, ErrAckTimeout)
}

// timeoutErrLocked is a timeout that still says why, when the hub knows: a
// rejected ack on this wake, or a refused dial recorded against the session.
func (h *Hub) timeoutErrLocked(sl *slot, rec *wakeRec, base error) error {
	var extra []error
	if rec.rejection != nil {
		extra = append(extra, rec.rejection)
	}
	if sl.refused != "" {
		extra = append(extra, ErrSlotStaleGeneration)
	}
	if sl.unreported {
		extra = append(extra, ErrUnexpectedDisplacement)
	}
	return withCauses(base, extra...)
}

func (h *Hub) finish(sl *slot, rec *wakeRec, r ackResult) (Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.finishLocked(sl, rec, r)
}

func (h *Hub) finishLocked(sl *slot, rec *wakeRec, r ackResult) (Receipt, error) {
	rc := Receipt{WakeID: rec.w.WakeID, Attempts: rec.w.Attempt}
	switch {
	case r.err != nil:
		return rc, r.err
	case !r.delivered:
		return rc, &NotDelivered{WakeID: rec.w.WakeID, Reason: r.reason}
	}
	var notes []string
	if rec.handedGen != rec.enqueueGen {
		notes = append(notes, ReasonGenerationChanged)
		slog.Debug("subscribe: wake delivered by a newer credential generation than queued to (rotation)",
			"wake_id", rec.w.WakeID, "queued_gen", rec.enqueueGen, "handed_gen", rec.handedGen)
	}
	if sl.unreported {
		notes = append(notes, ReasonUnexpectedDisplacement)
		sl.unreported = false
	}
	rc.Detail = strings.Join(notes, " ")
	return rc, nil
}

// withdraw removes a wake that was never handed out. If it was handed in the
// instant before the timer fired, it is abandoned like any unacked wake.
func (h *Hub) withdraw(sl *slot, rec *wakeRec, cause error) (Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, p := range sl.pending {
		if p == rec {
			sl.pending = append(sl.pending[:i], sl.pending[i+1:]...)
			if errors.Is(cause, ErrNotHanded) {
				return Receipt{WakeID: rec.w.WakeID}, h.timeoutErrLocked(sl, rec, cause)
			}
			return Receipt{WakeID: rec.w.WakeID}, cause
		}
	}
	rec.abandoned = true
	return Receipt{WakeID: rec.w.WakeID}, h.timeoutErrLocked(sl, rec, ErrAckTimeout)
}

// gcLocked drops idle slots and expired abandoned wakes. Throttled.
func (h *Hub) gcLocked(now time.Time) {
	if now.Sub(h.lastGC) < time.Minute {
		return
	}
	h.lastGC = now
	for id, sl := range h.slots {
		for wid, rec := range sl.inflight {
			if rec.abandoned && now.Sub(rec.handedAt) > lateAckWindow {
				delete(sl.inflight, wid)
			}
		}
		if sl.parked == nil && len(sl.pending) == 0 && len(sl.inflight) == 0 &&
			now.Sub(sl.lastSeen) > 10*h.opt.Grace {
			delete(h.slots, id)
		}
	}
}

// SlotInfo is a diagnostic snapshot of one session's subscription.
type SlotInfo struct {
	Session                                                              string
	State                                                                State
	LastSeen                                                             time.Time
	Client                                                               ClientInfo
	Pending, Inflight                                                    int
	Polls, Handed, Redelivered, Acked, LateAcks, UnknownAcks, Superseded int
	Refusals, StaleHandouts, Unattributable, GenChanges, Unexpected      int
	Gen                                                                  uint64
}

// Snapshot returns every slot, for diagnostics and tests.
func (h *Hub) Snapshot() []SlotInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.opt.Now()
	out := make([]SlotInfo, 0, len(h.slots))
	for id, sl := range h.slots {
		st, _ := h.statusLocked(id, now)
		out = append(out, SlotInfo{Session: id, State: st.State, LastSeen: sl.lastSeen, Client: sl.client,
			Pending: len(sl.pending), Inflight: len(sl.inflight), Polls: sl.polls, Handed: sl.handed,
			Redelivered: sl.redelivered, Acked: sl.acked, LateAcks: sl.lateAcks,
			UnknownAcks: sl.unknownAcks, Superseded: sl.superseded,
			Refusals: sl.refusals, StaleHandouts: sl.staleHandouts, Unattributable: sl.unattributable,
			GenChanges: sl.genChanges, Unexpected: sl.unexpected, Gen: sl.gen})
	}
	return out
}

// differentHolder reports whether a dial comes from a different holder than the
// parked request, by instance id when both sides sent one, otherwise by pid when
// both sent one, otherwise it cannot tell and says no.
func differentHolder(p *parker, c ClientInfo) bool {
	if p.instance != "" && c.Instance != "" {
		return p.instance != c.Instance
	}
	if p.pid != 0 && c.PID != 0 {
		return p.pid != c.PID
	}
	return false
}
