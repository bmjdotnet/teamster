package mailbox

import (
	"strings"
	"time"
)

const (
	ClassNormal = "normal"
	ClassStop   = "stop"

	MaxBodyBytes       = 32 * 1024
	MaxUndelivered     = 50
	DefaultGraceSecond = 600

	WakeLogRetention = 7 * 24 * time.Hour

	// DefaultInFlightTTL is how long an outstanding wake suppresses another.
	DefaultInFlightTTL = 30 * time.Second
)

const (
	RuntimeClaudeCode = "claude_code"
	RuntimeCodex      = "codex"

	ReachSocket    = "cc_socket"
	ReachAppServer = "codex_appserver"
	ReachMod       = "cc_mod"
	ReachNone      = "unreachable"

	// Backend values as the roster and the hook identity spell them. The wake
	// engine reads them to tell the two identity joins apart: an in-process
	// teammate is addressed by (session_id, agent_id), the lead and a pane
	// teammate by session_id alone.
	BackendInProcess = "in-process"
	BackendLead      = "lead"
	BackendPane      = "pane"

	// ReasonHubNotLocal: the hook event did not come from a process the hub can
	// reach (different host, or a source address that is neither loopback nor a
	// hub interface). ReasonRemote is the pre-rename spelling still present in
	// rows written by older hubs; migration v3 rewrites it, and IsHubNotLocal
	// accepts both.
	ReasonHubNotLocal = "hub_not_local"
	ReasonRemote      = "remote"
	ReasonInProcess   = "in_process"
	ReasonSubagent    = "subagent"
	ReasonBypass      = "bypass_permissions"
	ReasonNameInvalid = "name_invalid"
	ReasonEvicted     = "evicted"
	ReasonIdentity    = "identity_mismatch"
	ReasonChannelOff  = "channel_disabled"
	// ReasonNotRegistered: the store holds no wake target for the recipient.
	ReasonNotRegistered = "not_registered"
	// ReasonNoPID: a hub-local recipient whose client could not report its
	// process id, so no socket can be bound.
	ReasonNoPID = "no_pid"
	// Reasons that are also outcomes share the outcome's definition, so the
	// queue reason and the wake_log outcome cannot drift apart.
	ReasonRateLimited = OutcomeRateLimited
	ReasonWriteFailed = OutcomeWriteFailed
	ReasonCodexStale  = "codex_stale"
	// ReasonStoreError: the wake-target lookup failed for a reason other than a
	// missing row, so nothing is known about the recipient.
	ReasonStoreError = "store_error"

	// Subscription-channel (ReachMod) reasons. mod_absent: no subscriber for
	// the session, or gone past grace. mod_disconnected: a subscriber seen
	// inside grace that is not parked right now (transient). mod_not_entitled:
	// the agent_id is not a roster member of the session. These two evict: the
	// hub proves them from its own state.
	//
	// The rest never evict, and appear only as the wake_log detail of a
	// write_failed row. mod_unknown_agent: the subscriber ASSERTED it could not
	// find the agent; nothing verifies that, so it must not delete a row.
	// ack_stale_handout: an ack for a superseded hand-out, a benign race, counted.
	// ack_unattributable: an ack from the wrong principal or with a nonce never
	// issued for the wake; the signal worth alerting on. slot_stale_generation:
	// a dial presenting an older credential generation than the parked request
	// was refused (benign: a stale holder retrying). unexpected_displacement: a
	// second process with the SAME credential generation took a parked slot, with
	// no rotation or disconnect before it (the displacement alert). The pid is
	// self-reported by the consumer, so it is a thing to look at, not proof, and
	// the first dial after a hookd restart can never be flagged. On a delivered
	// wake it rides the sent row's detail; on a failed one it leads the detail.
	ReasonModAbsent                 = "mod_absent"
	ReasonModDisconnected           = "mod_disconnected"
	ReasonModNotEntitled            = "mod_not_entitled"
	ReasonModUnknownAgent           = "mod_unknown_agent"
	ReasonModAckStaleHandout        = "ack_stale_handout"
	ReasonModAckUnattributable      = "ack_unattributable"
	ReasonModSlotStaleGeneration    = "slot_stale_generation"
	ReasonModUnexpectedDisplacement = "unexpected_displacement"
	// mod_generation_changed rides the detail of a SENT row: the wake was acked
	// by a newer credential generation than the one parked when it was queued.
	// That is what a routine credential rotation looks like (every ~8 h per
	// session), so it is ROTATION ACCOUNTING for explaining what happened and is
	// never an alert. The alert-worthy signal is an unexpected displacement.
	ReasonModGenerationChanged = "mod_generation_changed"

	WakeSent        = "sent"
	WakeInFlight    = "in_flight"
	WakeBusy        = "busy"
	WakeUnreachable = "unreachable"

	TriggerQueue = "queue"
	TriggerSweep = "sweep"
	TriggerStop  = "stop"
	TriggerPoke  = "poke"

	OutcomeSent        = "sent"
	OutcomeInFlight    = "in_flight"
	OutcomeBusy        = "busy"
	OutcomeUnreachable = "unreachable"
	OutcomeWriteFailed = "write_failed"
	OutcomeEvicted     = "evicted"
	OutcomeExhausted   = "exhausted"
	OutcomeRateLimited = "rate_limited"
	OutcomeStopBlock   = "stop_block"

	// wake_log outcomes for Trigger == TriggerPoke.
	OutcomePokeIssued      = "poke_issued"
	OutcomePokeSuppressed  = "poke_suppressed"
	OutcomePokeNotPokeable = "poke_not_pokeable"
	OutcomePokeSent        = "poke_sent"
	OutcomePokeMismatch    = "poke_mismatch"

	// WakeHint is the caller-facing next step, derived only from facts known
	// when mailbox_queue returns. wake_reason carries the cause.
	HintWillWake       = "will_wake"
	HintPokeRequired   = "poke_required"
	HintPokePending    = "poke_pending"
	HintNoDeliveryPath = "no_delivery_path"
)

// IsHubNotLocal reports whether reason is the hub-not-local cause under either
// its current or its legacy spelling.
func IsHubNotLocal(reason string) bool {
	return reason == ReasonHubNotLocal || reason == ReasonRemote
}

// Mail is one append-only mailbox item.
type Mail struct {
	SessionRoot  string
	ToRosterID   *string
	ToName       string
	FromRosterID *string
	FromName     string
	WuID         *string
	Class        string
	Body         string
}

// Item is a stored mail as returned by Checkin and History. Body is empty and
// Purged is true once the body has been purged.
type Item struct {
	ID          int64
	From        string
	To          string
	At          time.Time
	AgeS        int64
	Class       string
	WuID        *string
	Body        string
	BodyBytes   int
	Purged      bool
	DeliveredAt *time.Time
	CheckinID   *int64
}

// CheckinResult is what a check-in delivers.
type CheckinResult struct {
	CheckinID   int64
	Stack       []Item
	Context     []Item
	HasStop     bool
	DepthBefore int
}

// DepthResult summarises one mailbox.
type DepthResult struct {
	Agent            string
	Depth            int
	OldestUnreadAgeS int64
	LastCheckinAt    *time.Time
	HasStop          bool
	Wake             WakeState
}

// SenderCount is one by_sender row of an inspect.
type SenderCount struct {
	From        string
	Undelivered int
	LastAt      time.Time
}

// InspectResult is the heavier per-mailbox view.
type InspectResult struct {
	DepthResult
	OldestUnreadAt   *time.Time
	BySender         []SenderCount
	CheckinsLastHour int
	LastPokeAt       *time.Time
}

// CheckinRecord is one checkin row.
type CheckinRecord struct {
	ID           int64
	ToName       string
	At           time.Time
	DeliveredIDs []int64
	DepthBefore  int
	OldestAgeS   *int64
}

// HistoryResult is the audit view for one agent.
type HistoryResult struct {
	Mail     []Item
	Checkins []CheckinRecord
}

// NormalizeName is the canonical form of an agent name: trimmed, without a
// leading "@", lowercase.
func NormalizeName(n string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(n), "@ "))
}

// WakeTarget is one recipient's wake registration (table wake_target), keyed (SessionRoot, AgentName).
type WakeTarget struct {
	SessionRoot  string
	AgentName    string
	Runtime      string
	Backend      string
	Reach        string
	Reason       string
	PID          int
	PIDStartTime uint64
	SessionID    string
	// AgentID is the roster agent_id (`a<name>-<hex>`) of an in-process
	// teammate: Join A. Empty for the lead and pane teammates, whose roster
	// agent_id is the empty string and who are addressed by SessionID alone
	// (Join B). name@team is never an identity.
	AgentID         string
	ParentSessionID string
	PermissionMode  string
	Host            string
	TurnStartedAt   *time.Time
	UpdatedAt       time.Time
}

// WakeClaim asks QueueWithWake to claim the recipient's wake inside the INSERT transaction.
type WakeClaim struct {
	Want           bool
	BypassInFlight bool
	// CheckTurn makes the claim conditional on no turn having started since
	// Plan observed idle: the stored turn_started_at (µs, 0 = NULL) must still
	// equal ObservedTurnUS. Ignored when BypassInFlight is set (STOP, m2).
	CheckTurn      bool
	ObservedTurnUS int64
}

type QueueResult struct {
	ID         int64
	Depth      int
	HasStop    bool
	Claimed    bool
	ClaimedAt  time.Time
	PrevWakeAt *time.Time
	InFlight   bool
	// TurnRaced: the claim was refused, nothing is in flight, and a turn
	// started between Plan's idle read and the claim. The mail is delivered
	// by the turn's own hooks (busy path).
	TurnRaced           bool
	OldestUndeliveredAt time.Time
	LastPokeAt          *time.Time
	LastCheckinAt       *time.Time
}

// WakeState is the per-recipient wake view (Depth/Inspect, sweep).
type WakeState struct {
	Reach       string
	Reason      string
	LastWakeAt  *time.Time
	InFlight    bool
	Rewakes     int
	ExhaustedAt *time.Time
}

type WakeLogRow struct {
	ID          int64
	SessionRoot string
	AgentName   string
	At          time.Time
	Trigger     string
	Outcome     string
	Reach       string
	// Reason is the cause the caller was shown for a failed or refused wake
	// (wake_reason); empty for sent, busy and in_flight rows.
	Reason string
	MailID *int64
	Depth  int
	Detail string
}

type SweepCandidate struct {
	SessionRoot, AgentName string
	Depth                  int
	HasStop                bool
	OldestUndeliveredAt    time.Time
	Rewakes                int
}
