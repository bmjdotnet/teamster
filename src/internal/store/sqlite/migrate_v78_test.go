package sqlite

import (
	"context"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
)

// TestMigrateV78_BlankAutoTeamNames is the sqlite mirror of mysql's
// TestMigrateV79_BlankAutoTeamNames.
func TestMigrateV78_BlankAutoTeamNames(t *testing.T) {
	db := freshMemDB(t)
	ctx := context.Background()
	seed := &filteredMigrator{sqliteMigrator: newSQLiteMigrator(db), cutVersion: 77}
	if err := store.RunMigrations(ctx, seed); err != nil {
		t.Fatalf("seed to v77: %v", err)
	}

	teams := map[string]string{
		"r-auto": "session-ef421d59", "r-real": "brainwright", "r-upper": "session-EF421D59",
		"r-short": "session-ef421d5", "r-long": "session-ef421d599", "r-prefixed": "my-session-ef421d59",
		"r-suffixed": "session-ef421d59-x", "r-nonhex": "session-ef421dzz", "r-empty": "",
		// mysql v79 blanks this (SQL's $ matches before a final newline); sqlite
		// GLOB is a whole-string match and leaves it alone, like store.IsAutoTeamName.
		"r-newline": "session-ef421d59\n",
	}
	for id, team := range teams {
		if _, err := db.ExecContext(ctx, `INSERT INTO agent_roster (roster_id, session_id, agent_name, team_name, created_at, updated_at)
			VALUES (?, ?, ?, ?, datetime('now'), datetime('now'))`, id, "s-"+id, "@"+id, team); err != nil {
			t.Fatalf("seed roster %s: %v", id, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO sessions (session_id, agent_name, host, status, first_seen, last_seen, team_name)
			VALUES (?, ?, 'h', 'active', datetime('now'), datetime('now'), ?)`, "s-"+id, "@"+id, team); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
	}

	if err := store.RunMigrations(ctx, newSQLiteMigrator(db)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for id, orig := range teams {
		want := orig
		if id == "r-auto" {
			want = ""
		}
		var rt, st string
		if err := db.QueryRowContext(ctx, `SELECT team_name FROM agent_roster WHERE roster_id = ?`, id).Scan(&rt); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT team_name FROM sessions WHERE session_id = ? AND agent_name = ?`, "s-"+id, "@"+id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if rt != want || st != want {
			t.Errorf("%s (%q): roster=%q session=%q, want both %q", id, orig, rt, st, want)
		}
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_name_cleanup_journal WHERE old_team_name = 'session-ef421d59'`).Scan(&n); err != nil || n != 2 {
		t.Errorf("journal rows for the blanked value = %d err=%v, want 2", n, err)
	}
	var other int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_name_cleanup_journal`).Scan(&other)
	if other != 2 {
		t.Errorf("journal has %d rows, want exactly 2", other)
	}
}
