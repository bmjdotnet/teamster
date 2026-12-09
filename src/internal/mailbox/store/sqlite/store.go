// Package sqlite is the SQLite backend of the mailbox store.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	_ "modernc.org/sqlite"
)

var _ mailbox.MailboxStore = (*Store)(nil)

var memDBCounter int64

// Store is the SQLite-backed mailbox store.
type Store struct {
	db           *sql.DB
	graceSeconds int
	now          func() time.Time
	inFlightTTL  time.Duration

	afterClaim func() error // test seam: runs inside QueueWithWake after the claim UPDATE
}

// Option configures a Store.
type Option func(*Store)

// WithPurgeGrace sets the grace window Checkin applies when purging.
func WithPurgeGrace(seconds int) Option { return func(s *Store) { s.graceSeconds = seconds } }

// WithInFlightTTL sets the wake in-flight TTL (default mailbox.DefaultInFlightTTL).
func WithInFlightTTL(d time.Duration) Option { return func(s *Store) { s.inFlightTTL = d } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// New opens (creating if needed) the mailbox database at path, or an isolated
// in-memory database for ":memory:", and runs migrations.
func New(path string, opts ...Option) (*Store, error) {
	dsn := path
	if path == ":memory:" || path == "" {
		n := atomic.AddInt64(&memDBCounter, 1)
		dsn = fmt.Sprintf("file:sqlite-mailbox-%d-%d?mode=memory&cache=shared", time.Now().UnixNano(), n)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("set busy_timeout: %w", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("set journal_mode: %w", err)
	}
	mctx, mcancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer mcancel()
	if err := migrate(mctx, db); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("migrate: %w", err)
	}
	s := &Store{db: db, graceSeconds: mailbox.DefaultGraceSecond, now: time.Now, inFlightTTL: mailbox.DefaultInFlightTTL}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func us(t time.Time) int64 { return t.UTC().UnixMicro() }

func fromUS(v int64) time.Time { return time.UnixMicro(v).UTC() }

func optTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromUS(v.Int64)
	return &t
}

func (s *Store) Queue(ctx context.Context, m *mailbox.Mail) (int64, int, error) {
	r, err := s.QueueWithWake(ctx, m, mailbox.WakeClaim{})
	if err != nil {
		return 0, 0, err
	}
	return r.ID, r.Depth, nil
}

// QueueWithWake appends one mail and, in the same transaction, resets the
// re-wake budget and optionally claims the recipient's wake.
func (s *Store) QueueWithWake(ctx context.Context, m *mailbox.Mail, c mailbox.WakeClaim) (mailbox.QueueResult, error) {
	if m == nil {
		return mailbox.QueueResult{}, fmt.Errorf("%w: nil mail", mailbox.ErrValidation)
	}
	if m.SessionRoot == "" || m.ToName == "" || m.FromName == "" {
		return mailbox.QueueResult{}, fmt.Errorf("%w: session_root, to and from are required", mailbox.ErrValidation)
	}
	if m.Body == "" {
		return mailbox.QueueResult{}, fmt.Errorf("%w: body must not be empty", mailbox.ErrValidation)
	}
	if len(m.Body) > mailbox.MaxBodyBytes {
		return mailbox.QueueResult{}, fmt.Errorf("%w: body exceeds %d byte cap", mailbox.ErrValidation, mailbox.MaxBodyBytes)
	}
	class := m.Class
	if class == "" {
		class = mailbox.ClassNormal
	}
	if class != mailbox.ClassNormal && class != mailbox.ClassStop {
		return mailbox.QueueResult{}, fmt.Errorf("%w: class must be normal or stop", mailbox.ErrValidation)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mailbox.QueueResult{}, err
	}
	defer tx.Rollback() //nolint:errcheck

	var depth int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mail WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL`,
		m.SessionRoot, m.ToName).Scan(&depth); err != nil {
		return mailbox.QueueResult{}, err
	}
	if depth >= mailbox.MaxUndelivered {
		return mailbox.QueueResult{}, fmt.Errorf("%w: mailbox for %q already holds %d undelivered mail (cap %d)",
			mailbox.ErrValidation, m.ToName, depth, mailbox.MaxUndelivered)
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO mail (session_root, to_roster_id, to_name, from_roster_id, from_name, wu_id, class, body, body_bytes, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.SessionRoot, m.ToRosterID, m.ToName, m.FromRosterID, m.FromName, m.WuID, class,
		m.Body, len(m.Body), us(s.now()))
	if err != nil {
		return mailbox.QueueResult{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return mailbox.QueueResult{}, err
	}
	nowT := s.now()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO mailbox_state (session_root, agent_name, rewake_count, wake_exhausted_at) VALUES (?, ?, 0, NULL)
		 ON CONFLICT(session_root, agent_name) DO UPDATE SET rewake_count = 0, wake_exhausted_at = NULL`,
		m.SessionRoot, m.ToName); err != nil {
		return mailbox.QueueResult{}, err
	}
	res2 := mailbox.QueueResult{ID: id, Depth: depth + 1}
	if c.Want {
		var prev sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT wake_at FROM mailbox_state WHERE session_root = ? AND agent_name = ?`,
			m.SessionRoot, m.ToName).Scan(&prev); err != nil {
			return mailbox.QueueResult{}, err
		}
		bypass, checkTurn := 0, 0
		if c.BypassInFlight {
			bypass = 1
		}
		if c.CheckTurn {
			checkTurn = 1
		}
		ur, err := tx.ExecContext(ctx,
			`UPDATE mailbox_state SET wake_at = ? WHERE session_root = ? AND agent_name = ?
			   AND (? = 1 OR NOT (`+inFlightSQL+`))
			   AND (? = 1 OR ? = 0 OR `+turnStartedSQL+` = ?)`,
			us(nowT), m.SessionRoot, m.ToName, bypass, us(nowT), s.inFlightTTL.Microseconds(),
			bypass, checkTurn, c.ObservedTurnUS)
		if err != nil {
			return mailbox.QueueResult{}, err
		}
		if n, _ := ur.RowsAffected(); n == 1 {
			res2.Claimed = true
			res2.ClaimedAt = fromUS(us(nowT))
			res2.PrevWakeAt = optTime(prev)
		} else {
			var inflight int
			if err := tx.QueryRowContext(ctx,
				`SELECT CASE WHEN `+inFlightSQL+` THEN 1 ELSE 0 END FROM mailbox_state WHERE session_root = ? AND agent_name = ?`,
				us(nowT), s.inFlightTTL.Microseconds(), m.SessionRoot, m.ToName).Scan(&inflight); err != nil {
				return mailbox.QueueResult{}, err
			}
			res2.InFlight = inflight == 1
			res2.TurnRaced = inflight != 1
		}
	}
	if s.afterClaim != nil {
		if err := s.afterClaim(); err != nil {
			return mailbox.QueueResult{}, err
		}
	}
	var oldest sql.NullInt64
	var stops int
	if err := tx.QueryRowContext(ctx,
		`SELECT MIN(created_at), COALESCE(SUM(class = 'stop'), 0) FROM mail
		 WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL`,
		m.SessionRoot, m.ToName).Scan(&oldest, &stops); err != nil {
		return mailbox.QueueResult{}, err
	}
	if oldest.Valid {
		res2.OldestUndeliveredAt = fromUS(oldest.Int64)
	}
	res2.HasStop = stops > 0
	var poke sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT last_poke_at FROM mailbox_state WHERE session_root = ? AND agent_name = ?`,
		m.SessionRoot, m.ToName).Scan(&poke); err != nil {
		return mailbox.QueueResult{}, err
	}
	res2.LastPokeAt = optTime(poke)
	var lastCheckin sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(at) FROM checkin WHERE session_root = ? AND to_name = ?`,
		m.SessionRoot, m.ToName).Scan(&lastCheckin); err != nil {
		return mailbox.QueueResult{}, err
	}
	res2.LastCheckinAt = optTime(lastCheckin)
	if err := tx.Commit(); err != nil {
		return mailbox.QueueResult{}, err
	}
	return res2, nil
}

const itemCols = `id, from_name, to_name, created_at, class, wu_id, body, body_bytes, delivered_at, checkin_id, purged_at`

func scanItem(rows *sql.Rows, now time.Time) (mailbox.Item, error) {
	var (
		it        mailbox.Item
		created   int64
		wu, body  sql.NullString
		delivered sql.NullInt64
		checkin   sql.NullInt64
		purged    sql.NullInt64
	)
	if err := rows.Scan(&it.ID, &it.From, &it.To, &created, &it.Class, &wu, &body, &it.BodyBytes, &delivered, &checkin, &purged); err != nil {
		return it, err
	}
	it.At = fromUS(created)
	it.AgeS = int64(now.Sub(it.At).Seconds())
	if wu.Valid {
		v := wu.String
		it.WuID = &v
	}
	it.Body = body.String
	it.Purged = purged.Valid
	it.DeliveredAt = optTime(delivered)
	if checkin.Valid {
		v := checkin.Int64
		it.CheckinID = &v
	}
	return it, nil
}

func collectItems(rows *sql.Rows, now time.Time) ([]mailbox.Item, error) {
	defer rows.Close()
	var out []mailbox.Item
	for rows.Next() {
		it, err := scanItem(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) Checkin(ctx context.Context, sessionRoot, agent string, includeDelivered int) (*mailbox.CheckinResult, error) {
	if sessionRoot == "" || agent == "" {
		return nil, fmt.Errorf("%w: session_root and agent are required", mailbox.ErrValidation)
	}
	if includeDelivered < 0 || includeDelivered > mailbox.MaxUndelivered {
		return nil, fmt.Errorf("%w: include_delivered must be 0..%d", mailbox.ErrValidation, mailbox.MaxUndelivered)
	}
	now := s.now()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	rows, err := tx.QueryContext(ctx,
		`SELECT `+itemCols+` FROM mail WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL ORDER BY created_at, id`,
		sessionRoot, agent)
	if err != nil {
		return nil, err
	}
	stack, err := collectItems(rows, now)
	if err != nil {
		return nil, err
	}

	// Context is read before this check-in marks anything, so it holds only
	// previously delivered items.
	var ctxItems []mailbox.Item
	if includeDelivered > 0 {
		crows, err := tx.QueryContext(ctx,
			`SELECT `+itemCols+` FROM mail WHERE session_root = ? AND to_name = ? AND delivered_at IS NOT NULL
			 ORDER BY delivered_at DESC, id DESC LIMIT ?`, sessionRoot, agent, includeDelivered)
		if err != nil {
			return nil, err
		}
		ctxItems, err = collectItems(crows, now)
		if err != nil {
			return nil, err
		}
		for i, j := 0, len(ctxItems)-1; i < j; i, j = i+1, j-1 {
			ctxItems[i], ctxItems[j] = ctxItems[j], ctxItems[i]
		}
	}

	ids := make([]int64, 0, len(stack))
	hasStop := false
	for _, it := range stack {
		ids = append(ids, it.ID)
		if it.Class == mailbox.ClassStop {
			hasStop = true
		}
	}
	idsJSON, _ := json.Marshal(ids)
	var oldest any
	if len(stack) > 0 {
		oldest = stack[0].AgeS
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO checkin (session_root, to_name, at, delivered_ids, depth_before, oldest_age_s) VALUES (?, ?, ?, ?, ?, ?)`,
		sessionRoot, agent, us(now), string(idsJSON), len(stack), oldest)
	if err != nil {
		return nil, err
	}
	checkinID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if len(stack) > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE mail SET delivered_at = ?, checkin_id = ? WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL`,
			us(now), checkinID, sessionRoot, agent); err != nil {
			return nil, err
		}
		for i := range stack {
			t := now.UTC()
			stack[i].DeliveredAt = &t
			stack[i].CheckinID = &checkinID
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE mailbox_state SET rewake_count = 0, wake_exhausted_at = NULL WHERE session_root = ? AND agent_name = ?`,
		sessionRoot, agent); err != nil {
		return nil, err
	}
	if _, err := purgeTx(ctx, tx, sessionRoot, s.graceSeconds, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &mailbox.CheckinResult{
		CheckinID:   checkinID,
		Stack:       stack,
		Context:     ctxItems,
		HasStop:     hasStop,
		DepthBefore: len(stack),
	}, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func purgeTx(ctx context.Context, e execer, sessionRoot string, grace int, now time.Time) (int, error) {
	threshold := now.Add(-time.Duration(grace) * time.Second)
	q := `UPDATE mail SET body = NULL, purged_at = ? WHERE delivered_at IS NOT NULL AND delivered_at < ? AND purged_at IS NULL`
	args := []any{us(now), us(threshold)}
	if sessionRoot != "" {
		q += ` AND session_root = ?`
		args = append(args, sessionRoot)
	}
	res, err := e.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *Store) Purge(ctx context.Context, sessionRoot string, graceSeconds int) (int, error) {
	if graceSeconds < 0 {
		return 0, fmt.Errorf("%w: graceSeconds must be >= 0", mailbox.ErrValidation)
	}
	return purgeTx(ctx, s.db, sessionRoot, graceSeconds, s.now())
}

// PurgeAll purges expired bodies in every session root.
func (s *Store) PurgeAll(ctx context.Context) (int, error) {
	now := s.now()
	n, err := purgeTx(ctx, s.db, "", s.graceSeconds, now)
	if err != nil {
		return n, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM wake_log WHERE at < ?`, us(now.Add(-mailbox.WakeLogRetention))); err != nil {
		return n, err
	}
	return n, nil
}

// agents lists mailbox names in the assembly (or just the one asked for).
func (s *Store) agents(ctx context.Context, sessionRoot, agent string) ([]string, error) {
	if agent != "" {
		return []string{agent}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT to_name FROM mail WHERE session_root = ?
		 UNION SELECT to_name FROM checkin WHERE session_root = ?
		 UNION SELECT agent_name FROM mailbox_state WHERE session_root = ?
		 ORDER BY 1`, sessionRoot, sessionRoot, sessionRoot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) depthOne(ctx context.Context, sessionRoot, agent string, now time.Time) (mailbox.DepthResult, *time.Time, error) {
	d := mailbox.DepthResult{Agent: agent}
	var oldest sql.NullInt64
	var stops int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), MIN(created_at), COALESCE(SUM(class = 'stop'), 0) FROM mail
		 WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL`,
		sessionRoot, agent).Scan(&d.Depth, &oldest, &stops); err != nil {
		return d, nil, err
	}
	oldestAt := optTime(oldest)
	if oldestAt != nil {
		d.OldestUnreadAgeS = int64(now.Sub(*oldestAt).Seconds())
	}
	d.HasStop = stops > 0
	var last sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(at) FROM checkin WHERE session_root = ? AND to_name = ?`, sessionRoot, agent).Scan(&last); err != nil {
		return d, nil, err
	}
	d.LastCheckinAt = optTime(last)
	w, err := s.wakeState(ctx, sessionRoot, agent, now)
	if err != nil {
		return d, nil, err
	}
	d.Wake = w
	return d, oldestAt, nil
}

func (s *Store) Depth(ctx context.Context, sessionRoot, agent string) ([]mailbox.DepthResult, error) {
	if sessionRoot == "" {
		return nil, fmt.Errorf("%w: session_root is required", mailbox.ErrValidation)
	}
	names, err := s.agents(ctx, sessionRoot, agent)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]mailbox.DepthResult, 0, len(names))
	for _, n := range names {
		d, _, err := s.depthOne(ctx, sessionRoot, n, now)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func (s *Store) Inspect(ctx context.Context, sessionRoot, agent string) ([]mailbox.InspectResult, error) {
	if sessionRoot == "" {
		return nil, fmt.Errorf("%w: session_root is required", mailbox.ErrValidation)
	}
	names, err := s.agents(ctx, sessionRoot, agent)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]mailbox.InspectResult, 0, len(names))
	for _, n := range names {
		d, oldestAt, err := s.depthOne(ctx, sessionRoot, n, now)
		if err != nil {
			return nil, err
		}
		r := mailbox.InspectResult{DepthResult: d, OldestUnreadAt: oldestAt}
		rows, err := s.db.QueryContext(ctx,
			`SELECT from_name, COUNT(*), MAX(created_at) FROM mail
			 WHERE session_root = ? AND to_name = ? AND delivered_at IS NULL GROUP BY from_name ORDER BY from_name`,
			sessionRoot, n)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sc mailbox.SenderCount
			var last int64
			if err := rows.Scan(&sc.From, &sc.Undelivered, &last); err != nil {
				rows.Close()
				return nil, err
			}
			sc.LastAt = fromUS(last)
			r.BySender = append(r.BySender, sc)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM checkin WHERE session_root = ? AND to_name = ? AND at >= ?`,
			sessionRoot, n, us(now.Add(-time.Hour))).Scan(&r.CheckinsLastHour); err != nil {
			return nil, err
		}
		var poke sql.NullInt64
		err = s.db.QueryRowContext(ctx,
			`SELECT last_poke_at FROM mailbox_state WHERE session_root = ? AND agent_name = ?`,
			sessionRoot, n).Scan(&poke)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		r.LastPokeAt = optTime(poke)
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) History(ctx context.Context, sessionRoot, agent string, since *time.Time) (*mailbox.HistoryResult, error) {
	if sessionRoot == "" || agent == "" {
		return nil, fmt.Errorf("%w: session_root and agent are required", mailbox.ErrValidation)
	}
	now := s.now()
	var sinceUS int64
	if since != nil {
		sinceUS = us(*since)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+itemCols+` FROM mail WHERE session_root = ? AND to_name = ? AND created_at >= ? ORDER BY created_at, id`,
		sessionRoot, agent, sinceUS)
	if err != nil {
		return nil, err
	}
	items, err := collectItems(rows, now)
	if err != nil {
		return nil, err
	}
	crows, err := s.db.QueryContext(ctx,
		`SELECT id, to_name, at, delivered_ids, depth_before, oldest_age_s FROM checkin
		 WHERE session_root = ? AND to_name = ? AND at >= ? ORDER BY at, id`, sessionRoot, agent, sinceUS)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	res := &mailbox.HistoryResult{Mail: items}
	for crows.Next() {
		var (
			c       mailbox.CheckinRecord
			at      int64
			idsJSON string
			oldest  sql.NullInt64
		)
		if err := crows.Scan(&c.ID, &c.ToName, &at, &idsJSON, &c.DepthBefore, &oldest); err != nil {
			return nil, err
		}
		c.At = fromUS(at)
		if err := json.Unmarshal([]byte(idsJSON), &c.DeliveredIDs); err != nil {
			return nil, fmt.Errorf("decode delivered_ids: %w", err)
		}
		if oldest.Valid {
			v := oldest.Int64
			c.OldestAgeS = &v
		}
		res.Checkins = append(res.Checkins, c)
	}
	return res, crows.Err()
}

func (s *Store) SetLastPokeAt(ctx context.Context, sessionRoot, agent string, at time.Time) error {
	if strings.TrimSpace(sessionRoot) == "" || strings.TrimSpace(agent) == "" {
		return fmt.Errorf("%w: session_root and agent are required", mailbox.ErrValidation)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO mailbox_state (session_root, agent_name, last_poke_at) VALUES (?, ?, ?)
		 ON CONFLICT(session_root, agent_name) DO UPDATE SET last_poke_at = excluded.last_poke_at`,
		sessionRoot, agent, us(at))
	return err
}
