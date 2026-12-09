// Package mysql is the MySQL-backed gauge.GaugeStore implementation.
// It takes its own *sql.DB — it is NOT part of internal/store/mysql.
package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
)

// Store is the MySQL-backed implementation of gauge.GaugeStore.
type Store struct {
	db *sql.DB
}

// New creates a GaugeStore backed by the given database connection.
func New(db *sql.DB) *Store { return &Store{db: db} }

func (s *Store) Upsert(ctx context.Context, row gauge.GaugeRow) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_health_gauge (
			host, session_id, agent_name, roster_id, runtime, model,
			long_context_active, context_window_tokens, context_tokens_used,
			context_tokens_free, context_fill_pct, context_reset_suspected,
			context_source, context_reported_at, session_cost_usd, statusline_json,
			composition_json, tokens_in_total, tokens_out_total,
			tool_call_counts_json, tool_calls_total, last_activity_ts, last_activity_tool,
			last_activity_display, pressure_level, pressure_level_since,
			collector_status, updated_at, fidelity_notes, session_total_cost_usd,
			context_breakdown_json, tool_counts_scope
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			roster_id               = COALESCE(VALUES(roster_id), roster_id),
			runtime                 = VALUES(runtime),
			model                   = VALUES(model),
			long_context_active     = VALUES(long_context_active),
			context_window_tokens   = VALUES(context_window_tokens),
			context_tokens_used     = VALUES(context_tokens_used),
			context_tokens_free     = VALUES(context_tokens_free),
			context_fill_pct        = VALUES(context_fill_pct),
			context_reset_suspected = VALUES(context_reset_suspected),
			context_source          = VALUES(context_source),
			context_reported_at     = VALUES(context_reported_at),
			session_cost_usd        = VALUES(session_cost_usd),
			statusline_json         = VALUES(statusline_json),
			composition_json        = VALUES(composition_json),
			tokens_in_total         = VALUES(tokens_in_total),
			tokens_out_total        = VALUES(tokens_out_total),
			tool_call_counts_json   = VALUES(tool_call_counts_json),
			tool_calls_total        = VALUES(tool_calls_total),
			last_activity_ts        = VALUES(last_activity_ts),
			last_activity_tool      = VALUES(last_activity_tool),
			last_activity_display   = VALUES(last_activity_display),
			pressure_level          = VALUES(pressure_level),
			pressure_level_since    = VALUES(pressure_level_since),
			collector_status        = VALUES(collector_status),
			updated_at              = VALUES(updated_at),
			fidelity_notes          = VALUES(fidelity_notes),
			session_total_cost_usd  = VALUES(session_total_cost_usd),
			context_breakdown_json  = VALUES(context_breakdown_json),
			tool_counts_scope       = VALUES(tool_counts_scope)`,
		row.Host, row.SessionID, row.AgentName, nullStr(row.RosterID),
		row.Runtime, row.Model,
		row.LongContextActive, row.ContextWindowTokens, row.ContextTokensUsed,
		row.ContextTokensFree, row.ContextFillPct, row.ContextResetSuspected,
		contextSourceOrDefault(row.ContextSource), nullTime(row.ContextReportedAt),
		row.SessionCostUSD, nullStr(row.StatuslineJSON),
		nullStr(row.CompositionJSON), row.TokensInTotal, row.TokensOutTotal,
		nullStr(row.ToolCallCountsJSON), row.ToolCallsTotal, nullTime(row.LastActivityTs),
		row.LastActivityTool, row.LastActivityDisplay,
		row.PressureLevel, nullTime(row.PressureLevelSince),
		row.CollectorStatus, row.UpdatedAt.UTC(), nullStr(row.FidelityNotes),
		row.SessionTotalCostUSD, nullEmpty(row.ContextBreakdownJSON), row.ToolCountsScope)
	if err != nil {
		return fmt.Errorf("gauge.Upsert: %w", err)
	}
	return nil
}

// insertCols/insertPlaceholders are shared by the three upsert flavours.
const insertCols = `host, session_id, agent_name, roster_id, runtime, model,
			long_context_active, context_window_tokens, context_tokens_used,
			context_tokens_free, context_fill_pct, context_reset_suspected,
			context_source, context_reported_at, session_cost_usd, statusline_json,
			composition_json, tokens_in_total, tokens_out_total,
			tool_call_counts_json, tool_calls_total, last_activity_ts, last_activity_tool,
			last_activity_display, pressure_level, pressure_level_since,
			collector_status, updated_at, fidelity_notes, session_total_cost_usd,
			context_breakdown_json, tool_counts_scope`

func insertArgs(row gauge.GaugeRow) []any {
	return []any{
		row.Host, row.SessionID, row.AgentName, nullStr(row.RosterID),
		row.Runtime, row.Model,
		row.LongContextActive, row.ContextWindowTokens, row.ContextTokensUsed,
		row.ContextTokensFree, row.ContextFillPct, row.ContextResetSuspected,
		contextSourceOrDefault(row.ContextSource), nullTime(row.ContextReportedAt),
		row.SessionCostUSD, nullStr(row.StatuslineJSON),
		nullStr(row.CompositionJSON), row.TokensInTotal, row.TokensOutTotal,
		nullStr(row.ToolCallCountsJSON), row.ToolCallsTotal, nullTime(row.LastActivityTs),
		row.LastActivityTool, row.LastActivityDisplay,
		row.PressureLevel, nullTime(row.PressureLevelSince),
		row.CollectorStatus, row.UpdatedAt.UTC(), nullStr(row.FidelityNotes),
		row.SessionTotalCostUSD, nullEmpty(row.ContextBreakdownJSON), row.ToolCountsScope}
}

const insertPrefix = `INSERT INTO agent_health_gauge (` + insertCols + `)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE `

// UpsertCollector implements gauge.ColumnScopedWriter. MySQL evaluates the
// ON DUPLICATE KEY UPDATE assignments left to right and later ones see the
// already-updated columns, so context_reported_at, which the report-column
// guards read, is assigned after them, and last_activity_ts after the other
// two last_activity columns.
//
// VALUES(col) is deliberate: it is deprecated on MySQL 8.0.20+ (warning 1287,
// still supported through 8.4) but MariaDB has no row-alias (AS new) syntax,
// and this code must run on both. Do not "modernise" it.
func (s *Store) UpsertCollector(ctx context.Context, row gauge.GaugeRow, read gauge.CollectorRead) error {
	guard := nullTime(read.ReportedAt)
	args := insertArgs(row)
	set := []string{
		"roster_id = COALESCE(VALUES(roster_id), roster_id)",
		"runtime = VALUES(runtime)",
		"context_reset_suspected = VALUES(context_reset_suspected)",
		"session_cost_usd = VALUES(session_cost_usd)",
		"composition_json = VALUES(composition_json)",
		"tokens_in_total = VALUES(tokens_in_total)",
		"tokens_out_total = VALUES(tokens_out_total)",
		"tool_call_counts_json = VALUES(tool_call_counts_json)",
		"tool_calls_total = VALUES(tool_calls_total)",
		"tool_counts_scope = VALUES(tool_counts_scope)",
		"pressure_level = VALUES(pressure_level)",
		"pressure_level_since = VALUES(pressure_level_since)",
		"collector_status = VALUES(collector_status)",
		"updated_at = VALUES(updated_at)",
		"fidelity_notes = VALUES(fidelity_notes)",
		"session_total_cost_usd = VALUES(session_total_cost_usd)",
		// hookd's UpdateActivity co-writes these per hook event: take the
		// collector's values only when they are not older. Display and tool
		// first, while last_activity_ts still holds the stored value.
		"last_activity_display = IF(last_activity_ts IS NULL OR VALUES(last_activity_ts) >= last_activity_ts, VALUES(last_activity_display), last_activity_display)",
		"last_activity_tool = IF(last_activity_ts IS NULL OR VALUES(last_activity_ts) >= last_activity_ts, VALUES(last_activity_tool), last_activity_tool)",
		"last_activity_ts = IF(last_activity_ts IS NULL OR VALUES(last_activity_ts) >= last_activity_ts, VALUES(last_activity_ts), last_activity_ts)",
		// The breakdown is guarded on its own prior value, not on
		// context_reported_at: a totals-only refresh never touches it. BINARY so a
		// case-insensitive collation (MariaDB) cannot call two different
		// breakdowns equal.
		"context_breakdown_json = IF(BINARY context_breakdown_json <=> BINARY ?, VALUES(context_breakdown_json), context_breakdown_json)",
	}
	args = append(args, nullEmpty(read.Breakdown))
	for _, col := range []string{"model", "long_context_active", "context_window_tokens",
		"context_tokens_used", "context_tokens_free", "context_fill_pct", "context_source",
		"statusline_json", "context_reported_at"} {
		set = append(set, fmt.Sprintf("%[1]s = IF(context_reported_at <=> ?, VALUES(%[1]s), %[1]s)", col))
		args = append(args, guard)
	}
	if _, err := s.db.ExecContext(ctx, insertPrefix+strings.Join(set, ",\n\t\t\t"), args...); err != nil {
		return fmt.Errorf("gauge.UpsertCollector: %w", err)
	}
	return nil
}

// UpsertContextReport implements gauge.ColumnScopedWriter: hookd's /context
// write, touching only the report columns.
func (s *Store) UpsertContextReport(ctx context.Context, row gauge.GaugeRow) error {
	set, args := reportSet(row)
	if _, err := s.db.ExecContext(ctx, insertPrefix+strings.Join(set, ",\n\t\t\t"), args...); err != nil {
		return fmt.Errorf("gauge.UpsertContextReport: %w", err)
	}
	return nil
}

// UpsertContextReportIf implements gauge.ConditionalReportWriter.
func (s *Store) UpsertContextReportIf(ctx context.Context, row gauge.GaugeRow, expectFound bool, expectReportedAt *time.Time, expectBreakdown string) (bool, error) {
	return s.upsertContextReportIf(ctx, row, expectFound, true, expectReportedAt, expectBreakdown)
}

// UpsertContextReportIfBreakdown implements gauge.ConditionalReportWriter: the
// same write, guarded on the stored breakdown alone.
func (s *Store) UpsertContextReportIfBreakdown(ctx context.Context, row gauge.GaugeRow, expectFound bool, expectBreakdown string) (bool, error) {
	return s.upsertContextReportIf(ctx, row, expectFound, false, nil, expectBreakdown)
}

func (s *Store) upsertContextReportIf(ctx context.Context, row gauge.GaugeRow, expectFound, checkReportedAt bool, expectReportedAt *time.Time, expectBreakdown string) (bool, error) {
	if !expectFound {
		// Insert only if absent: a concurrent creator makes this a no-op.
		ins := row
		if ins.Runtime == "" {
			ins.Runtime = "claude_code"
		}
		res, err := s.db.ExecContext(ctx, `INSERT INTO agent_health_gauge (`+insertCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE host = host`, insertArgs(ins)...)
		if err != nil {
			return false, fmt.Errorf("gauge.UpsertContextReportIf insert: %w", err)
		}
		n, _ := res.RowsAffected()
		return n == 1, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE agent_health_gauge SET
			runtime = IF(? = '', runtime, ?),
			model = IF(? = '', model, ?),
			long_context_active = ?,
			context_window_tokens = ?,
			context_tokens_used = ?,
			context_tokens_free = ?,
			context_fill_pct = ?,
			context_source = ?,
			statusline_json = COALESCE(?, statusline_json),
			context_breakdown_json = COALESCE(?, context_breakdown_json),
			collector_status = ?,
			updated_at = ?,
			context_reported_at = ?,
			roster_id = COALESCE(roster_id, ?)
		WHERE host = ? AND session_id = ? AND agent_name = ?
		  AND (? OR context_reported_at <=> ?) AND BINARY context_breakdown_json <=> BINARY ?`,
		append(reportUpdateValues(row), row.Host, row.SessionID, row.AgentName,
			!checkReportedAt, nullTime(expectReportedAt), nullEmpty(expectBreakdown))...)
	if err != nil {
		return false, fmt.Errorf("gauge.UpsertContextReportIf update: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// reportUpdateValues lists the UPDATE ... SET values for the report columns in
// statement order.
func reportUpdateValues(row gauge.GaugeRow) []any {
	return []any{
		row.Runtime, row.Runtime, row.Model, row.Model,
		row.LongContextActive, row.ContextWindowTokens, row.ContextTokensUsed,
		row.ContextTokensFree, row.ContextFillPct,
		contextSourceOrDefault(row.ContextSource),
		nullStr(row.StatuslineJSON), nullEmpty(row.ContextBreakdownJSON),
		row.CollectorStatus, row.UpdatedAt.UTC(), nullTime(row.ContextReportedAt),
		nullStr(row.RosterID),
	}
}

func reportSet(row gauge.GaugeRow) ([]string, []any) {
	insertRuntime := row.Runtime
	if insertRuntime == "" {
		insertRuntime = "claude_code"
	}
	ins := row
	ins.Runtime = insertRuntime
	args := insertArgs(ins)
	args = append(args, row.Runtime, row.Runtime, row.Model, row.Model)
	set := []string{
		"runtime = IF(? = '', runtime, ?)",
		"model = IF(? = '', model, ?)",
		"roster_id = COALESCE(roster_id, VALUES(roster_id))",
		"long_context_active = VALUES(long_context_active)",
		"context_window_tokens = VALUES(context_window_tokens)",
		"context_tokens_used = VALUES(context_tokens_used)",
		"context_tokens_free = VALUES(context_tokens_free)",
		"context_fill_pct = VALUES(context_fill_pct)",
		"context_source = VALUES(context_source)",
		"statusline_json = COALESCE(VALUES(statusline_json), statusline_json)",
		"context_breakdown_json = COALESCE(VALUES(context_breakdown_json), context_breakdown_json)",
		"collector_status = VALUES(collector_status)",
		"updated_at = VALUES(updated_at)",
		"context_reported_at = VALUES(context_reported_at)",
	}
	return set, args
}

// DeletePhantomLead implements gauge.PhantomLeadCleaner.
func (s *Store) DeletePhantomLead(ctx context.Context, host, sessionID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM agent_health_gauge WHERE host = ? AND session_id = ? AND agent_name = '' AND roster_id IS NULL`, host, sessionID)
	if err != nil {
		return false, fmt.Errorf("gauge.DeletePhantomLead: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) UpdateActivity(ctx context.Context, key gauge.GaugeKey, display, tool string, ts time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE agent_health_gauge
		SET last_activity_display = ?, last_activity_tool = ?, last_activity_ts = ?
		WHERE host = ? AND session_id = ? AND agent_name = ?`,
		display, tool, ts.UTC(), key.Host, key.SessionID, key.AgentName)
	if err != nil {
		return fmt.Errorf("gauge.UpdateActivity: %w", err)
	}
	return nil
}

func (s *Store) Get(ctx context.Context, key gauge.GaugeKey) (gauge.GaugeRow, bool, error) {
	row := s.db.QueryRowContext(ctx, gaugeSelectCols+
		` FROM agent_health_gauge
		WHERE host = ? AND session_id = ? AND agent_name = ?`,
		key.Host, key.SessionID, key.AgentName)
	g, err := scanGaugeRow(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return g, false, nil
		}
		return g, false, fmt.Errorf("gauge.Get: %w", err)
	}
	return g, true, nil
}

func (s *Store) List(ctx context.Context, filter gauge.GaugeFilter) ([]gauge.GaugeRow, error) {
	q := gaugeSelectCols + ` FROM agent_health_gauge`
	var where []string
	var args []any

	if filter.Host != "" {
		where = append(where, "host = ?")
		args = append(args, filter.Host)
	}
	if filter.Runtime != "" {
		where = append(where, "runtime = ?")
		args = append(args, filter.Runtime)
	}
	if filter.RosterID != "" {
		where = append(where, "roster_id = ?")
		args = append(args, filter.RosterID)
	}
	if filter.MinUpdatedAt != nil {
		where = append(where, "updated_at >= ?")
		args = append(args, filter.MinUpdatedAt.UTC())
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY updated_at DESC, session_id, agent_name"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("gauge.List: %w", err)
	}
	defer rows.Close()

	var result []gauge.GaugeRow
	for rows.Next() {
		g, err := scanGaugeRow(rows)
		if err != nil {
			return nil, fmt.Errorf("gauge.List scan: %w", err)
		}
		result = append(result, g)
	}
	return result, rows.Err()
}

func (s *Store) SweepOffline(ctx context.Context, cutoff time.Time) (int, error) {
	// A gauge row is derived from its session: never swept while the session
	// (same session_id + agent_name) is not closed. A quiet agent's gauge row
	// can go long without a write, so updated_at alone would delete a live
	// agent. Rows whose session is closed or gone age out on updated_at.
	// R2 exception E3: this reads the store concern's sessions table directly
	// (see architecture.md, health-collector).
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM agent_health_gauge
		WHERE updated_at < ?
		  AND NOT EXISTS (
		      SELECT 1 FROM sessions s
		      WHERE s.session_id = agent_health_gauge.session_id
		        AND s.agent_name = agent_health_gauge.agent_name
		        AND s.status <> 'closed')`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("gauge.SweepOffline: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// --- helpers ---

const gaugeSelectCols = `SELECT host, session_id, agent_name, roster_id, runtime, model,
	long_context_active, context_window_tokens, context_tokens_used,
	context_tokens_free, context_fill_pct, context_reset_suspected,
	context_source, context_reported_at, session_cost_usd, statusline_json,
	composition_json, tokens_in_total, tokens_out_total,
	tool_call_counts_json, tool_calls_total, last_activity_ts, last_activity_tool,
	last_activity_display, pressure_level, pressure_level_since,
	collector_status, updated_at, fidelity_notes, session_total_cost_usd,
	context_breakdown_json, tool_counts_scope`

func nullStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// contextSourceOrDefault defaults an unset ContextSource to "heuristic" so
// existing callers that don't yet set the field (any Upsert written before
// this column existed) don't write an empty string into a NOT NULL column.
func contextSourceOrDefault(source string) string {
	if source == "" {
		return gauge.ContextSourceHeuristic
	}
	return source
}

func nullEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanGaugeRow(row rowScanner) (gauge.GaugeRow, error) {
	var g gauge.GaugeRow
	var rosterID, statuslineJSON, compositionJSON, toolCallCountsJSON, fidelityNotes, contextBreakdownJSON sql.NullString
	var lastActivityTs, pressureLevelSince, contextReportedAt sql.NullTime

	err := row.Scan(
		&g.Host, &g.SessionID, &g.AgentName, &rosterID, &g.Runtime, &g.Model,
		&g.LongContextActive, &g.ContextWindowTokens, &g.ContextTokensUsed,
		&g.ContextTokensFree, &g.ContextFillPct, &g.ContextResetSuspected,
		&g.ContextSource, &contextReportedAt, &g.SessionCostUSD, &statuslineJSON,
		&compositionJSON, &g.TokensInTotal, &g.TokensOutTotal,
		&toolCallCountsJSON, &g.ToolCallsTotal, &lastActivityTs, &g.LastActivityTool,
		&g.LastActivityDisplay, &g.PressureLevel, &pressureLevelSince,
		&g.CollectorStatus, &g.UpdatedAt, &fidelityNotes, &g.SessionTotalCostUSD,
		&contextBreakdownJSON, &g.ToolCountsScope)
	if err != nil {
		return g, err
	}
	if contextBreakdownJSON.Valid {
		g.ContextBreakdownJSON = contextBreakdownJSON.String
	}
	if rosterID.Valid {
		g.RosterID = &rosterID.String
	}
	if statuslineJSON.Valid {
		g.StatuslineJSON = &statuslineJSON.String
	}
	if compositionJSON.Valid {
		g.CompositionJSON = &compositionJSON.String
	}
	if toolCallCountsJSON.Valid {
		g.ToolCallCountsJSON = &toolCallCountsJSON.String
	}
	if fidelityNotes.Valid {
		g.FidelityNotes = &fidelityNotes.String
	}
	if lastActivityTs.Valid {
		g.LastActivityTs = &lastActivityTs.Time
	}
	if pressureLevelSince.Valid {
		g.PressureLevelSince = &pressureLevelSince.Time
	}
	if contextReportedAt.Valid {
		g.ContextReportedAt = &contextReportedAt.Time
	}
	return g, nil
}
