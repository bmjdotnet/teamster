package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

// inFlightSQL is the single in-flight predicate (spec §1.4.1). It takes two
// bound args, now (µs) and the TTL (µs), and references the unaliased
// mailbox_state row of the enclosing statement.
const inFlightSQL = `mailbox_state.wake_at IS NOT NULL
 AND mailbox_state.wake_at > MAX(
   COALESCE((SELECT t.turn_started_at FROM wake_target t WHERE t.session_root = mailbox_state.session_root AND t.agent_name = mailbox_state.agent_name), 0),
   COALESCE((SELECT MAX(c.at) FROM checkin c WHERE c.session_root = mailbox_state.session_root AND c.to_name = mailbox_state.agent_name), 0))
 AND ? - mailbox_state.wake_at < ?`

// turnStartedSQL is the target's stored turn_started_at (0 when NULL),
// correlated to the enclosing mailbox_state row.
const turnStartedSQL = `COALESCE((SELECT t.turn_started_at FROM wake_target t WHERE t.session_root = mailbox_state.session_root AND t.agent_name = mailbox_state.agent_name), 0)`

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *Store) wakeState(ctx context.Context, root, agent string, now time.Time) (mailbox.WakeState, error) {
	var w mailbox.WakeState
	var reach, reason sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT reach, reason FROM wake_target WHERE session_root = ? AND agent_name = ?`,
		root, agent).Scan(&reach, &reason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return w, err
	}
	w.Reach, w.Reason = reach.String, reason.String
	var wakeAt, exhausted sql.NullInt64
	var rewakes, inflight int
	err = s.db.QueryRowContext(ctx,
		`SELECT wake_at, rewake_count, wake_exhausted_at, CASE WHEN `+inFlightSQL+` THEN 1 ELSE 0 END
		 FROM mailbox_state WHERE session_root = ? AND agent_name = ?`,
		us(now), s.inFlightTTL.Microseconds(), root, agent).Scan(&wakeAt, &rewakes, &exhausted, &inflight)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return w, err
	}
	w.LastWakeAt = optTime(wakeAt)
	w.Rewakes = rewakes
	w.ExhaustedAt = optTime(exhausted)
	w.InFlight = inflight == 1
	return w, nil
}

func (s *Store) ReleaseWake(ctx context.Context, root, agent string, claimedAt time.Time, prev *time.Time) error {
	var p any
	if prev != nil {
		p = us(*prev)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE mailbox_state SET wake_at = ? WHERE session_root = ? AND agent_name = ? AND wake_at = ?`,
		p, root, agent, us(claimedAt))
	return err
}

func (s *Store) ClaimRewake(ctx context.Context, root, agent string, maxRewakes int, observedTurnUS int64) (bool, time.Time, *time.Time, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, time.Time{}, nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO mailbox_state (session_root, agent_name) VALUES (?, ?)`, root, agent); err != nil {
		return false, time.Time{}, nil, err
	}
	var depth int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mail WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL`,
		root, agent).Scan(&depth); err != nil {
		return false, time.Time{}, nil, err
	}
	if depth == 0 {
		return false, time.Time{}, nil, nil
	}
	var prev sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT wake_at FROM mailbox_state WHERE session_root = ? AND agent_name = ?`, root, agent).Scan(&prev); err != nil {
		return false, time.Time{}, nil, err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE mailbox_state SET wake_at = ?, rewake_count = rewake_count + 1
		 WHERE session_root = ? AND agent_name = ? AND rewake_count < ? AND NOT (`+inFlightSQL+`)
		   AND `+turnStartedSQL+` = ?`,
		us(now), root, agent, maxRewakes, us(now), s.inFlightTTL.Microseconds(), observedTurnUS)
	if err != nil {
		return false, time.Time{}, nil, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, time.Time{}, nil, nil
	}
	if err := tx.Commit(); err != nil {
		return false, time.Time{}, nil, err
	}
	return true, fromUS(us(now)), optTime(prev), nil
}

func (s *Store) MarkWakeExhausted(ctx context.Context, root, agent string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE mailbox_state SET wake_exhausted_at = ? WHERE session_root = ? AND agent_name = ? AND wake_exhausted_at IS NULL`,
		us(s.now()), root, agent)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) ListSweepCandidates(ctx context.Context) ([]mailbox.SweepCandidate, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT mail.session_root, mail.to_name, COUNT(*), COALESCE(SUM(mail.class = 'stop'), 0), MIN(mail.created_at),
		        COALESCE(mailbox_state.rewake_count, 0)
		 FROM mail
		 JOIN wake_target ON wake_target.session_root = mail.session_root AND wake_target.agent_name = mail.to_name
		 LEFT JOIN mailbox_state ON mailbox_state.session_root = mail.session_root AND mailbox_state.agent_name = mail.to_name
		 WHERE mail.delivered_at IS NULL AND wake_target.reach != ?
		   AND NOT COALESCE(CASE WHEN `+inFlightSQL+` THEN 1 ELSE 0 END, 0)
		 GROUP BY mail.session_root, mail.to_name
		 ORDER BY mail.session_root, mail.to_name`,
		mailbox.ReachNone, us(s.now()), s.inFlightTTL.Microseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mailbox.SweepCandidate
	for rows.Next() {
		var c mailbox.SweepCandidate
		var stops int
		var oldest int64
		if err := rows.Scan(&c.SessionRoot, &c.AgentName, &c.Depth, &stops, &oldest, &c.Rewakes); err != nil {
			return nil, err
		}
		c.HasStop = stops > 0
		c.OldestUndeliveredAt = fromUS(oldest)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpsertWakeTarget(ctx context.Context, t mailbox.WakeTarget) error {
	if t.SessionRoot == "" || t.AgentName == "" {
		return fmt.Errorf("%w: session_root and agent_name are required", mailbox.ErrValidation)
	}
	at := t.UpdatedAt
	if at.IsZero() {
		at = s.now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO wake_target (session_root, agent_name, runtime, backend, reach, reason, pid, pid_starttime,
		   session_id, agent_id, parent_session_id, permission_mode, host, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(session_root, agent_name) DO UPDATE SET
		   runtime = excluded.runtime, backend = excluded.backend, reach = excluded.reach, reason = excluded.reason,
		   pid = excluded.pid, pid_starttime = excluded.pid_starttime, session_id = excluded.session_id,
		   agent_id = excluded.agent_id, parent_session_id = excluded.parent_session_id, permission_mode = excluded.permission_mode,
		   host = excluded.host, updated_at = excluded.updated_at`,
		t.SessionRoot, t.AgentName, t.Runtime, t.Backend, t.Reach, nullStr(t.Reason), nullInt(int64(t.PID)),
		nullInt(int64(t.PIDStartTime)), nullStr(t.SessionID), nullStr(t.AgentID), nullStr(t.ParentSessionID), nullStr(t.PermissionMode),
		nullStr(t.Host), us(at))
	return err
}

func (s *Store) GetWakeTarget(ctx context.Context, root, agent string) (*mailbox.WakeTarget, error) {
	var (
		t                                   mailbox.WakeTarget
		reason, sid, aid, psid, pmode, host sql.NullString
		pid, pst, turn                      sql.NullInt64
		updated                             int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT session_root, agent_name, runtime, backend, reach, reason, pid, pid_starttime, session_id,
		        agent_id, parent_session_id, permission_mode, host, turn_started_at, updated_at
		 FROM wake_target WHERE session_root = ? AND agent_name = ?`, root, agent).
		Scan(&t.SessionRoot, &t.AgentName, &t.Runtime, &t.Backend, &t.Reach, &reason, &pid, &pst, &sid, &aid, &psid, &pmode, &host, &turn, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mailbox.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.Reason, t.SessionID, t.AgentID, t.ParentSessionID, t.PermissionMode, t.Host = reason.String, sid.String, aid.String, psid.String, pmode.String, host.String
	t.PID, t.PIDStartTime = int(pid.Int64), uint64(pst.Int64)
	t.TurnStartedAt = optTime(turn)
	t.UpdatedAt = fromUS(updated)
	return &t, nil
}

func (s *Store) EvictWakeTarget(ctx context.Context, root, agent, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE wake_target SET reach = ?, reason = ?, updated_at = ? WHERE session_root = ? AND agent_name = ?`,
		mailbox.ReachNone, reason, us(s.now()), root, agent)
	return err
}

func (s *Store) SetTurnStarted(ctx context.Context, root, agent string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE wake_target SET turn_started_at = ? WHERE session_root = ? AND agent_name = ?`, us(at), root, agent)
	return err
}

func (s *Store) LogWake(ctx context.Context, r mailbox.WakeLogRow) error {
	at := r.At
	if at.IsZero() {
		at = s.now()
	}
	var mid any
	if r.MailID != nil {
		mid = *r.MailID
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO wake_log (session_root, agent_name, at, trigger, outcome, reach, reason, mail_id, depth, detail)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.SessionRoot, r.AgentName, us(at), r.Trigger, r.Outcome, nullStr(r.Reach), nullStr(r.Reason), mid, r.Depth, nullStr(r.Detail))
	return err
}

func (s *Store) WakeLog(ctx context.Context, root, agent string, since *time.Time) ([]mailbox.WakeLogRow, error) {
	var sinceUS int64
	if since != nil {
		sinceUS = us(*since)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, session_root, agent_name, at, trigger, outcome, reach, reason, mail_id, depth, detail FROM wake_log
		 WHERE session_root = ? AND agent_name = ? AND at >= ? ORDER BY at, id`, root, agent, sinceUS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mailbox.WakeLogRow
	for rows.Next() {
		var r mailbox.WakeLogRow
		var at int64
		var reach, reason, detail sql.NullString
		var mid sql.NullInt64
		if err := rows.Scan(&r.ID, &r.SessionRoot, &r.AgentName, &at, &r.Trigger, &r.Outcome, &reach, &reason, &mid, &r.Depth, &detail); err != nil {
			return nil, err
		}
		r.At = fromUS(at)
		r.Reach, r.Reason, r.Detail = reach.String, reason.String, detail.String
		if mid.Valid {
			v := mid.Int64
			r.MailID = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
