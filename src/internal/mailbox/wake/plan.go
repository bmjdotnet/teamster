package wake

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

func sameTarget(a, b mailbox.WakeTarget) bool {
	return a.Runtime == b.Runtime && a.Backend == b.Backend && a.Reach == b.Reach && a.Reason == b.Reason &&
		a.PID == b.PID && a.SessionID == b.SessionID && a.AgentID == b.AgentID && a.ParentSessionID == b.ParentSessionID &&
		a.PermissionMode == b.PermissionMode && a.Host == b.Host
}

// Register stores a wake target (last writer wins), binding it via its Waker.
// An unchanged registration skips the store write. Equivalent to
// RegisterAt(ctx, t, false).
func (e *Engine) Register(ctx context.Context, t mailbox.WakeTarget) error {
	return e.RegisterAt(ctx, t, false)
}

// RegisterAt is Register with the event kind: sessionStart is true for a
// SessionStart event. Without it, an event from an older process (lower
// pid_starttime) does not take the row from a live newer one, so two live
// processes sharing a name do not flip-flop the registry (mi8).
func (e *Engine) RegisterAt(ctx context.Context, t mailbox.WakeTarget, sessionStart bool) error {
	k := key(t.SessionRoot, t.AgentName)
	e.mu.Lock()
	prev, ok := e.last[k]
	e.mu.Unlock()
	if ok && sameTarget(prev, t) {
		return nil
	}
	if !sessionStart {
		e.mu.Lock()
		rf, refused := e.refused[k]
		e.mu.Unlock()
		if refused && sameTarget(rf.t, t) && e.now().Sub(rf.at) < refuseTTL {
			return nil
		}
	}
	in := t
	bindFailed := false
	if t.Reach != mailbox.ReachNone {
		if w := e.wakers[t.Reach]; w != nil {
			if err := w.Bind(ctx, &t); err != nil {
				t.Reach, t.Reason = mailbox.ReachNone, mailbox.ReasonIdentity
				bindFailed = true
			}
		}
	}
	if !sessionStart && !bindFailed && t.Reach == mailbox.ReachSocket && t.PIDStartTime != 0 {
		if cur, err := e.st.GetWakeTarget(ctx, t.SessionRoot, t.AgentName); err == nil &&
			cur.Reach == mailbox.ReachSocket && cur.PID != t.PID && cur.PIDStartTime > t.PIDStartTime &&
			e.stillVerifies(ctx, cur) {
			e.mu.Lock()
			e.refused[k] = refusal{t: in, at: e.now()}
			e.mu.Unlock()
			return nil
		}
	}
	t.UpdatedAt = e.now()
	if err := e.st.UpsertWakeTarget(ctx, t); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.refused, k)
	if !bindFailed {
		e.last[k] = in
	}
	e.mu.Unlock()
	return nil
}

// stillVerifies reports whether the stored row's process is demonstrably the
// same live one. starttime is clock ticks since boot, so a row from before a
// reboot, or one whose process has exited, must not out-rank a live process.
func (e *Engine) stillVerifies(ctx context.Context, cur *mailbox.WakeTarget) bool {
	w := e.wakers[cur.Reach]
	return w != nil && w.Verify(ctx, *cur).OK
}

func (e *Engine) forget(root, name string) {
	e.mu.Lock()
	delete(e.last, key(root, name))
	delete(e.refused, key(root, name))
	e.mu.Unlock()
}

func (e *Engine) channelOn(reach string) bool {
	if e.wakers[reach] == nil {
		return false
	}
	switch reach {
	case mailbox.ReachSocket:
		return e.cfg.CCSocket
	case mailbox.ReachAppServer:
		return e.cfg.Codex
	case mailbox.ReachMod:
		return e.cfg.Mod
	}
	return false
}

func unreachable(reason string) Plan {
	return Plan{Outcome: mailbox.WakeUnreachable, Reason: reason}
}

// Plan decides whether and how to wake before the mail is written.
func (e *Engine) Plan(ctx context.Context, root, name, class string) Plan {
	if !e.cfg.Enabled {
		return unreachable(mailbox.ReasonChannelOff)
	}
	t, err := e.st.GetWakeTarget(ctx, root, name)
	if err != nil {
		if errors.Is(err, mailbox.ErrNotFound) {
			return unreachable(mailbox.ReasonNotRegistered)
		}
		return unreachable(mailbox.ReasonStoreError)
	}
	if t.Reach == mailbox.ReachNone {
		r := t.Reason
		if r == "" {
			r = mailbox.ReasonNotRegistered
		}
		return unreachable(r)
	}
	if !e.channelOn(t.Reach) {
		return unreachable(mailbox.ReasonChannelOff)
	}
	if !NameRe.MatchString(name) {
		return unreachable(mailbox.ReasonNameInvalid)
	}
	now := e.now()
	if e.codexStale(t, now) {
		return unreachable(mailbox.ReasonCodexStale)
	}
	if e.cfg.MaxPerHour > 0 {
		since := now.Add(-time.Hour)
		rows, err := e.st.WakeLog(ctx, root, name, &since)
		if err == nil {
			n := 0
			for _, r := range rows {
				if r.Outcome == mailbox.OutcomeSent {
					n++
				}
			}
			if n >= e.cfg.MaxPerHour {
				return unreachable(mailbox.ReasonRateLimited)
			}
		}
	}
	if class == mailbox.ClassStop {
		return Plan{Claim: mailbox.WakeClaim{Want: true, BypassInFlight: true}, Target: t}
	}
	if !e.Idle(root, name, now) {
		return Plan{Outcome: mailbox.WakeBusy, Target: t}
	}
	return Plan{Claim: mailbox.WakeClaim{Want: true, CheckTurn: true, ObservedTurnUS: observedTurnUS(t)}, Target: t}
}

// observedTurnUS is the target's turn_started_at in µs (0 = never). Plan reads
// it BEFORE its Idle read; the claim transaction compares it with the stored
// value, so a turn start between the two refuses the claim (turn_raced).
func observedTurnUS(t *mailbox.WakeTarget) int64 {
	if t == nil || t.TurnStartedAt == nil {
		return 0
	}
	return t.TurnStartedAt.UnixMicro()
}

// codexStale is the M7 liveness gate shared by Plan and the sweep: a Codex
// target whose last sign of life is older than CodexLive is never written to.
func (e *Engine) codexStale(t *mailbox.WakeTarget, now time.Time) bool {
	if t.Reach != mailbox.ReachAppServer {
		return false
	}
	seen := e.lastSeen(t.SessionRoot, t.AgentName)
	if t.UpdatedAt.After(seen) {
		seen = t.UpdatedAt
	}
	return now.Sub(seen) > e.cfg.CodexLive
}

func reachLabel(t *mailbox.WakeTarget) string {
	if t == nil {
		return ""
	}
	if t.Runtime == mailbox.RuntimeCodex {
		return mailbox.RuntimeCodex
	}
	return t.Backend
}

func (e *Engine) logQueue(ctx context.Context, root, name string, r mailbox.QueueResult, outcome, reach, reason, detail string) {
	id := r.ID
	_ = e.st.LogWake(ctx, mailbox.WakeLogRow{SessionRoot: root, AgentName: name, At: e.now(),
		Trigger: mailbox.TriggerQueue, Outcome: outcome, Reach: reach, Reason: logReason(outcome, reason), MailID: &id, Depth: r.Depth, Detail: detail})
}

// logReason is the wake_log reason column: the cause the caller was shown.
// A sent wake's "reason" is the channel label, a busy or in-flight one has
// none, so neither is a cause and neither is recorded.
func logReason(outcome, reason string) string {
	switch outcome {
	case mailbox.OutcomeSent, mailbox.OutcomeBusy, mailbox.OutcomeInFlight:
		return ""
	}
	return reason
}

// deliver runs verify then write for a claimed wake. On failure it releases
// the claim. It returns the final outcome and reason.
func (e *Engine) deliver(ctx context.Context, t *mailbox.WakeTarget, depth int, hasStop bool,
	claimedAt time.Time, prev *time.Time) (outcome, reason, detail string) {
	root, name := t.SessionRoot, t.AgentName
	w := e.wakers[t.Reach]
	release := func() { _ = e.st.ReleaseWake(ctx, root, name, claimedAt, prev) }
	if w == nil {
		release()
		return mailbox.OutcomeUnreachable, mailbox.ReasonChannelOff, ""
	}
	if vr := w.Verify(ctx, *t); !vr.OK {
		why := vr.Reason
		if why == "" {
			why = mailbox.ReasonEvicted
		}
		if vr.Transient {
			release()
			return mailbox.OutcomeWriteFailed, mailbox.ReasonWriteFailed, why
		}
		_ = e.st.EvictWakeTarget(ctx, root, name, why)
		e.forget(root, name)
		release()
		return mailbox.OutcomeEvicted, evictedReason(t.Reach, why), why
	}
	line, id, ok := e.uniqueLine(root, name, depth, hasStop)
	if !ok {
		release()
		return mailbox.OutcomeUnreachable, mailbox.ReasonNameInvalid, ""
	}
	note := ""
	var err error
	if dw, ok := w.(DetailWaker); ok {
		note, err = dw.WakeDetail(ctx, *t, line)
	} else {
		err = w.Wake(ctx, *t, line)
	}
	if err != nil {
		var ev *EvictError
		if errors.As(err, &ev) {
			_ = e.st.EvictWakeTarget(ctx, root, name, ev.Reason)
			e.forget(root, name)
			release()
			return mailbox.OutcomeEvicted, evictedReason(t.Reach, ev.Reason), ev.Reason
		}
		release()
		return mailbox.OutcomeWriteFailed, mailbox.ReasonWriteFailed, err.Error()
	}
	detail = "wake_id=" + id
	if note != "" {
		detail += " " + note
	}
	return mailbox.OutcomeSent, reachLabel(t), detail
}

// evictedReason is the reason a caller is shown for an eviction. The existing
// wakers report "evicted" and keep the specific cause in the detail. A
// subscription-channel eviction reports its own reason (mod_absent and the
// like): the version-boundary gate is that the sender can tell a missing
// channel from every other failure in the response it is already reading.
func evictedReason(reach, why string) string {
	if reach == mailbox.ReachMod {
		return why
	}
	return mailbox.ReasonEvicted
}

// uniqueLine builds the Waker line with a fresh id and applies the DedupGuard:
// a line byte-identical to the last one written to this recipient less than
// DedupGuard ago gets a regenerated id. State is in memory (lost on restart).
func (e *Engine) uniqueLine(root, name string, depth int, hasStop bool) (line, id string, ok bool) {
	k := key(root, name)
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	last := e.lastLine[k]
	for i := 0; i < 8; i++ {
		id = e.newID()
		if line, ok = WakeLine(depth, hasStop, name, id); !ok {
			return "", "", false
		}
		if line != last.line || now.Sub(last.at) >= DedupGuard {
			break
		}
	}
	e.lastLine[k] = writtenLine{line: line, at: now}
	return line, id, true
}

// AfterQueue performs the wake after the mail is written and logs the outcome.
func (e *Engine) AfterQueue(ctx context.Context, root, name string, p Plan, r mailbox.QueueResult) QueueOutcome {
	wake, reason, logOutcome, reach, detail := p.Outcome, p.Reason, "", "", ""
	if p.Target != nil {
		reach = p.Target.Reach
	}
	switch {
	case p.Outcome != "":
		logOutcome = p.Outcome
		if p.Reason == mailbox.ReasonRateLimited {
			logOutcome = mailbox.OutcomeRateLimited
		}
		if wake == mailbox.WakeBusy {
			reason = ""
		}
	case r.Claimed && p.Target != nil:
		var oc string
		oc, reason, detail = e.deliver(ctx, p.Target, r.Depth, r.HasStop, r.ClaimedAt, r.PrevWakeAt)
		logOutcome = oc
		switch oc {
		case mailbox.OutcomeSent:
			wake = mailbox.WakeSent
		default:
			wake = mailbox.WakeUnreachable
		}
	case p.Claim.Want && r.InFlight:
		wake, logOutcome, reason = mailbox.WakeInFlight, mailbox.OutcomeInFlight, ""
	default:
		wake, logOutcome, reason = mailbox.WakeBusy, mailbox.OutcomeBusy, ""
		if r.TurnRaced {
			detail = "turn_raced"
		}
	}
	e.logQueue(ctx, root, name, r, logOutcome, reach, reason, detail)

	out := QueueOutcome{Wake: wake, Reason: reason}
	switch wake {
	case mailbox.WakeSent, mailbox.WakeInFlight, mailbox.WakeBusy:
		out.Hint = mailbox.HintWillWake
	case mailbox.WakeUnreachable:
		out.Hint, out.Poke = e.pokeDecision(ctx, root, name, reason, r)
	}
	return out
}

// pokeDecision decides whether the caller must relay a poke, logs the decision
// as a wake_log poke row, and returns the matching wake_hint.
func (e *Engine) pokeDecision(ctx context.Context, root, name, reason string, r mailbox.QueueResult) (hint string, poke bool) {
	id := r.ID
	row := mailbox.WakeLogRow{SessionRoot: root, AgentName: name, At: e.now(), Trigger: mailbox.TriggerPoke,
		Reason: reason, MailID: &id, Depth: r.Depth}
	now := row.At
	switch {
	case e.dir == nil:
		row.Outcome, row.Detail = mailbox.OutcomePokeNotPokeable, "reason="+reason+" no_directory"
		hint = mailbox.HintNoDeliveryPath
	default:
		ok, err := e.dir.Pokeable(ctx, root, name)
		switch {
		case err != nil:
			row.Outcome, row.Detail = mailbox.OutcomePokeNotPokeable, "reason="+reason+" roster_error"
			hint = mailbox.HintNoDeliveryPath
		case !ok:
			row.Outcome, row.Detail = mailbox.OutcomePokeNotPokeable, "reason="+reason
			hint = mailbox.HintNoDeliveryPath
		case UnreadPoke(now, e.cfg.PokeTTL, r.LastPokeAt, r.LastCheckinAt) && !r.LastPokeAt.Before(r.OldestUndeliveredAt):
			row.Outcome, row.Detail = mailbox.OutcomePokeSuppressed, "reason="+reason+pokeAges(now, r)
			hint = mailbox.HintPokePending
		default:
			row.Outcome, row.Detail = mailbox.OutcomePokeIssued, "reason="+reason+pokeAges(now, r)+" idle="+idleFlag(e.Idle(root, name, now))
			hint, poke = mailbox.HintPokeRequired, true
		}
	}
	_ = e.st.LogWake(ctx, row)
	return hint, poke
}

func idleFlag(idle bool) string {
	if idle {
		return "1"
	}
	return "0"
}

func pokeAges(now time.Time, r mailbox.QueueResult) string {
	age := func(t *time.Time) string {
		if t == nil {
			return "none"
		}
		return strconv.FormatInt(int64(now.Sub(*t).Seconds()), 10)
	}
	return " last_poke_age_s=" + age(r.LastPokeAt) + " last_checkin_age_s=" + age(r.LastCheckinAt)
}

// UnreadPoke reports whether a poke is outstanding for a recipient: the last
// poke was issued less than ttl ago and no check-in has happened since. It is
// the single definition shared by the queue-time suppression and the
// SendMessage-time duplicate-poke advisory. The queue path additionally
// requires the poke to postdate the oldest undelivered mail, so mail arriving
// after a quiescent poke is always poked.
func UnreadPoke(now time.Time, ttl time.Duration, lastPoke, lastCheckin *time.Time) bool {
	if lastPoke == nil || now.Sub(*lastPoke) >= ttl {
		return false
	}
	return lastCheckin == nil || lastPoke.After(*lastCheckin)
}

// PokeMismatch records a poke SendMessage whose body names a different agent
// than the one it was sent to. It is logged under the recipient and is not
// stamped.
func (e *Engine) PokeMismatch(ctx context.Context, root, to, named string) {
	// Load-bearing order: cut first, quote after. The cut can land mid-rune;
	// strconv.Quote then escapes the orphaned bytes and the framing characters,
	// so no invalid UTF-8 or unescaped quote reaches the row. Quoting first and
	// cutting after loses both.
	if len(named) > 64 {
		named = named[:64]
	}
	_ = e.st.LogWake(ctx, mailbox.WakeLogRow{SessionRoot: root, AgentName: to, At: e.now(),
		Trigger: mailbox.TriggerPoke, Outcome: mailbox.OutcomePokeMismatch, Detail: "named=" + strconv.Quote(named)})
}

// PokeSent records that a poke SendMessage reached the hook path, with the
// duplicate-poke advisory shown to the sender (empty = none).
func (e *Engine) PokeSent(ctx context.Context, root, name, advisory string) {
	detail := "advisory=none"
	if advisory != "" {
		detail = "advisory=unread_poke"
	}
	_ = e.st.LogWake(ctx, mailbox.WakeLogRow{SessionRoot: root, AgentName: name, At: e.now(),
		Trigger: mailbox.TriggerPoke, Outcome: mailbox.OutcomePokeSent, Detail: detail})
}

// StopDecision reports whether a Stop event should be answered with a block.
func (e *Engine) StopDecision(ctx context.Context, root, name string, stopHookActive bool) (bool, string) {
	if !e.cfg.Enabled || stopHookActive || !NameRe.MatchString(name) {
		return false, ""
	}
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	ds, err := e.st.Depth(cctx, root, name)
	if err != nil || len(ds) == 0 || ds[0].Depth <= 0 {
		return false, ""
	}
	text, ok := WakeText(ds[0].Depth, ds[0].HasStop, name)
	if !ok {
		return false, ""
	}
	_ = e.st.LogWake(cctx, mailbox.WakeLogRow{SessionRoot: root, AgentName: name, At: e.now(),
		Trigger: mailbox.TriggerStop, Outcome: mailbox.OutcomeStopBlock, Depth: ds[0].Depth})
	return true, text
}
