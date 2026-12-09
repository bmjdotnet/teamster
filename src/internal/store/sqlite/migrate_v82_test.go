package sqlite

import (
	"context"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
)

// Sqlite mirror of mysql's TestMigrateV83_ToolCountsScopeBackfill: rows that
// already carry counts (Prometheus-derived before the column) become "host".
func TestMigrateV82_ToolCountsScopeBackfill(t *testing.T) {
	db := freshMemDB(t)
	ctx := context.Background()
	seed := &filteredMigrator{sqliteMigrator: newSQLiteMigrator(db), cutVersion: 81}
	if err := store.RunMigrations(ctx, seed); err != nil {
		t.Fatalf("seed to v81: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO agent_health_gauge (host, session_id, agent_name, tool_call_counts_json, tool_calls_total, updated_at) VALUES ('h', 's-counts', '', '{"Bash":3}', 3, datetime('now'))`,
		`INSERT INTO agent_health_gauge (host, session_id, agent_name, updated_at) VALUES ('h', 's-none', '', datetime('now'))`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if err := store.RunMigrations(ctx, newSQLiteMigrator(db)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	scope := func(session string) string {
		var s string
		if err := db.QueryRowContext(ctx, `SELECT tool_counts_scope FROM agent_health_gauge WHERE session_id = ?`, session).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := scope("s-counts"); got != "host" {
		t.Errorf("row with counts: %q, want host", got)
	}
	if got := scope("s-none"); got != "" {
		t.Errorf("row without counts: %q, want ''", got)
	}
}
