package wake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

// ModState is a subscription's liveness as the channel reports it.
type ModState int

const (
	// ModParked: a held request is parked for the session now.
	ModParked ModState = iota
	// ModDisconnected: a subscriber was seen inside grace but is not parked
	// right now. Transient: the row is kept and the sweep retries.
	ModDisconnected
	// ModAbsent: never seen, gone past grace, or said goodbye. Not transient.
	ModAbsent
)

// ModChannel is the engine's view of the subscription hub. The hub itself
// cannot be imported here (it depends on config, which depends on this
// package), so the server adapts it.
type ModChannel interface {
	// Verify answers whether a subscriber is parked for session, waiting up to
	// wait for one between two held requests to re-park.
	Verify(ctx context.Context, session string, wait time.Duration) ModState
	// Deliver hands text to the subscriber for session and returns nil only on
	// a delivered ack. agentID is empty for Join B. Errors: ErrModNotSubscribed
	// and ErrModNotEntitled evict; *ModNotDelivered carries the consumer's
	// reason; anything else is a retryable failure.
	//
	// detail is non-empty on a delivered wake that carries a producer-visible
	// note: a space-separated set of the channel's notes. mod_generation_changed
	// is rotation accounting (routine, never an alert).
	Deliver(ctx context.Context, session, agentID, text string) (detail string, err error)
}

var (
	// ErrModNotSubscribed: no subscriber for the session (evict, mod_absent).
	ErrModNotSubscribed = errors.New("wake: no subscriber for session")
	// ErrModNotEntitled: the agent_id is not a member of the session (evict).
	ErrModNotEntitled = errors.New("wake: agent not entitled in session")
	// The three below are retryable and never evict: the row is not proven wrong.
	// ErrModAckUnattributable: an ack for the wake came from the wrong principal
	// or carried a nonce never issued for it (the alert-worthy signal).
	ErrModAckUnattributable = errors.New("wake: ack unattributable")
	// ErrModAckStaleHandout: an honest ack for a superseded hand-out (benign).
	ErrModAckStaleHandout = errors.New("wake: ack for a superseded hand-out")
	// ErrModSlotStaleGeneration: a dial presenting an older credential generation
	// than the parked request's was refused (benign: a stale holder retrying).
	ErrModSlotStaleGeneration = errors.New("wake: dial with a stale credential generation refused")
	// ErrModUnexpectedDisplacement: a second process with the same credential
	// generation took a parked slot with no rotation or disconnect before it.
	// The alert-worthy displacement signal (self-reported pid: look, not proof).
	ErrModUnexpectedDisplacement = errors.New("wake: unexpected displacement of the subscriber")
)

// ModNotDelivered is the consumer's own report that it did not deliver.
type ModNotDelivered struct{ Reason string }

func (e *ModNotDelivered) Error() string {
	return "wake: consumer reported not delivered: " + e.Reason
}

// modUnknownAgent is the reason a consumer gives when the agent is not in its
// own agent list. It is the consumer's word, unverified, so it is a retryable
// failure and never an eviction: otherwise any holder of the session's
// credential could delete the reachability of the recipient class this channel
// exists to serve.
const modUnknownAgent = "unknown_agent"

// EvictError is returned by Waker.Wake when the failure proves the registry
// row wrong rather than the channel flaky: the engine evicts the row instead
// of releasing it for a retry.
type EvictError struct{ Reason string }

func (e *EvictError) Error() string { return "wake: evict: " + e.Reason }

// DefaultModVerifyWait is how long Verify rides out the gap between two held
// requests before calling a subscriber disconnected.
const DefaultModVerifyWait = 1500 * time.Millisecond

// ModWaker wakes a session through the subscription channel.
//
// Two identity joins, never one (BUILD-SPEC section 1):
//
//	Join A  in-process teammate    (SessionID, AgentID)  AgentID = roster a<name>-<hex>
//	Join B  the lead, pane member  (SessionID alone)     roster agent_id is ""
//
// The join is read from the row's Backend, not inferred from an empty AgentID,
// so a Join A row that lost its AgentID is refused instead of silently
// degrading into a wake for the session's main conversation.
type ModWaker struct {
	Channel    ModChannel
	VerifyWait time.Duration
}

// NewModWaker builds a ModWaker over ch.
func NewModWaker(ch ModChannel) *ModWaker {
	return &ModWaker{Channel: ch, VerifyWait: DefaultModVerifyWait}
}

// Reach implements Waker.
func (m *ModWaker) Reach() string { return mailbox.ReachMod }

// join returns the agent id to address, "" meaning Join B.
func join(t mailbox.WakeTarget) (string, error) {
	// The channel's consumer is a Claude Code mod. A row of any other runtime
	// carrying cc_mod is a registration bug, and fails closed rather than
	// waking whatever session id it happens to name.
	if t.Runtime != mailbox.RuntimeClaudeCode {
		return "", fmt.Errorf("wake: runtime %q has no cc_mod channel", t.Runtime)
	}
	if t.SessionID == "" {
		return "", errors.New("wake: cc_mod target has no session id")
	}
	switch t.Backend {
	case mailbox.BackendInProcess:
		if t.AgentID == "" {
			return "", errors.New("wake: in-process cc_mod target has no agent id")
		}
		return t.AgentID, nil
	case mailbox.BackendLead, mailbox.BackendPane:
		if t.AgentID != "" {
			return "", fmt.Errorf("wake: %s cc_mod target must be addressed by session alone", t.Backend)
		}
		return "", nil
	}
	return "", fmt.Errorf("wake: backend %q has no cc_mod join", t.Backend)
}

// Bind implements Waker. There is no /proc work: the parked connection, not a
// pid, is what proves the process.
func (m *ModWaker) Bind(_ context.Context, t *mailbox.WakeTarget) error {
	_, err := join(*t)
	return err
}

// Verify implements Waker. The subscription is the liveness signal:
//
//	parked                        OK
//	disconnected inside grace     transient mod_disconnected (row kept, sweep retries)
//	never seen / past grace       mod_absent (row evicted)
func (m *ModWaker) Verify(ctx context.Context, t mailbox.WakeTarget) VerifyResult {
	if _, err := join(t); err != nil {
		return VerifyResult{Reason: mailbox.ReasonIdentity}
	}
	switch m.Channel.Verify(ctx, t.SessionID, m.VerifyWait) {
	case ModParked:
		return VerifyResult{OK: true}
	case ModDisconnected:
		return VerifyResult{Reason: mailbox.ReasonModDisconnected, Transient: true}
	}
	return VerifyResult{Reason: mailbox.ReasonModAbsent}
}

// Wake implements Waker. nil means the consumer acked delivered.
func (m *ModWaker) Wake(ctx context.Context, t mailbox.WakeTarget, text string) error {
	_, err := m.WakeDetail(ctx, t, text)
	return err
}

// WakeDetail is Wake plus the channel's producer-visible note on a delivered
// wake. The engine uses it when a Waker offers it, so a permitted displacement
// is recorded in wake_log, not only in the hub's own log.
func (m *ModWaker) WakeDetail(ctx context.Context, t mailbox.WakeTarget, text string) (string, error) {
	agentID, err := join(t)
	if err != nil {
		return "", &EvictError{Reason: mailbox.ReasonIdentity}
	}
	detail, err := m.Channel.Deliver(ctx, t.SessionID, agentID, text)
	var nd *ModNotDelivered
	switch {
	case err == nil:
		return detail, nil
	case errors.Is(err, ErrModNotSubscribed):
		return "", &EvictError{Reason: mailbox.ReasonModAbsent}
	case errors.Is(err, ErrModNotEntitled):
		return "", &EvictError{Reason: mailbox.ReasonModNotEntitled}
	case hasRetryableCause(err):
		return "", labelledCauses(err)
	case errors.As(err, &nd) && nd.Reason == modUnknownAgent:
		return "", fmt.Errorf("%s: %w", mailbox.ReasonModUnknownAgent, err)
	}
	return "", err
}

// retryableCauses is the channel's non-evicting failure causes in alert order:
// when several hold at once the first leads the detail and the rest follow, so a
// benign cause can never hide the displacement alert.
var retryableCauses = []struct {
	err    error
	reason string
}{
	{ErrModAckUnattributable, mailbox.ReasonModAckUnattributable},
	{ErrModUnexpectedDisplacement, mailbox.ReasonModUnexpectedDisplacement},
	{ErrModAckStaleHandout, mailbox.ReasonModAckStaleHandout},
	{ErrModSlotStaleGeneration, mailbox.ReasonModSlotStaleGeneration},
}

func hasRetryableCause(err error) bool {
	for _, c := range retryableCauses {
		if errors.Is(err, c.err) {
			return true
		}
	}
	return false
}

// labelledCauses returns a retryable error whose text leads with the first
// cause's reason ("reason: ...") and names the others after it.
func labelledCauses(err error) error {
	var reasons []string
	for _, c := range retryableCauses {
		if errors.Is(err, c.err) {
			reasons = append(reasons, c.reason)
		}
	}
	also := ""
	if len(reasons) > 1 {
		also = " (also " + strings.Join(reasons[1:], " ") + ")"
	}
	return fmt.Errorf("%s: %w%s", reasons[0], err, also)
}
