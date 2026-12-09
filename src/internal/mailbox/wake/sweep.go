package wake

import (
	"context"
	"log/slog"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

// RunSweep ticks every SweepInterval until ctx is done.
func (e *Engine) RunSweep(ctx context.Context) {
	iv := e.cfg.SweepInterval
	if iv <= 0 {
		iv = 60 * time.Second
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if e.cfg.Enabled {
				e.SweepOnce(ctx)
			}
		}
	}
}

// SweepOnce runs one sweep pass over every wakeable box with undelivered mail.
func (e *Engine) SweepOnce(ctx context.Context) {
	cands, err := e.st.ListSweepCandidates(ctx)
	if err != nil {
		slog.Warn("mailbox wake sweep: list candidates", "err", err)
		return
	}
	for _, c := range cands {
		e.sweepOne(ctx, c)
	}
}

func (e *Engine) sweepOne(ctx context.Context, c mailbox.SweepCandidate) {
	now := e.now()
	if !NameRe.MatchString(c.AgentName) {
		return
	}
	// The target is read BEFORE the Idle read so ClaimRewake can refuse if a
	// turn starts in between (same ordering as Plan).
	t, err := e.st.GetWakeTarget(ctx, c.SessionRoot, c.AgentName)
	if err != nil || t.Reach == mailbox.ReachNone || !e.channelOn(t.Reach) {
		return
	}
	if !e.Idle(c.SessionRoot, c.AgentName, now) {
		return
	}
	if seen := e.lastSeen(c.SessionRoot, c.AgentName); !seen.IsZero() && now.Sub(seen) < e.cfg.SweepMinIdle {
		return
	}
	log := func(outcome, reach, reason, detail string) {
		_ = e.st.LogWake(ctx, mailbox.WakeLogRow{SessionRoot: c.SessionRoot, AgentName: c.AgentName, At: now,
			Trigger: mailbox.TriggerSweep, Outcome: outcome, Reach: reach, Reason: logReason(outcome, reason), Depth: c.Depth, Detail: detail})
	}
	if c.Rewakes >= e.cfg.MaxRewakes {
		if first, err := e.st.MarkWakeExhausted(ctx, c.SessionRoot, c.AgentName); err == nil && first {
			log(mailbox.OutcomeExhausted, "", "", "")
		}
		return
	}
	if e.codexStale(t, now) {
		return
	}
	claimed, at, prev, err := e.st.ClaimRewake(ctx, c.SessionRoot, c.AgentName, e.cfg.MaxRewakes, observedTurnUS(t))
	if err != nil || !claimed {
		return
	}
	oc, reason, detail := e.deliver(ctx, t, c.Depth, c.HasStop, at, prev)
	log(oc, t.Reach, reason, detail)
}
