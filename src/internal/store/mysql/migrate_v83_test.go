package mysql

import (
	"context"
	"testing"
)

// v83 adds tool_counts_scope and backfills "host" onto rows that already carry
// counts: every count stored before the column was the Prometheus aggregate.
func TestMigrateV83_ToolCountsScopeBackfill(t *testing.T) {
	db := freshBackfillDB(t, 82)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO agent_health_gauge (host, session_id, agent_name, tool_call_counts_json, tool_calls_total) VALUES ('h', 's-counts', '', '{"Bash":3}', 3)`,
		`INSERT INTO agent_health_gauge (host, session_id, agent_name) VALUES ('h', 's-none', '')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate to head: %v", err)
	}
	scope := func(session string) string {
		var s string
		if err := db.QueryRowContext(ctx, `SELECT tool_counts_scope FROM agent_health_gauge WHERE session_id = ?`, session).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := scope("s-counts"); got != "host" {
		t.Errorf("row with counts: scope = %q, want host", got)
	}
	if got := scope("s-none"); got != "" {
		t.Errorf("row without counts: scope = %q, want the default ''", got)
	}
}
