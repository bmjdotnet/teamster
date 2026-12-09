package mysql

import (
	"context"
	"testing"
)

// TestMigrateV79_BlankAutoTeamNames: v79 blanks exactly the harness auto shape
// ("session-" + 8 lowercase hex) in agent_roster.team_name and sessions.team_name,
// journals each blanked value, leaves every near-miss and real name alone, and a
// second run changes nothing.
func TestMigrateV79_BlankAutoTeamNames(t *testing.T) {
	db := freshBackfillDB(t, 78)
	ctx := context.Background()

	teams := map[string]string{ // roster_id -> team_name
		"r-auto":     "session-ef421d59",
		"r-real":     "brainwright",
		"r-upper":    "session-EF421D59",  // not the harness shape (lowercase only)
		"r-short":    "session-ef421d5",   // 7 hex
		"r-long":     "session-ef421d599", // 9 hex
		"r-prefixed": "my-session-ef421d59",
		"r-suffixed": "session-ef421d59-x",
		"r-nonhex":   "session-ef421dzz",
		"r-empty":    "",
		// SQL's $ matches before a final newline, Go's does not (see
		// autoTeamCases in store/autoteam_test.go): v79 deliberately blanks this,
		// store.IsAutoTeamName says false. Pinned here so the divergence is observable.
		"r-newline": "session-ef421d59\n",
	}
	for id, team := range teams {
		if _, err := db.ExecContext(ctx, `INSERT INTO agent_roster (roster_id, session_id, agent_name, team_name)
			VALUES (?, ?, ?, ?)`, id, "s-"+id, "@"+id, team); err != nil {
			t.Fatalf("seed roster %s: %v", id, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO sessions (session_id, agent_name, host, status, first_seen, last_seen, team_name)
			VALUES (?, ?, 'h', 'active', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), ?)`, "s-"+id, "@"+id, team); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
	}

	if err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	want := func(id string) string {
		if id == "r-auto" || id == "r-newline" {
			return ""
		}
		return teams[id]
	}
	for id := range teams {
		var rosterTeam, sessionTeam string
		if err := db.QueryRowContext(ctx, `SELECT team_name FROM agent_roster WHERE roster_id = ?`, id).Scan(&rosterTeam); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT team_name FROM sessions WHERE session_id = ? AND agent_name = ?`, "s-"+id, "@"+id).Scan(&sessionTeam); err != nil {
			t.Fatal(err)
		}
		if rosterTeam != want(id) || sessionTeam != want(id) {
			t.Errorf("%s (%q): roster=%q session=%q, want both %q", id, teams[id], rosterTeam, sessionTeam, want(id))
		}
	}

	// Journal: exactly the blanked values, one per table each, with their old name.
	rows, err := db.QueryContext(ctx, `SELECT source_table, old_team_name FROM team_name_cleanup_journal ORDER BY source_table, old_team_name`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var tbl, old string
		_ = rows.Scan(&tbl, &old)
		got = append(got, tbl+"="+old)
	}
	rows.Close()
	wantJournal := []string{"agent_roster=session-ef421d59", "agent_roster=session-ef421d59\n", "sessions=session-ef421d59", "sessions=session-ef421d59\n"}
	if len(got) != len(wantJournal) {
		t.Fatalf("journal = %q, want %q", got, wantJournal)
	}
	for i := range got {
		if got[i] != wantJournal[i] {
			t.Errorf("journal = %q, want %q", got, wantJournal)
			break
		}
	}

	// Idempotent: re-running the statements changes nothing and journals nothing new.
	for _, step := range migrations {
		if step.Version != 79 {
			continue
		}
		for _, stmt := range step.Stmts {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("re-run v79 stmt: %v", err)
			}
		}
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_name_cleanup_journal`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("journal rows after re-run = %d, want 4 (no-op)", n)
	}
}
