// Package mailbox defines the agent mailbox store contract.
package mailbox

import (
	"context"
	"time"
)

// MailboxStore is the persistence interface of the mailbox concern.
type MailboxStore interface {
	// Queue appends one mail. Returns the mail ID and the recipient's current
	// undelivered depth.
	Queue(ctx context.Context, mail *Mail) (id int64, depth int, err error)

	// Checkin returns all undelivered mail for the agent, marks it delivered,
	// writes a checkin row, and runs the purge. Returns delivered items and
	// the depth before delivery.
	Checkin(ctx context.Context, sessionRoot, agentName string, includeDelivered int) (*CheckinResult, error)

	// Depth returns the undelivered count, oldest age, last checkin time, and
	// has_stop flag for one agent (agentName != "") or all agents in the assembly.
	Depth(ctx context.Context, sessionRoot string, agentName string) ([]DepthResult, error)

	// Inspect is Depth plus by_sender, checkins_last_hour and last_poke_at.
	Inspect(ctx context.Context, sessionRoot string, agentName string) ([]InspectResult, error)

	// History returns all mail and checkin rows for one agent, optionally
	// filtered by since. Bodies are empty after purge.
	History(ctx context.Context, sessionRoot, agentName string, since *time.Time) (*HistoryResult, error)

	// SetLastPokeAt stamps the poke time on a recipient's mailbox.
	SetLastPokeAt(ctx context.Context, sessionRoot, agentName string, at time.Time) error

	// Purge clears bodies of mail delivered more than graceSeconds ago.
	Purge(ctx context.Context, sessionRoot string, graceSeconds int) (purged int, err error)

	// PurgeAll clears expired bodies across every session root, using the
	// store's configured grace window.
	PurgeAll(ctx context.Context) (purged int, err error)

	// QueueWithWake is Queue plus, in the same transaction: upsert mailbox_state,
	// reset rewake_count/wake_exhausted_at, and when c.Want run the claim UPDATE.
	QueueWithWake(ctx context.Context, m *Mail, c WakeClaim) (QueueResult, error)

	// ReleaseWake reverts a failed write (CAS on wake_at == claimedAt).
	ReleaseWake(ctx context.Context, sessionRoot, agent string, claimedAt time.Time, prev *time.Time) error

	// ClaimRewake is the sweep's claim; claimed=false when depth==0, in flight, a turn started since
	// observedTurnUS (the target's turn_started_at in µs, 0 = NULL) was read, or rewake_count >= maxRewakes.
	ClaimRewake(ctx context.Context, sessionRoot, agent string, maxRewakes int, observedTurnUS int64) (claimed bool, claimedAt time.Time, prev *time.Time, err error)

	// MarkWakeExhausted sets wake_exhausted_at if NULL; first reports whether this call set it.
	MarkWakeExhausted(ctx context.Context, sessionRoot, agent string) (first bool, err error)

	// ListSweepCandidates lists wakeable, non-in-flight boxes with undelivered mail across all roots.
	ListSweepCandidates(ctx context.Context) ([]SweepCandidate, error)

	UpsertWakeTarget(ctx context.Context, t WakeTarget) error
	GetWakeTarget(ctx context.Context, sessionRoot, agent string) (*WakeTarget, error)
	EvictWakeTarget(ctx context.Context, sessionRoot, agent, reason string) error
	SetTurnStarted(ctx context.Context, sessionRoot, agent string, at time.Time) error
	LogWake(ctx context.Context, r WakeLogRow) error
	WakeLog(ctx context.Context, sessionRoot, agent string, since *time.Time) ([]WakeLogRow, error)

	Close() error
}
