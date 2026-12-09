// Package gauge defines the agent-health gauge persistence surface. This is
// the agenthealth concern's PRIVATE storage (BOUNDARIES.md R2) — only the
// health collector and health MCP views may import it. It is NOT part of
// internal/store (the roster/session/WMS concern's storage).
package gauge

import (
	"context"
	"time"
)

// Context source values for GaugeRow.ContextSource — which signal last wrote
// the context-window fields (ContextWindowTokens, ContextTokensUsed,
// ContextTokensFree, ContextFillPct, LongContextActive).
const (
	// ContextSourceHeuristic is health-collector's own model-name-keyed
	// window guess (the "[1m]" suffix table). Approximate: it cannot see
	// plan/entitlement gating (see context-window-detection research).
	ContextSourceHeuristic = "heuristic"
	// ContextSourceStatusline is Claude Code's own resolved, exact,
	// plan-aware context_window_size, reported via the main statusLine
	// command (or, only below the mod floor, the deprecated
	// subagentStatusLine) and POSTed to hookd's /context endpoint. Always
	// preferred over the heuristic while fresh.
	ContextSourceStatusline = "statusline"
	// ContextSourceTranscript is an Agent-Teams teammate's context window
	// and occupancy derived directly from its own transcript JSONL + its
	// .meta.json sidecar (most recent usage row, model-class window lookup)
	// — the statusLine channel never fires for Agent-Teams teammates, so
	// this is the fallback for teammate context occupancy when the mod
	// (ContextSourceMod) has not reported (see health-collector's
	// teammateContextTracker).
	ContextSourceTranscript = "transcript"
	// ContextSourceFallback marks a teammate row whose own model-class
	// window lookup failed, recovered by borrowing the session's lead's
	// StatusLine-resolved window because the teammate is confirmed to be
	// running the exact same model string as the lead.
	ContextSourceFallback = "fallback"
	// ContextSourceTokenLedger marks a teammate row resolved from
	// token_ledger (model + total_input) when no local transcript signal
	// was available at all (e.g. a remote teammate whose transcript never
	// lands on this host) — the last-resort fallback below
	// ContextSourceTranscript/ContextSourceFallback, above
	// ContextSourceUnavailable.
	ContextSourceTokenLedger = "token_ledger"
	// ContextSourceUnavailable marks a teammate row with no derivable
	// context signal yet (no transcript found, or no usage row seen in it)
	// — every context field is left at its zero value rather than
	// fabricated via inheritance from an unrelated agent.
	ContextSourceUnavailable = "unavailable"
	// ContextSourceCodexAppserver is the Codex app-server's own reported
	// modelContextWindow and last-turn token total, POSTed to hookd's
	// /context endpoint by the codex context subscriber. Posts arrive only
	// per API response, so health-collector keeps it indefinitely (idle
	// context does not change) until a newer report replaces it.
	ContextSourceCodexAppserver = "codex_appserver"
	// ContextSourceMod is a report posted by the plugin's mod from
	// $.agent.list() / $.session.usage(), the replacement for the deprecated
	// subagentStatusLine channel. Trusted like ContextSourceStatusline while
	// fresh.
	ContextSourceMod = "mod"
	// ContextSourceScraper is a transcript-derived report posted to
	// hookd's /context by a remote reporter (the token-scraper port). Distinct
	// from ContextSourceTranscript, which is the hub collector's own
	// derivation from a local transcript. Counts as a reported source for
	// freshness exactly like mod/statusline (CONTRACT §5).
	ContextSourceScraper = "scraper"
)

// GaugeRow is one agent_health_gauge row — a last-write-wins snapshot of an
// agent's health state as observed by the collector.
type GaugeRow struct {
	Host                  string
	SessionID             string
	AgentName             string
	RosterID              *string
	Runtime               string
	Model                 string
	LongContextActive     bool
	ContextWindowTokens   int64
	ContextTokensUsed     int64
	ContextTokensFree     int64
	ContextFillPct        float64
	ContextResetSuspected bool
	ContextSource         string
	ContextReportedAt     *time.Time
	SessionCostUSD        float64
	// SessionTotalCostUSD is the full session's spend (SUM(cost_usd) across
	// every agent_name in token_ledger for the session), set only on the
	// lead's row (AgentName==""). Unlike SessionCostUSD (per-agent, frozen
	// once that agent's own session stops being polled), this figure never
	// drops: token_ledger rows are never deleted, so it stays accurate even
	// after a teammate's own gauge row has been swept offline.
	SessionTotalCostUSD float64
	StatuslineJSON      *string
	// ContextBreakdownJSON is the per-category context-window breakdown as a
	// JSON object stored verbatim; empty means none reported.
	ContextBreakdownJSON string
	CompositionJSON      *string
	TokensInTotal        int64
	TokensOutTotal       int64
	ToolCallCountsJSON   *string
	ToolCallsTotal       int64
	// ToolCountsScope says what ToolCallCountsJSON counts: ToolCountsScopeAgent
	// (this agent's own calls in this session, from its transcript) or
	// ToolCountsScopeHost (the Prometheus host+agent_name aggregate, only for an
	// agent with no local transcript). The collector always writes one of the two;
	// "" appears only on a row hookd created that the collector has not yet
	// rewritten, and readers treat it as agent. Migration v83 backfills "host"
	// onto rows that already had (Prometheus) counts. Collector-owned.
	ToolCountsScope     string
	LastActivityTs      *time.Time
	LastActivityTool    string
	LastActivityDisplay string
	PressureLevel       string
	PressureLevelSince  *time.Time
	CollectorStatus     string
	UpdatedAt           time.Time
	FidelityNotes       *string
}

// ToolCountsScope values.
const (
	ToolCountsScopeAgent = "agent"
	ToolCountsScopeHost  = "host"
)

// CollectorStatusRestored marks a row rebuilt from token_ledger after its
// previous gauge row was swept or evicted: totals are exact, but the context
// reading is the last known observation rather than a fresh sample.
const CollectorStatusRestored = "restored"

// GaugeKey is the composite primary key for a gauge row.
type GaugeKey struct {
	Host      string
	SessionID string
	AgentName string
}

// GaugeFilter controls which gauge rows List returns.
type GaugeFilter struct {
	Host         string
	Runtime      string
	RosterID     string
	MinUpdatedAt *time.Time
}

// GaugeStore is agent-health gauge persistence: upsert (last-write-wins),
// point lookup, filtered listing, and offline sweep.
type GaugeStore interface {
	Upsert(ctx context.Context, row GaugeRow) error
	// UpdateActivity targets only last_activity_ts/tool/display — unlike
	// Upsert, it never touches the rest of the row, and it is a no-op if no
	// row exists yet for key (the collector's next Upsert tick creates one).
	UpdateActivity(ctx context.Context, key GaugeKey, display, tool string, ts time.Time) error
	Get(ctx context.Context, key GaugeKey) (GaugeRow, bool, error)
	List(ctx context.Context, filter GaugeFilter) ([]GaugeRow, error)
	// SweepOffline deletes rows older than cutoff whose session is closed or
	// absent; a row whose session is not closed is never swept (the session
	// owns the liveness clock; see semantic-conventions "Liveness clock").
	SweepOffline(ctx context.Context, cutoff time.Time) (int, error)
}

// CollectorRead is what the collector saw when it read the row it is about to
// rewrite; UpsertCollector applies its guarded columns only while the stored
// row still matches.
type CollectorRead struct {
	// ReportedAt is the stored context_reported_at (nil if NULL or no row).
	ReportedAt *time.Time
	// Breakdown is the stored context_breakdown_json ("" if NULL or no row).
	Breakdown string
}

// ColumnScopedWriter is an optional GaugeStore capability closing the
// collector/hookd lost-update race (review N3). Upsert rewrites the whole row
// from a prior Get, so a /context write landing between a writer's Get and
// its Upsert is reverted. The two writers instead own mostly disjoint columns:
//
//   - hookd (UpsertContextReport) owns the report columns: model and
//     runtime (only when the report carries one), long_context_active,
//     context_window_tokens/used/free, context_fill_pct, context_source,
//     context_reported_at, statusline_json and context_breakdown_json (the
//     last two only when provided). It never touches the collector's columns.
//   - the collector (UpsertCollector) owns every other column outright, and
//     writes the report columns only if the stored context_reported_at still
//     equals the value it read (a compare-and-set). The breakdown column is
//     guarded on its own prior value instead, so a totals-only refresh does
//     not void a breakdown update. A newer hookd write wins; the collector's
//     derived values are recomputed from the fresh row on the next tick.
//   - roster_id is shared and first-link-wins: hookd stamps it on a report only
//     when the stored value is NULL (COALESCE(roster_id, new)), so a new
//     session's row is linked before the collector has a ledger row for it, and
//     the collector writes COALESCE(new, stored), so neither side can erase the
//     other's link. Neither write is conditional on a read, so there is no race.
//   - shared, written by both without a guard: runtime (the collector writes
//     it from the ledger, hookd only when a report names one), collector_status
//     and updated_at (last write wins, harmless). last_activity_ts/tool/display
//     are also hookd's (UpdateActivity); the collector writes them only if its
//     timestamp is not older than the stored one.
//
// Stores that lack it (in-memory fakes) are written with Upsert instead.
type ColumnScopedWriter interface {
	// UpsertCollector writes row's collector-owned columns, the report columns
	// guarded by read.ReportedAt and the breakdown guarded by read.Breakdown.
	UpsertCollector(ctx context.Context, row GaugeRow, read CollectorRead) error
	// UpsertContextReport writes only the report columns of row, creating a
	// minimal row if none exists. An empty Runtime, Model, ContextBreakdownJSON
	// or nil StatuslineJSON keeps the stored value; a non-nil RosterID fills a
	// NULL stored roster_id and never replaces a set one.
	UpsertContextReport(ctx context.Context, row GaugeRow) error
}

// ReportFreshFor bounds how long a /context report from Claude Code itself
// (statusline or mod) stays authoritative for an agent's window/used/fill:
// younger than this it wins over every derived signal, older it is stale. The
// single definition shared by health-collector and hookd (CONTRACT §3, §3b).
const ReportFreshFor = 60 * time.Second

// ScraperFreshFor is how long a remote scraper's transcript report stays
// authoritative. The scraper posts about every 60 s, so the generic
// ReportFreshFor would let each report lapse just before its successor and the
// row would flicker between scraper and ledger values.
const ScraperFreshFor = 150 * time.Second

// freshFor is the freshness window for a context_source.
func freshFor(source string) time.Duration {
	if source == ContextSourceScraper {
		return ScraperFreshFor
	}
	return ReportFreshFor
}

// IsReportedSource reports whether a context_source is an authoritative report
// posted by Claude Code itself: the statusLine command or the plugin's mod.
func IsReportedSource(source string) bool {
	return source == ContextSourceStatusline || source == ContextSourceMod || source == ContextSourceScraper
}

// FreshReport reports whether row holds an authoritative report younger than
// ReportFreshFor at now.
func FreshReport(row GaugeRow, found bool, now time.Time) bool {
	return found && IsReportedSource(row.ContextSource) && row.ContextReportedAt != nil &&
		now.Sub(*row.ContextReportedAt) < freshFor(row.ContextSource)
}

// ConditionalReportWriter is an optional GaugeStore capability for hookd's
// transcript-source /context posts, whose outcome depends on what is stored
// (CONTRACT §3b): the caller reads the row, decides, and writes with a
// compare-and-set so a write that landed in between is never reverted.
type ConditionalReportWriter interface {
	// UpsertContextReportIf writes row's report columns exactly like
	// ColumnScopedWriter.UpsertContextReport, but only if the stored row is
	// still what the caller read: expectFound false means no row may exist
	// (the row is then created); otherwise context_reported_at must equal
	// expectReportedAt and context_breakdown_json must equal expectBreakdown
	// (empty meaning NULL). applied is false on a conflict, nothing written.
	UpsertContextReportIf(ctx context.Context, row GaugeRow, expectFound bool, expectReportedAt *time.Time, expectBreakdown string) (applied bool, err error)
	// UpsertContextReportIfBreakdown is the same write guarded on the stored
	// context_breakdown_json alone: for a report that overwrites the totals
	// anyway and only needs the breakdown it read to still be the stored one.
	UpsertContextReportIfBreakdown(ctx context.Context, row GaugeRow, expectFound bool, expectBreakdown string) (applied bool, err error)
}

// PhantomLeadCleaner is an optional GaugeStore capability: removing the
// lead-shaped (session, "") row a pane teammate's session got before its roster
// registration (review N4).
type PhantomLeadCleaner interface {
	// DeletePhantomLead deletes the gauge row (host, sessionID, agent_name "")
	// only if it has no roster_id (the collector stamps every real row), in one
	// statement, and reports whether a row was removed.
	DeletePhantomLead(ctx context.Context, host, sessionID string) (bool, error)
}
