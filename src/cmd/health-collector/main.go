// Command health-collector polls token_ledger for per-agent token usage
// and writes agent_health_gauge rows. It is the sole writer of the full gauge
// row for Claude Code sessions (hookd separately targets just
// last_activity_ts/tool/display via GaugeStore.UpdateActivity — see
// chooseLastActivity below for how this collector avoids clobbering that on
// its next tick). Designed to run as a systemd timer or long-lived daemon
// with a 15-second poll interval.
//
// R2 exception E2: this collector reads token_ledger directly via *sql.DB
// rather than through the store interface — a recorded cross-concern read,
// not an untracked one. R2 exception E3 is the same class: the gauge sweep
// (agenthealth/gauge/mysql SweepOffline) joins agent_health_gauge to the
// store concern's sessions table so a row is never swept while its session
// is open.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bmjdotnet/teamster/internal/agenthealth/breakdown"
	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	gaugemysql "github.com/bmjdotnet/teamster/internal/agenthealth/gauge/mysql"
	"github.com/bmjdotnet/teamster/internal/agenthealth/notify"
	"github.com/bmjdotnet/teamster/internal/agenthealth/pane"
	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/logging"
	"github.com/bmjdotnet/teamster/internal/pricing"
	"github.com/bmjdotnet/teamster/internal/store"
	_ "github.com/bmjdotnet/teamster/internal/store/mysql"
	"github.com/bmjdotnet/teamster/internal/version"
)

const defaultInterval = 15 * time.Second

// statuslineStaleAfter bounds how long a POST /context-reported window
// survives without a fresh report before collectTick falls back to the
// model-name heuristic. Generous relative to statusLine's default 10s
// refreshInterval: an agent whose statusLine stops reporting (disabled
// mid-session, or the process exited) reverts to the heuristic instead of
// serving a frozen value forever.
const statuslineStaleAfter = gauge.ReportFreshFor

// derivedRowRetention is the age of a roster or gauge row's last write
// (updated_at) past which the row is deleted, once its session is closed or
// gone. It is measured from the row's last write, not from the end of its
// session: updated_at freezes when the session stops producing events, the same
// moment last_seen does, and the reaper only closes the session GCStaleHours
// later. The grace a row gets after closure is therefore
// max(0, derivedRowRetention - GCStaleHours): zero whenever GCStaleHours is at
// least derivedRowRetention, as with the defaults (both 2h), so the row goes on
// the next sweep tick. It is the one retention window for every derived row;
// the liveness of a session itself is owned by sessions.status/last_seen and
// the reaper, never by these rows. See semantic-conventions "Liveness clock"
// (the retention window and the reaper threshold are not yet decoupled).
const derivedRowRetention = 2 * time.Hour

func main() { os.Exit(run()) }

func run() int {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Printf("health-collector %s\n", version.String())
			return 0
		}
	}

	logger := logging.Init("health-collector")

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config load failed", "error", err)
		return 1
	}

	var metricsAddr string
	fs := flag.NewFlagSet("health-collector", flag.ContinueOnError)
	fs.StringVar(&metricsAddr, "metrics-addr", "", "address for /metrics (the installer passes the port from teamster.yaml health-collector.metrics_port; default 9126); empty = disabled")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return 2
	}

	if cfg.StoreDSN.Raw == "" {
		logger.Error("TEAMSTER_STORE_DSN is required")
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	st, err := store.Open(ctx, cfg.StoreDSN.Raw)
	if err != nil {
		logger.Error("store open failed", "error", err)
		return 1
	}
	defer st.Close()

	resolver := pricing.NewResolver(st)
	// The resolver logs a failed refresh itself and serves embedded rates until
	// a later refresh succeeds.
	_ = resolver.Refresh(ctx)

	if metricsAddr != "" {
		reg := prometheus.NewRegistry()
		reg.MustRegister(newPricingCollector(resolver))
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		// A port clash disables /metrics only: the collector's real job (the
		// gauge) never depends on it, so it is a one-time WARN, not an ERROR.
		if err := serveMetrics(metricsAddr, mux); err != nil {
			slog.Warn("metrics listener disabled: cannot bind; the collector keeps running without /metrics "+
				"(set health-collector.metrics_port in teamster.yaml to a free port and re-install, or pass --metrics-addr)",
				"addr", metricsAddr, "err", err)
		}
	}

	drvDSN, err := toDriverDSN(cfg.StoreDSN.Raw)
	if err != nil {
		logger.Error("parse DSN for gauge DB", "error", err)
		return 1
	}
	gaugeDB, err := sql.Open("mysql", drvDSN)
	if err != nil {
		logger.Error("open gauge DB", "error", err)
		return 1
	}
	defer gaugeDB.Close()
	if err := gaugeDB.PingContext(ctx); err != nil {
		logger.Error("gauge DB ping failed", "error", err)
		return 1
	}

	gs := gaugemysql.New(gaugeDB)
	engine := notify.NewEngine(notify.DefaultThresholdConfig())
	if cfg.HookServerURL != "" {
		nudgeURL := strings.TrimSuffix(cfg.HookServerURL, "/event") + "/nudge"
		engine.RegisterDelivery(notify.NewNudgeDelivery(nudgeURL))
	}
	compTracker := newCompositionTracker()
	teammateTracker := newTeammateContextTracker()

	prom := resolvePromClient(cfg)
	if prom == nil {
		logger.Info("prometheus tool-call enrichment disabled: no Prometheus URL resolvable")
	}
	var promWarned bool

	logger.Info("health-collector started",
		"host", cfg.Host, "interval", defaultInterval.String())
	collectLoop(ctx, st, resolver, gs, engine, compTracker, teammateTracker, prom, &promWarned, cfg.Host, defaultInterval)
	logger.Info("health-collector stopped")
	return 0
}

// resolvePromClient applies the same precedence as cmd/rollup: an explicit
// TEAMSTER_PROMETHEUS_URL override, else the configured Prometheus port on
// localhost, else nil (disabled — not every install runs Prometheus).
func resolvePromClient(cfg config.Config) *promClient {
	if cfg.PrometheusMode == "none" {
		return nil
	}
	promURL := os.Getenv("TEAMSTER_PROMETHEUS_URL")
	if promURL == "" && cfg.PrometheusPort != 0 {
		promURL = fmt.Sprintf("http://localhost:%d", cfg.PrometheusPort)
	}
	if promURL == "" {
		return nil
	}
	return newPromClient(promURL)
}

func collectLoop(ctx context.Context, st store.Store, resolver *pricing.Resolver, gs gauge.GaugeStore, engine *notify.Engine, compTracker *compositionTracker, teammateTracker *teammateContextTracker, prom *promClient, promWarned *bool, host string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	highWater := make(map[string]time.Time)
	prevContext := make(map[string]int64)
	// costTotals accumulates SessionCostUSD purely in memory, never by
	// adding onto the persisted gauge row's existing value (see
	// collectTick) — a lead's row can carry a pre-039f718 statusLine-era
	// cost that already summed the ENTIRE session including every
	// teammate's spend. Accumulating token_ledger deltas on top of that
	// forever re-inflates the lead's total (and, transitively, the fleet
	// team-cost sum). Since highWater[k] starts unset for every key on
	// collector start, the first tick for any (session, agent) naturally
	// queries token_ledger's full history for that agent (since > zero
	// time) and seeds costTotals[k] with the true total — self-healing on
	// every collector restart too, not just this one-time transition.
	costTotals := make(map[string]float64)
	// tokensInTotals/tokensOutTotals mirror costTotals exactly: an in-memory
	// accumulator seeded purely from token_ledger deltas, never by adding
	// onto the persisted gauge row's TokensInTotal/TokensOutTotal. Reading
	// existing.TokensInTotal back and adding deltaIn on top of it double
	// counts on every collector restart, because highWater[k] is also unset
	// after a restart — the first post-restart tick's deltaIn is already the
	// agent's FULL token history (queried since the zero time), so adding
	// the already-persisted cumulative total on top doubles it, and every
	// subsequent restart doubles it again.
	tokensInTotals := make(map[string]int64)
	tokensOutTotals := make(map[string]int64)
	rosterIDs := make(map[string]string)
	teamNames := make(map[string]string)
	agentIDs := make(map[string]string)
	var lastSweep time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			collectTick(ctx, st, resolver, gs, engine, compTracker, teammateTracker, prom, promWarned, host, highWater, prevContext, costTotals, tokensInTotals, tokensOutTotals, rosterIDs, teamNames, agentIDs)

			// Throttled to once per 1min, independent of the (much shorter)
			// poll interval. Retention only: neither sweep deletes a row
			// whose session is not closed.
			if time.Since(lastSweep) > time.Minute {
				cutoff := time.Now().Add(-derivedRowRetention)
				if n, err := gs.SweepOffline(ctx, cutoff); err != nil {
					slog.Warn("gauge sweep", "error", err)
				} else if n > 0 {
					slog.Info("swept offline gauge rows", "deleted", n)
				}
				// Same retention for the roster row: it is derived from the same
				// session, so both sweeps spare any row whose session is not
				// closed (GitHub #43) and age out the rest on a shared window.
				if n, err := st.SweepStaleRoster(ctx, cutoff); err != nil {
					slog.Warn("roster sweep", "error", err)
				} else if n > 0 {
					slog.Info("swept stale roster entries", "deleted", n)
				}
				lastSweep = time.Now()
			}
		}
	}
}

type ledgerRow struct {
	AgentName        string
	Runtime          string
	Model            string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CacheWrite1h     int64
	CacheWrite5m     int64
	TotalInput       int64
	NText            int64
	NToolUse         int64
	NThinking        int64
	Timestamp        time.Time
}

func collectTick(ctx context.Context, st store.Store, resolver *pricing.Resolver, gs gauge.GaugeStore, engine *notify.Engine, compTracker *compositionTracker, teammateTracker *teammateContextTracker, prom *promClient, promWarned *bool, host string, highWater map[string]time.Time, prevContext map[string]int64, costTotals map[string]float64, tokensInTotals map[string]int64, tokensOutTotals map[string]int64, rosterIDs map[string]string, teamNames map[string]string, agentIDs map[string]string) {
	rx, ok := st.(store.RawExecutor)
	if !ok {
		slog.Warn("store does not support RawExecutor — cannot query token_ledger")
		return
	}

	sessions, err := discoverActiveSessions(ctx, rx)
	if err != nil {
		slog.Warn("discover active sessions", "error", err)
		return
	}

	// Per-session lead model/window, from statusline-sourced gauge rows
	// only. Used exclusively as teammateContextTracker.Update's last-resort
	// same-model fallback (a teammate whose own model-class window lookup
	// fails but is confirmed to be running the identical model string as the
	// lead borrows the lead's known window) — NOT a blanket inheritance for
	// every teammate, which is what this used to do (see removed
	// applyLeadWindowOverride, commit e587d3a): a teammate's context window
	// is now resolved from its OWN transcript first (see teammate_context.go).
	leadWindows := make(map[string]int64)
	leadModels := make(map[string]string)
	for _, sk := range sessions {
		if sk.AgentName != "" {
			continue
		}
		existing, found, err := gs.Get(ctx, gauge.GaugeKey{Host: gaugeHostFor(sk, host), SessionID: sk.SessionID, AgentName: ""})
		if err == nil && found && isReportedSource(existing.ContextSource) && existing.ContextWindowTokens > 0 {
			leadWindows[sk.SessionID] = existing.ContextWindowTokens
			leadModels[sk.SessionID] = existing.Model
		}
	}

	// Fetched once per tick (per host), not once per session — the metric
	// carries no session_id label (internal/observability/metrics.go), so
	// there's nothing more specific to query per-session anyway.
	var toolCounts map[string]map[string]int64
	if prom != nil {
		tc, err := prom.ToolCounts(ctx, host)
		if err != nil {
			if !*promWarned {
				slog.Warn("prometheus tool-count query failed; leaving tool_calls_total/tool_call_counts_json unchanged until it recovers", "error", err)
				*promWarned = true
			}
		} else {
			toolCounts = tc
			*promWarned = false
		}
	}

	for _, sk := range sessions {
		k := sk.SessionID + "|" + sk.AgentName

		var entry store.RosterEntry
		haveEntry := false
		if _, ok := rosterIDs[k]; !ok {
			if rid, err := st.ResolveRosterID(ctx, sk.SessionID, sk.AgentName); err == nil {
				rosterIDs[k] = rid
				if rid != "" {
					if e, err := st.GetRosterEntry(ctx, rid); err == nil {
						entry, haveEntry = e, true
					}
				}
			}
		} else if e, err := st.GetRosterEntry(ctx, rosterIDs[k]); err != nil {
			// Cached roster_id no longer resolves (e.g. purged by SQL
			// cleanup) — drop it so the next tick re-resolves via
			// ResolveRosterID instead of joining against a dead row.
			delete(rosterIDs, k)
			delete(agentIDs, k)
		} else {
			entry, haveEntry = e, true
		}
		if haveEntry {
			// Always track the roster's current value: registerPeer can name or
			// rename the team after the first tick, and a first-write-wins cache
			// would pin the gauge row to the earlier (often blank) name.
			teamNames[k] = entry.TeamName
			if entry.AgentID != "" && entry.AgentID != agentIDs[k] {
				agentIDs[k] = entry.AgentID
			}
		}

		// Walk the agent's transcript BEFORE reading the gauge row: the walk
		// does not depend on it, and doing it inside the Get->Upsert window
		// would widen the race the compare-and-set has to lose. Every tick,
		// even when a fresh report wins the occupancy fields, because the same
		// cursor feeds the breakdown. The lead's own transcript feeds only the
		// breakdown (occupancy for the lead stays mod/statusline).
		var walked teammateContextResult
		// Codex agents have no Claude transcript. The roster runtime may be
		// blank, so the tracker also remembers agents whose ledger rows were
		// Codex (below); the first pass for an unmarked one is a harmless
		// failed, back-off-cached lookup.
		if entry.Runtime != store.RateRuntimeCodex && !teammateTracker.IsCodex(sk.SessionID, sk.AgentName) {
			if sk.AgentName == "" {
				teammateTracker.Update(sk.SessionID, "", "", store.BackendLead, "", 0, false)
			} else {
				leadWindow, leadWindowOK := leadWindows[sk.SessionID]
				walked = teammateTracker.Update(sk.SessionID, sk.AgentName, agentIDs[k], entry.Backend, leadModels[sk.SessionID], leadWindow, leadWindowOK)
			}
		}

		existing, existingFound, getErr := gs.Get(ctx, gauge.GaugeKey{Host: gaugeHostFor(sk, host), SessionID: sk.SessionID, AgentName: sk.AgentName})
		if getErr != nil {
			existingFound = false
		}

		since := highWater[k]
		// A swept or evicted gauge row leaves the in-memory accumulators
		// pointing at nothing durable. Rebuild from the full ledger history
		// (accumulators reset, so each ledger row is counted exactly once)
		// instead of resuming from the high-water mark with a zero row.
		restored := false
		if getErr == nil && !existingFound && !since.IsZero() {
			since = time.Time{}
			delete(highWater, k)
			delete(costTotals, k)
			delete(tokensInTotals, k)
			delete(tokensOutTotals, k)
			delete(prevContext, k)
			restored = true
		}

		rows, err := queryTokenLedger(ctx, rx, sk.SessionID, sk.AgentName, since)
		if err != nil {
			slog.Warn("query token_ledger", "session", sk.SessionID, "agent", sk.AgentName, "error", err)
			continue
		}
		if len(rows) == 0 {
			// No token_ledger data yet (token-scraper hasn't run, or genuinely
			// hasn't billed any tokens for this session). A gauge row may
			// already exist here — created by StatusLine's POST /context
			// (handleContextReport) before this collector's first pass ever
			// runs — but with an empty model, since only a per-agent report
			// (the mod, or the fallback subagentStatusLine) ever carries one. Backfill just the model field from the
			// sessions table (now populated at hook registration — see
			// internal/server/server.go's dispatchObservability) so the
			// health API doesn't have to wait for token_ledger before
			// reporting a model. Read-modify-write on the existing row only:
			// there's no token_ledger data to recompute anything else from.
			refreshIdleBreakdown(ctx, gs, teammateTracker, sk, gaugeHostFor(sk, host), entry.Backend, existing, existingFound)
			backfillModelFromSession(ctx, st, gs, gaugeHostFor(sk, host), sk.SessionID, sk.AgentName)
			continue
		}

		latest := rows[len(rows)-1]
		if latest.Runtime == store.RateRuntimeCodex {
			teammateTracker.MarkCodex(sk.SessionID, sk.AgentName)
		}

		var deltaIn, deltaOut int64
		for _, r := range rows {
			deltaIn += r.InputTokens
			deltaOut += r.OutputTokens
		}
		costUSD := costTotals[k] + costForRows(ctx, resolver, rows)
		tokensIn := tokensInTotals[k] + deltaIn
		tokensOut := tokensOutTotals[k] + deltaOut
		var window, contextUsed int64
		var longCtx bool
		var fillPct float64
		var contextSource string
		var sessionTotalCost float64
		var reportedModel string
		if latest.Runtime == store.RateRuntimeCodex {
			window, contextUsed, longCtx, fillPct, contextSource = chooseCodexContext(existing, existingFound)
			sessionTotalCost = existing.SessionTotalCostUSD
			if sk.AgentName == "" {
				if cost, err := querySessionTotalCost(ctx, rx, sk.SessionID); err != nil {
					slog.Warn("query session total cost", "session", sk.SessionID, "error", err)
				} else {
					sessionTotalCost = cost
				}
			}
		} else if sk.AgentName == "" {
			window, contextUsed, longCtx, fillPct, contextSource = chooseContextWindow(existing, existingFound, time.Now(), latest.TotalInput, latest.Model)
			// Computed once per session per tick (on the lead's row only,
			// never per teammate) directly from token_ledger — the durable
			// source of truth, unlike session_cost_usd/costTotals above
			// which is scoped to one agent_name and stops advancing (though
			// never reset) once that agent's own session leaves
			// discoverActiveSessions's active set. A teammate who finishes
			// and is later swept by SweepOffline's 2h cutoff still has
			// their spend counted here, because this sums every agent_name
			// in token_ledger for the session, not just currently-active
			// ones. ctop's team-total header should read this field on the
			// lead's row instead of summing per-agent SessionCostUSD across
			// gauge rows, which silently drops swept agents.
			if cost, err := querySessionTotalCost(ctx, rx, sk.SessionID); err != nil {
				slog.Warn("query session total cost", "session", sk.SessionID, "error", err)
				sessionTotalCost = existing.SessionTotalCostUSD
			} else {
				sessionTotalCost = cost
			}
		} else {
			leadWindow, leadWindowOK := leadWindows[sk.SessionID]
			result := walked
			if freshReport(existing, existingFound, time.Now()) {
				window, contextUsed, longCtx, fillPct, contextSource = existing.ContextWindowTokens, existing.ContextTokensUsed, existing.LongContextActive, existing.ContextFillPct, existing.ContextSource
				reportedModel = existing.Model
			} else {
				if result.Source == gauge.ContextSourceUnavailable {
					result = teammateContextFromLedger(latest.Model, latest.TotalInput, leadModels[sk.SessionID], leadWindow, leadWindowOK)
				}
				window, contextUsed, longCtx, fillPct, contextSource = result.Window, result.Used, result.LongCtx, result.FillPct, result.Source
			}
		}
		free := window - contextUsed
		if free < 0 {
			free = 0
		}

		prevCtx := prevContext[k]
		resetSuspected := prevCtx > 0 && contextUsed < prevCtx/2
		prevContext[k] = contextUsed

		now := time.Now().UTC()
		lastActivityTs, lastActivityTool, lastActivityDisplay := chooseLastActivity(existing, existingFound, latest.Timestamp)

		agentKey := notify.AgentKey{
			Host:      gaugeHostFor(sk, host),
			SessionID: sk.SessionID,
			AgentName: sk.AgentName,
			RosterID:  rosterIDs[k],
			TeamName:  teamNames[k],
		}
		pressureLevel, pressureLevelSince := engine.Evaluate(ctx, agentKey, fillPct)

		row := gauge.GaugeRow{
			Host:                  gaugeHostFor(sk, host),
			SessionID:             sk.SessionID,
			AgentName:             sk.AgentName,
			Runtime:               latest.Runtime,
			Model:                 modelOr(reportedModel, latest.Model),
			LongContextActive:     longCtx,
			ContextWindowTokens:   window,
			ContextTokensUsed:     contextUsed,
			ContextTokensFree:     free,
			ContextFillPct:        fillPct,
			ContextResetSuspected: resetSuspected,
			ContextSource:         contextSource,
			ContextReportedAt:     existing.ContextReportedAt,
			SessionCostUSD:        costUSD,
			SessionTotalCostUSD:   sessionTotalCost,
			StatuslineJSON:        existing.StatuslineJSON,
			ContextBreakdownJSON:  existing.ContextBreakdownJSON,
			TokensInTotal:         tokensIn,
			TokensOutTotal:        tokensOut,
			LastActivityTs:        &lastActivityTs,
			LastActivityTool:      lastActivityTool,
			LastActivityDisplay:   lastActivityDisplay,
			PressureLevel:         pressureLevel,
			PressureLevelSince:    &pressureLevelSince,
			CollectorStatus:       "fresh",
			UpdatedAt:             now,
		}
		if latest.Runtime != store.RateRuntimeCodex {
			row.ContextBreakdownJSON = chooseBreakdown(teammateTracker, sk, entry.Backend, existing.ContextBreakdownJSON, window, contextUsed, freshScaleTarget(existing, existingFound, time.Now()))
		}
		if restored {
			row.CollectorStatus = gauge.CollectorStatusRestored
		}
		if rid, ok := rosterIDs[k]; ok {
			row.RosterID = &rid
		}
		row.CompositionJSON = compTracker.Update(sk.SessionID, sk.AgentName, agentIDs[k], entry.Backend)

		var freshToolCounts map[string]int64
		hasFreshToolCounts := false
		if toolCounts != nil {
			if fc, ok := toolCounts[sk.AgentName]; ok && len(fc) > 0 {
				freshToolCounts = fc
				hasFreshToolCounts = true
			}
		}
		cleanPanePhantom(ctx, st, gs, teammateTracker, sk, gaugeHostFor(sk, host), entry.Backend)
		localCounts, hasLocalCounts := teammateTracker.ToolCounts(sk.SessionID, sk.AgentName)
		row.ToolCallCountsJSON, row.ToolCallsTotal, row.ToolCountsScope = chooseToolCountsScoped(existing, existingFound, freshToolCounts, hasFreshToolCounts, localCounts, hasLocalCounts)

		if err := upsertCollectorRow(ctx, gs, row, gauge.CollectorRead{ReportedAt: existing.ContextReportedAt, Breakdown: existing.ContextBreakdownJSON}); err != nil {
			slog.Warn("gauge upsert", "session", sk.SessionID, "agent", sk.AgentName, "error", err)
			continue
		}

		costTotals[k] = costUSD
		tokensInTotals[k] = tokensIn
		tokensOutTotals[k] = tokensOut
		highWater[k] = latest.Timestamp
	}
	teammateTracker.Evict(time.Now())
}

// freshScaleTarget reports whether existing holds a fresh report that the
// transcript categories should be scaled to (total_basis "mod"): a mod or
// statusline report, which reads the live context. A scraper report is the same
// transcript's own exact usage, so the envelope anchors to usage instead.
func freshScaleTarget(existing gauge.GaugeRow, found bool, now time.Time) bool {
	return freshReport(existing, found, now) &&
		(existing.ContextSource == gauge.ContextSourceMod || existing.ContextSource == gauge.ContextSourceStatusline)
}

// chooseBreakdown decides the context_breakdown_json the collector writes for
// one agent: the stored value carried forward unless the transcript supplies a
// better one (CONTRACT §3). Lead with an engine breakdown: it keeps every category and
// only its "messages" row gains transcript children. Otherwise: a transcript
// envelope, scaled to a fresh mod/statusline total when one exists; a stored
// breakdown from another source is never replaced. Gate failures write nothing.
func chooseBreakdown(tr *teammateContextTracker, sk store.SessionKey, backend string, existing string, window, used int64, fresh bool) string {
	src := breakdown.Source(existing)
	// Lead-like: the lead, or a pane teammate (its own top-level session, measured
	// exactly by its own mod), decided by the roster's stored backend, never by
	// name. Its engine breakdown is kept and only gains transcript children.
	leadLike := sk.AgentName == "" || backend == store.BackendPane
	if leadLike && src == breakdown.EngineSource {
		if out, changed := tr.LeadChildren(sk.SessionID, sk.AgentName, existing); changed {
			return out
		}
		return existing
	}
	// Otherwise a full transcript envelope, which replaces only an absent or
	// transcript-sourced breakdown, or an engine breakdown on a row that can
	// never legitimately hold one (misrouted or forged; hookd now drops those, so
	// this heals rows poisoned before that check).
	// Only with a KNOWN backend: a failed roster lookup (or an entry with no
	// backend yet) must never cost a row its engine breakdown.
	healable := !leadLike && backend != "" && src == breakdown.EngineSource
	if existing != "" && src != transcriptBreakdownSource && !healable {
		return existing
	}
	var scaleTo int64
	if fresh {
		scaleTo = used
	}
	if out, ok := tr.Breakdown(sk.SessionID, sk.AgentName, window, scaleTo); ok {
		return out
	}
	return existing
}

const transcriptBreakdownSource = "transcript"

// serveMetrics binds addr synchronously, so a clash is reported to the caller
// once at startup instead of from a goroutine, then serves h in the background.
func serveMetrics(addr string, h http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	go func() {
		if err := http.Serve(ln, h); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("metrics listener stopped", "addr", addr, "err", err)
		}
	}()
	return nil
}

// cleanPanePhantom removes the lead-shaped (session,"") gauge row left behind by
// a pane teammate's early reports or an older build, once per session per
// process: for a pane-backend row whose session has no lead roster row and
// exactly one pane row (the same predicate hookd uses to re-attribute reports),
// and only when that row has no roster_id (every real row gets one).
func cleanPanePhantom(ctx context.Context, st store.Store, gs gauge.GaugeStore, tr *teammateContextTracker, sk store.SessionKey, gaugeHost, backend string) {
	cl, ok := gs.(gauge.PhantomLeadCleaner)
	if !ok || backend != store.BackendPane || sk.AgentName == "" || !tr.firstPaneCleanup(sk.SessionID) {
		return
	}
	entries, err := st.ListRosterEntries(ctx, store.RosterFilter{SessionID: sk.SessionID})
	if err != nil {
		delete(tr.paneCleaned, sk.SessionID) // retry next tick
		return
	}
	if _, ok := pane.TeammateName(entries); !ok {
		return
	}
	if removed, err := cl.DeletePhantomLead(ctx, gaugeHost, sk.SessionID); err != nil {
		delete(tr.paneCleaned, sk.SessionID)
		slog.Warn("remove phantom lead row", "session", sk.SessionID, "error", err)
	} else if removed {
		slog.Info("removed phantom lead-shaped row of a pane teammate session", "session", sk.SessionID)
	}
}

// refreshIdleBreakdown re-evaluates the breakdown of a known row that had no new
// token_ledger rows this tick: the transcript may have moved, or the stored
// breakdown may be one chooseBreakdown replaces (a poisoned engine breakdown on
// an idle agent), and neither depends on the ledger advancing. It writes only
// when the chosen breakdown differs from the stored one, through the same
// guarded collector write.
func refreshIdleBreakdown(ctx context.Context, gs interface {
	Upsert(ctx context.Context, row gauge.GaugeRow) error
}, tr *teammateContextTracker, sk store.SessionKey, gaugeHost, backend string, existing gauge.GaugeRow, found bool) {
	if !found || existing.Runtime == store.RateRuntimeCodex || tr.IsCodex(sk.SessionID, sk.AgentName) {
		return
	}
	next := chooseBreakdown(tr, sk, backend, existing.ContextBreakdownJSON, existing.ContextWindowTokens, existing.ContextTokensUsed,
		freshScaleTarget(existing, true, time.Now()))
	if next == existing.ContextBreakdownJSON {
		return
	}
	row := existing
	row.ContextBreakdownJSON = next
	read := gauge.CollectorRead{ReportedAt: existing.ContextReportedAt, Breakdown: existing.ContextBreakdownJSON}
	if err := upsertCollectorRow(ctx, gs, row, read); err != nil {
		slog.Warn("idle breakdown refresh", "session", sk.SessionID, "agent", sk.AgentName, "error", err)
	}
}

// upsertCollectorRow writes the collector's row so it cannot revert a hookd
// /context write that landed after the collector read the row (review N3):
// report-owned columns (context window/used/fill/source, model, statusline and
// breakdown JSON, context_reported_at) are applied only while the stored
// context_reported_at still equals read.ReportedAt (the breakdown is guarded on
// its own prior value, read.Breakdown); the collector-owned columns always apply. Stores without column-scoped writes get the plain Upsert.
func upsertCollectorRow(ctx context.Context, gs interface {
	Upsert(ctx context.Context, row gauge.GaugeRow) error
}, row gauge.GaugeRow, read gauge.CollectorRead) error {
	if cw, ok := gs.(gauge.ColumnScopedWriter); ok {
		return cw.UpsertCollector(ctx, row, read)
	}
	return gs.Upsert(ctx, row)
}

// sessionModelReader is the minimal capability backfillModelFromSession
// needs from store.Store — narrower so it's fakeable in tests without
// implementing the full aggregate interface (Store composes a dozen+
// role-based sub-interfaces; collectTick's real store.Store argument
// already satisfies this structurally, no caller change required).
type sessionModelReader interface {
	GetSession(ctx context.Context, key store.SessionKey) (store.Session, error)
}

// gaugeModelStore is the minimal capability backfillModelFromSession needs
// from gauge.GaugeStore, for the same testability reason as
// sessionModelReader above.
type gaugeModelStore interface {
	Get(ctx context.Context, key gauge.GaugeKey) (gauge.GaugeRow, bool, error)
	Upsert(ctx context.Context, row gauge.GaugeRow) error
}

// backfillModelFromSession patches an existing gauge row's empty Model field
// from the sessions table, when there's no token_ledger data to derive one
// from (see collectTick's len(rows)==0 branch). No-op if there's no gauge
// row yet, the gauge row already has a model, or the sessions table doesn't
// have one either (sessions.model is now set at hook registration time —
// internal/server/server.go's dispatchObservability — but that's a
// settings.json default, not always available). Every other gauge field is
// left exactly as it was: there's nothing here to recompute without
// token_ledger data.
func backfillModelFromSession(ctx context.Context, st sessionModelReader, gs gaugeModelStore, host, sessionID, agentName string) {
	existing, found, err := gs.Get(ctx, gauge.GaugeKey{Host: host, SessionID: sessionID, AgentName: agentName})
	if err != nil || !found || existing.Model != "" {
		return
	}
	sess, err := st.GetSession(ctx, store.SessionKey{SessionID: sessionID, AgentName: agentName})
	if err != nil || sess.Model == "" {
		return
	}
	existing.Model = sess.Model
	// Column-scoped (review S2): a whole-row Upsert here would revert a /context
	// report that landed after the Get above, in exactly the seconds after a
	// spawn when reports and this backfill coincide.
	read := gauge.CollectorRead{ReportedAt: existing.ContextReportedAt, Breakdown: existing.ContextBreakdownJSON}
	if err := upsertCollectorRow(ctx, gs, existing, read); err != nil {
		slog.Warn("backfill gauge model from session", "session", sessionID, "agent", agentName, "error", err)
	}
}

func discoverActiveSessions(ctx context.Context, rx store.RawExecutor) ([]store.SessionKey, error) {
	// Include recently-closed sessions: short-lived sub-subagents can
	// go active→closed between poll ticks (15s) and would never be
	// discovered if we only looked at status='active'. A 5-minute
	// grace window ensures they get at least one gauge write.
	cutoff := time.Now().UTC().Add(-5 * time.Minute)
	rows, err := rx.QueryRaw(ctx,
		`SELECT DISTINCT session_id, agent_name, host FROM sessions
		 WHERE status = 'active'
		    OR (status = 'closed' AND last_seen > ?)`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []store.SessionKey
	for rows.Next() {
		var sk store.SessionKey
		if err := rows.Scan(&sk.SessionID, &sk.AgentName, &sk.Host); err != nil {
			return nil, err
		}
		result = append(result, sk)
	}
	return result, rows.Err()
}

// gaugeHostFor picks the gauge row's host label: the session's own recorded
// host when known, falling back to the collector's own host only for
// sessions with no host on record yet (e.g. a pre-existing row created
// before sessions.host was populated).
func gaugeHostFor(sk store.SessionKey, collectorHost string) string {
	if sk.Host != "" {
		return sk.Host
	}
	return collectorHost
}

func queryTokenLedger(ctx context.Context, rx store.RawExecutor, sessionID, agentName string, since time.Time) ([]ledgerRow, error) {
	rows, err := rx.QueryRaw(ctx, `
		SELECT agent_name, runtime, model, input_tokens, output_tokens,
		       cache_read_tokens, cache_write_tokens, cache_write_1h, cache_write_5m,
		       total_input, n_text, n_tool_use, n_thinking, timestamp
		FROM token_ledger
		WHERE session_id = ? AND agent_name = ? AND timestamp > ?
		ORDER BY timestamp`,
		sessionID, agentName, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ledgerRow
	for rows.Next() {
		var r ledgerRow
		if err := rows.Scan(
			&r.AgentName, &r.Runtime, &r.Model, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheWriteTokens, &r.CacheWrite1h, &r.CacheWrite5m,
			&r.TotalInput, &r.NText, &r.NToolUse, &r.NThinking, &r.Timestamp,
		); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// querySessionTotalCost sums token_ledger's own cost_usd column across every
// agent_name for a session — the durable full-session spend, unaffected by
// any individual agent's sessions.status or by SweepOffline deleting that
// agent's gauge row. Deliberately reads the persisted cost_usd column rather
// than recomputing via costForRows/internal/pricing: cost_usd was priced
// once at ingest time, so summing it needs no per-row rate lookups (cheap
// even over a session's full history) and isn't affected by model_pricing
// changing since — a rate gap only affects costForRows's live recompute,
// never this stored-value sum, once ingest had the correct rates.
func querySessionTotalCost(ctx context.Context, rx store.RawExecutor, sessionID string) (float64, error) {
	rows, err := rx.QueryRaw(ctx,
		`SELECT COALESCE(SUM(cost_usd), 0) FROM token_ledger WHERE session_id = ?`,
		sessionID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var total float64
	if rows.Next() {
		if err := rows.Scan(&total); err != nil {
			return 0, err
		}
	}
	return total, rows.Err()
}

// costForRows sums each new ledger row's own per-row cost — component
// token columns (input/output/cache_read/cache_write, split by the 5m/1h
// cache-write TTL tier since they price differently) × internal/pricing
// rates, keyed by that row's OWN model (the real API model ID
// token-scraper recorded, never a sidecar alias), priced at the rate in effect
// at that row's own timestamp. Deliberately never uses
// TotalInput: that column is occupancy-shaped (context-window fill), not
// cost-shaped, and would double- or under-count depending on cache state.
// token-scraper already dedups output_tokens growth across sidechain lines
// before writing token_ledger, so summing rows as-is here is correct — no
// further dedup needed. Never reads token_ledger: rates come from the
// resolver's in-memory snapshot, so it's unit-testable with a fake RateSource.
func costForRows(ctx context.Context, resolver *pricing.Resolver, rows []ledgerRow) float64 {
	var total float64
	for _, r := range rows {
		total += resolver.Price(ctx, r.Runtime, r.Model, r.Timestamp, pricing.Tokens{
			Input:        r.InputTokens,
			Output:       r.OutputTokens,
			CacheRead:    r.CacheReadTokens,
			CacheWrite5m: r.CacheWrite5m,
			CacheWrite1h: r.CacheWrite1h,
		}).CostUSD
	}
	return total
}

// defaultContextWindow is the LEAD's last-resort context window when no
// fresh StatusLine report exists for it (see chooseContextWindow) — a
// degraded estimate, marked as such via gauge.ContextSourceHeuristic, not a
// guess at the account's actual entitlement. The old model-name/host "[1m]"
// heuristic (contextWindowForModel/hostHasLongContext) is gone: StatusLine's
// own resolved, plan/entitlement-aware context_window_size is the only
// authoritative source for the lead now (see context-window-detection.md —
// a Pro-tier account without usage credits gets 200k even on a model whose
// name implies 1M, which the old heuristic got wrong). Teammates never reach
// this fallback — the main statusLine never fires for them, and unless the
// mod has reported (a fresh ContextSourceMod row wins, see freshReport) they
// are resolved by teammateContextTracker (teammate_context.go) instead, landing on
// gauge.ContextSourceUnavailable rather than this flat default when their
// own transcript-derived signal isn't available.
var defaultContextWindow int64 = 1_000_000

// modelOr returns preferred when non-empty, else fallback.
func modelOr(preferred, fallback string) string {
	if preferred != "" {
		return preferred
	}
	return fallback
}

// isReportedSource reports whether a context_source is an authoritative
// report posted to hookd's /context by Claude Code itself: the statusLine
// command or the plugin's mod.
func isReportedSource(source string) bool { return gauge.IsReportedSource(source) }

// freshReport reports whether existing holds an authoritative report younger
// than statuslineStaleAfter.
func freshReport(existing gauge.GaugeRow, found bool, now time.Time) bool {
	return gauge.FreshReport(existing, found, now)
}

// chooseContextWindow decides the LEAD's context window for one collectTick
// pass: trust a fresh statusLine-reported window (POST /context,
// gauge.ContextSourceStatusline) over the model-class fallback, over the
// defaultContextWindow last resort.
// Never called for a teammate (see collectTick's sk.AgentName branch) — a
// pure function, no DB access, so the decision is unit-testable without
// mocking token_ledger/sessions queries.
//
// Prefers the existing gauge row's statusLine-sourced values when they exist
// and are younger than statuslineStaleAfter. When statusLine is unavailable
// (remote hosts, stale sessions), falls back to the model-class context
// window map (contextWindowForModel in teammate_context.go) — the same map
// teammates use, giving 1M for all known Claude model classes. Falls back
// to defaultContextWindow only for unknown/empty models.
func chooseContextWindow(existing gauge.GaugeRow, existingFound bool, now time.Time, heuristicUsed int64, model string) (window, contextUsed int64, longCtx bool, fillPct float64, source string) {
	if freshReport(existing, existingFound, now) {
		return existing.ContextWindowTokens, existing.ContextTokensUsed, existing.LongContextActive, existing.ContextFillPct, existing.ContextSource
	}

	if w, ok := contextWindowForModel(model); ok {
		contextUsed = heuristicUsed
		if w > 0 {
			fillPct = float64(contextUsed) / float64(w)
		}
		return w, contextUsed, w > longContextWindowThreshold, fillPct, gauge.ContextSourceHeuristic
	}

	window = defaultContextWindow
	contextUsed = heuristicUsed
	if window > 0 {
		fillPct = float64(contextUsed) / float64(window)
	}
	return window, contextUsed, window > longContextWindowThreshold, fillPct, gauge.ContextSourceHeuristic
}

// chooseCodexContext resolves a codex-runtime row's context fields. A report
// from the codex context subscriber (ContextSourceCodexAppserver) is kept
// regardless of age: reports arrive only per API response and an idle
// session's context does not change, so decaying it after
// statuslineStaleAfter would replace exact data with a guess. With no report
// yet, nothing is fabricated — no model-class guess and never the Claude
// defaultContextWindow: window/used/fill stay zero with the heuristic source.
func chooseCodexContext(existing gauge.GaugeRow, existingFound bool) (window, contextUsed int64, longCtx bool, fillPct float64, source string) {
	if existingFound && existing.ContextSource == gauge.ContextSourceCodexAppserver && existing.ContextWindowTokens > 0 {
		return existing.ContextWindowTokens, existing.ContextTokensUsed, existing.LongContextActive, existing.ContextFillPct, gauge.ContextSourceCodexAppserver
	}
	return 0, 0, false, 0, gauge.ContextSourceHeuristic
}

// chooseLastActivity decides last_activity_ts/tool/display for one
// collectTick agent. This collector has no fresh signal of its own for
// tool/display — that's hookd's job (GaugeStore.UpdateActivity, called
// per hook event) — so it always carries the existing row's values forward
// rather than zeroing them via its next full Upsert. ledgerTs (the latest
// token_ledger row's timestamp) is still a legitimate activity signal in its
// own right, so it wins only when it is newer than whatever hookd already
// recorded.
func chooseLastActivity(existing gauge.GaugeRow, existingFound bool, ledgerTs time.Time) (ts time.Time, tool, display string) {
	ts = ledgerTs
	if existingFound {
		tool = existing.LastActivityTool
		display = existing.LastActivityDisplay
		if existing.LastActivityTs != nil && existing.LastActivityTs.After(ts) {
			ts = *existing.LastActivityTs
		}
	}
	return ts, tool, display
}

// chooseToolCountsScoped decides the tool counts and their scope for one row:
// an agent whose own transcript is tailed here gets its exact per-session counts
// (scope "agent"), independent of every other agent and session; otherwise the
// Prometheus host+agent_name aggregate (scope "host") when fresh, else the
// existing row's counts and scope. The scope written is always explicit
// ("agent" or "host", never ""): a row not rewritten by the v83 backfill
// (counts carried with scope "") was Prometheus-derived, so it reads as "host".
func chooseToolCountsScoped(existing gauge.GaugeRow, existingFound bool, fresh map[string]int64, hasFresh bool, local map[string]int64, hasLocal bool) (countsJSON *string, total int64, scope string) {
	if hasLocal {
		countsJSON, total = chooseToolCounts(existing, existingFound, local, true)
		if countsJSON != nil && local != nil {
			return countsJSON, total, gauge.ToolCountsScopeAgent
		}
	}
	if hasFresh {
		countsJSON, total = chooseToolCounts(existing, existingFound, fresh, true)
		return countsJSON, total, gauge.ToolCountsScopeHost
	}
	countsJSON, total = chooseToolCounts(existing, existingFound, nil, false)
	// Never write an empty scope: no local transcript means the counts (if
	// any) are the host-wide fallback.
	scope = gauge.ToolCountsScopeHost
	if existingFound && countsJSON != nil && existing.ToolCountsScope == gauge.ToolCountsScopeAgent {
		scope = gauge.ToolCountsScopeAgent
	}
	return countsJSON, total, scope
}

// chooseToolCounts decides tool_call_counts_json/tool_calls_total for one
// collectTick agent, mirroring chooseContextWindow's "prefer fresh, else
// preserve" shape. A pure function — no DB/HTTP access — so it's
// unit-testable without mocking Prometheus or token_ledger.
//
// hasFresh must be false whenever Prometheus is unreachable for this tick,
// or this agent had no entries in an otherwise-successful query — both
// cases fall back to the existing row's values rather than zeroing them
// out, since teamster_tool_calls_total is a monotonic counter and a
// missing sample almost never means "reset to zero."
func chooseToolCounts(existing gauge.GaugeRow, existingFound bool, freshCounts map[string]int64, hasFresh bool) (countsJSON *string, total int64) {
	if hasFresh {
		data, err := json.Marshal(freshCounts)
		if err == nil {
			s := string(data)
			var sum int64
			for _, v := range freshCounts {
				sum += v
			}
			return &s, sum
		}
	}
	if existingFound {
		return existing.ToolCallCountsJSON, existing.ToolCallsTotal
	}
	return nil, 0
}

// toDriverDSN converts a mysql://user:pass@host:port/db URL to a
// go-sql-driver/mysql DSN string. Same logic as internal/store/mysql.convertDSN
// but callable from cmd/ without importing the unexported function.
func toDriverDSN(raw string) (string, error) {
	if !strings.HasPrefix(raw, "mysql://") {
		return "", fmt.Errorf("DSN must start with mysql://")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse DSN: %w", err)
	}
	cfg := mysqldriver.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = u.Host
	if u.User != nil {
		cfg.User = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			cfg.Passwd = pw
		}
	}
	cfg.DBName = strings.TrimPrefix(u.Path, "/")
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	for k, vs := range u.Query() {
		if len(vs) > 0 {
			cfg.Params[k] = vs[0]
		}
	}
	return cfg.FormatDSN(), nil
}
