package sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

type migration struct {
	version int
	up      []string
}

// Timestamps are stored as INTEGER unix microseconds (UTC): exact ordering and
// comparison without depending on text formatting.
var migrations = []migration{
	{version: 1, up: []string{
		`CREATE TABLE mail (
			id             INTEGER PRIMARY KEY,
			session_root   TEXT NOT NULL,
			to_roster_id   TEXT,
			to_name        TEXT NOT NULL,
			from_roster_id TEXT,
			from_name      TEXT NOT NULL,
			wu_id          TEXT,
			class          TEXT NOT NULL DEFAULT 'normal',
			body           TEXT,
			body_bytes     INTEGER NOT NULL,
			created_at     INTEGER NOT NULL,
			delivered_at   INTEGER,
			checkin_id     INTEGER,
			purged_at      INTEGER
		)`,
		`CREATE INDEX idx_mail_box ON mail (session_root, to_name, delivered_at)`,
		`CREATE TABLE checkin (
			id            INTEGER PRIMARY KEY,
			session_root  TEXT NOT NULL,
			to_roster_id  TEXT,
			to_name       TEXT NOT NULL,
			at            INTEGER NOT NULL,
			delivered_ids TEXT NOT NULL,
			depth_before  INTEGER NOT NULL,
			oldest_age_s  INTEGER
		)`,
		`CREATE INDEX idx_checkin_box ON checkin (session_root, to_name, at)`,
		`CREATE TABLE mailbox_state (
			session_root TEXT NOT NULL,
			agent_name   TEXT NOT NULL,
			last_poke_at INTEGER,
			PRIMARY KEY (session_root, agent_name)
		)`,
	}},
	{version: 2, up: []string{
		`ALTER TABLE mailbox_state ADD COLUMN wake_at           INTEGER`,
		`ALTER TABLE mailbox_state ADD COLUMN rewake_count      INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE mailbox_state ADD COLUMN wake_exhausted_at INTEGER`,
		`CREATE TABLE wake_target (
			session_root      TEXT NOT NULL,
			agent_name        TEXT NOT NULL,
			runtime           TEXT NOT NULL,
			backend           TEXT NOT NULL,
			reach             TEXT NOT NULL,
			reason            TEXT,
			pid               INTEGER,
			pid_starttime     INTEGER,
			session_id        TEXT,
			parent_session_id TEXT,
			permission_mode   TEXT,
			host              TEXT,
			turn_started_at   INTEGER,
			updated_at        INTEGER NOT NULL,
			PRIMARY KEY (session_root, agent_name)
		)`,
		`CREATE TABLE wake_log (
			id           INTEGER PRIMARY KEY,
			session_root TEXT NOT NULL,
			agent_name   TEXT NOT NULL,
			at           INTEGER NOT NULL,
			trigger      TEXT NOT NULL,
			outcome      TEXT NOT NULL,
			reach        TEXT,
			mail_id      INTEGER,
			depth        INTEGER NOT NULL,
			detail       TEXT
		)`,
		`CREATE INDEX idx_wake_log_box ON wake_log (session_root, agent_name, at)`,
	}},
	{version: 3, up: []string{
		`UPDATE wake_target SET reason = 'hub_not_local' WHERE reason = 'remote'`,
	}},
	// v4 is additive and not scoped by runtime: wake_target.agent_id carries the
	// roster agent_id for Join A (in-process teammates), and wake_log.reason
	// records why a wake failed, which the log previously could not say. Existing
	// rows of every runtime keep NULL in both; nothing is backfilled because no
	// stored fact says what either value was at the time.
	{version: 4, up: []string{
		`ALTER TABLE wake_target ADD COLUMN agent_id TEXT`,
		`ALTER TABLE wake_log ADD COLUMN reason TEXT`,
	}},
}

func migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create schema_version: %w", err)
	}
	var cur int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&cur); err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	for _, m := range migrations {
		if m.version <= cur {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, stmt := range m.up {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				tx.Rollback() //nolint:errcheck
				return fmt.Errorf("migration v%d: %w", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (?)`, m.version); err != nil {
			tx.Rollback() //nolint:errcheck
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
