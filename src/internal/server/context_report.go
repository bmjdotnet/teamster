package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	healthbd "github.com/bmjdotnet/teamster/internal/agenthealth/breakdown"
	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/agenthealth/pane"
	"github.com/bmjdotnet/teamster/internal/agenthealth/sanitize"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/transcript"
)

// longContextThreshold is the boundary above which a statusLine-reported
// context_window_size counts as an extended-context window. 200000 is the
// documented Claude Code default; anything larger means the 1M (or other
// extended) variant is active for this session's account/plan.
const longContextThreshold = 200_000

// contextReportRequest is the wire shape POSTed to /context. Two reporters
// send it: the plugin's mod (source "mod", per-agent reports keyed by
// agent_id plus the lead's breakdown) and skel/lib/scripts/teamster-statusline.py,
// which normalizes the main statusLine's flat context_window fields (and,
// below the mod floor only, the deprecated subagentStatusLine's per-task
// fields) into this same shape, so this handler never needs to know which
// Claude Code feature produced the data.
type contextReportRequest struct {
	SessionID         string  `json:"session_id"`
	AgentName         string  `json:"agent_name"`
	Host              string  `json:"host"`
	ContextWindowSize int64   `json:"context_window_size"`
	UsedPercentage    float64 `json:"used_percentage"`
	TotalInputTokens  int64   `json:"total_input_tokens"`
	// SessionCostUSD is decoded but intentionally unused: statusLine's own
	// cost figure double-counts every teammate's spend on top of the
	// lead's, so health-collector's per-agent token_ledger sum is the sole
	// source of row.SessionCostUSD now (see handleContextReport's doc
	// comment). Kept in the struct only so the script's payload still
	// decodes cleanly; not worth a breaking wire-shape change just to
	// drop an ignored field.
	SessionCostUSD float64 `json:"session_cost_usd"`
	// Model is only ever present on a per-agent report (the mod, or the
	// fallback subagentStatusLine) — the authoritative model Claude Code
	// itself resolved for that agent, which
	// replaces token_ledger's buggier per-teammate model attribution. Empty
	// on a main-statusLine report, in which case row.Model is left untouched
	// (health-collector owns it from token_ledger for the lead).
	Model string `json:"model"`
	// StatuslineJSON is a pre-encoded JSON object string (built by the
	// script) holding whatever statusLine fields don't warrant their own
	// column — cache_read/creation_input_tokens + output_tokens (main) or
	// status (subagent). Rendered by dashboards when present, same as
	// composition_json/tool_call_counts_json.
	StatuslineJSON string `json:"statusline_json"`
	// Runtime and ContextSource are set only by non-Claude reporters (the
	// Codex context subscriber). Absent on a Claude statusline post, which
	// then means runtime "claude_code" / source "statusline".
	Runtime       string `json:"runtime"`
	ContextSource string `json:"context_source"`
	// AgentID is Claude Code's per-instance agent id (AgentInfo.id, equal to
	// the hook payload's agent_id). When present the report is keyed by the
	// roster's name for (session_id, agent_id); if the roster has no match the
	// report is skipped, never keyed by the posted AgentName.
	AgentID string `json:"agent_id"`
	// Source is "mod" for a report posted by the plugin's mod, "transcript" for
	// one derived from the agent's own transcript by a remote reporter (its
	// breakdown must then carry source "transcript" or is dropped, totals
	// kept); empty is a legacy statusline report. "mod" and "transcript" are
	// rejected together with runtime codex.
	Source string `json:"source"`
	// ContextBreakdown is a JSON object stored verbatim in
	// context_breakdown_json. Category names are not validated: unknown ones
	// are preserved.
	ContextBreakdown json.RawMessage `json:"context_breakdown"`
}

// maxContextBreakdownBytes caps a stored breakdown object.
const maxContextBreakdownBytes = 8 << 10

const contextSourceModWire = "mod"

// contextSourceTranscriptWire is the wire Source of a report derived from an
// agent's own transcript by a store-less reporter (the remote token-scraper
// port). It stores context_source "scraper" and its breakdown, if any, must
// itself carry source "transcript" (the envelope the health-collector writes
// for hub-local agents). Like "mod" it is a Claude Code only source.
const contextSourceTranscriptWire = "transcript"

// handleContextReport accepts POST /context: an authoritative, Claude-Code-
// resolved context-window snapshot forwarded by the statusLine script. It is
// a partial update — only the context-window fields (context_window_tokens,
// context_tokens_used, context_tokens_free, context_fill_pct,
// long_context_active, context_source) and statusline_json are
// unconditionally touched; model is touched only when the request carries
// one (subagentStatusLine and mod reports only). Everything else (tokens_in/out_total,
// session_cost_usd, pressure_level, ...) belongs to health-collector and is not
// written here: the store write is column-scoped (gauge.ColumnScopedWriter), so
// a statusLine tick cannot clobber the collector's columns, nor the collector's
// stale read-modify-write this report. session_cost_usd in particular is now health-collector's alone:
// it computes each agent's own cost from token_ledger's component columns
// (never total_input), which is what fixed the lead's statusLine-reported
// session_cost_usd double-counting every teammate's spend on top of its
// own — a per-agent ledger sum has no such double-count, statusLine's own
// cost field is unused here.
func (s *Server) handleContextReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.gaugeStore == nil {
		http.Error(w, `{"error":"gauge store unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}

	var req contextReportRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if req.SessionID == "" || req.Host == "" {
		http.Error(w, "session_id and host are required", http.StatusBadRequest)
		return
	}
	// Free-form text lands in the gauge row and is read by feed, the web
	// dashboard and Grafana, not only ctop: strip terminal control characters
	// once, here (model, agent name, statusline values; the breakdown below).
	req.Model = sanitize.Text(req.Model)
	req.AgentName = sanitize.Text(req.AgentName)
	if req.StatuslineJSON != "" {
		// JSON when it is JSON; otherwise the opaque text is cleaned as text. It
		// is never stored raw.
		if cleaned, ok := sanitize.JSON(req.StatuslineJSON); ok {
			req.StatuslineJSON = cleaned
		} else {
			req.StatuslineJSON = sanitize.Text(req.StatuslineJSON)
		}
	}

	switch req.Runtime {
	case "", store.RateRuntimeClaudeCode, store.RateRuntimeCodex:
	default:
		http.Error(w, "unknown runtime", http.StatusBadRequest)
		return
	}
	switch req.ContextSource {
	case "", gauge.ContextSourceStatusline, gauge.ContextSourceCodexAppserver:
	default:
		http.Error(w, "unknown context_source", http.StatusBadRequest)
		return
	}
	switch req.Source {
	case "", contextSourceModWire, contextSourceTranscriptWire:
	default:
		http.Error(w, "unknown source", http.StatusBadRequest)
		return
	}
	if req.Source != "" && req.ContextSource != "" {
		http.Error(w, "source and context_source are mutually exclusive", http.StatusBadRequest)
		return
	}
	if req.Source != "" && req.Runtime == store.RateRuntimeCodex {
		http.Error(w, "source "+req.Source+" is not valid for runtime codex", http.StatusBadRequest)
		return
	}
	// An unusable breakdown must not discard the report's totals: the
	// breakdown is dropped, the totals are stored, and the response says so.
	breakdown, breakdownDropped := "", ""
	if b := bytes.TrimSpace(req.ContextBreakdown); len(b) > 0 && string(b) != "null" {
		switch {
		case len(b) > maxContextBreakdownBytes:
			breakdownDropped = "dropped_too_large"
		case b[0] != '{' || !json.Valid(b):
			breakdownDropped = "dropped_invalid"
		case req.Source == contextSourceTranscriptWire && !breakdownSourceIs(b, contextSourceTranscriptWire):
			breakdownDropped = "dropped_source_mismatch"
		default:
			// Cleaning can only fail or overflow for a hostile payload (re-encoding
			// can grow the text): the breakdown is then dropped, never stored raw.
			cleaned, ok := sanitize.JSON(string(b))
			switch {
			case !ok:
				breakdownDropped = "dropped_invalid"
			case len(cleaned) > maxContextBreakdownBytes:
				breakdownDropped = "dropped_too_large"
			default:
				breakdown = cleaned
			}
		}
		if breakdownDropped != "" {
			logBreakdownDropped(breakdownDropped, req.SessionID, len(b))
		}
	}
	isCodex := req.Runtime == store.RateRuntimeCodex
	if isCodex != (req.ContextSource == gauge.ContextSourceCodexAppserver) {
		http.Error(w, "runtime codex and context_source codex_appserver must be set together", http.StatusBadRequest)
		return
	}
	// Window sanity and percentage clamping apply only to codex reports; the
	// Claude statusline path is unchanged.
	if isCodex {
		if req.ContextWindowSize <= 0 {
			http.Error(w, "invalid context window", http.StatusBadRequest)
			return
		}
		if req.UsedPercentage < 0 {
			req.UsedPercentage = 0
		} else if req.UsedPercentage > 100 {
			req.UsedPercentage = 100
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), contextReportDeadline)
	defer cancel()
	if req.AgentID != "" {
		// agent_id-first identity: a report that names its agent_id is keyed by
		// the roster's name for it or not stored at all. Falling back to the
		// posted name would write onto another instance's (session, name) row;
		// the posted name never carries the "-2" suffix a second same-name
		// instance gets. The mod retries a skipped report on its next tick.
		var name string
		var err error
		if s.obsStore != nil {
			name, err = s.obsStore.ResolveByAgentID(ctx, req.SessionID, req.AgentID)
		}
		if s.obsStore == nil || err != nil || name == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"status":"skipped","reason":"agent not resolved"}`)) //nolint:errcheck
			return
		}
		req.AgentName = name
	}
	paneAttributed := false
	if req.AgentID == "" && req.AgentName == "" {
		// A pane-backend teammate is its own top-level session whose main
		// statusLine (and the mod's lead report) post a lead-shaped report
		// (agent_name "", no agent_id) under that session. It belongs to the
		// teammate's own row, not to a phantom (session,"") lead row (N4).
		if name, ok := s.paneTeammateForSession(ctx, req.SessionID); ok {
			req.AgentName = name
			paneAttributed = true
			s.removePhantomLead(ctx, shortHostname(req.Host), req.SessionID)
		}
	}
	key := gauge.GaugeKey{Host: shortHostname(req.Host), SessionID: req.SessionID, AgentName: req.AgentName}
	// An engine breakdown is the mod's measurement of a session's top-level
	// agent: the lead, or a pane teammate (its own top-level session, measured by
	// its own mod; the N4 re-attribution above). For any other row (an
	// agent_id-resolved agent, an explicitly named one) it can only be forged or
	// misrouted, and the collector never replaces an engine breakdown on a
	// lead-like row, so it would stick: drop it, keep the totals.
	if breakdown != "" && key.AgentName != "" && !paneAttributed && healthbd.Source(breakdown) == healthbd.EngineSource {
		breakdown, breakdownDropped = "", "dropped_engine_not_lead"
		logBreakdownDropped(breakdownDropped, req.SessionID, len(req.ContextBreakdown))
	}

	contextUsed := req.TotalInputTokens
	free := req.ContextWindowSize - contextUsed
	if free < 0 {
		free = 0
	}
	now := time.Now().UTC()
	// Only the report-owned columns are built here: the write below is
	// column-scoped (gauge.ColumnScopedWriter), so nothing the collector owns
	// is read, carried or rewritten, and a collector write landing meanwhile
	// cannot be reverted by this one (review N3).
	row := gauge.GaugeRow{
		Host:                 req.Host,
		SessionID:            req.SessionID,
		AgentName:            req.AgentName,
		Runtime:              req.Runtime,
		Model:                req.Model,
		ContextWindowTokens:  req.ContextWindowSize,
		ContextTokensUsed:    contextUsed,
		ContextTokensFree:    free,
		ContextFillPct:       req.UsedPercentage / 100.0,
		LongContextActive:    !isCodex && req.ContextWindowSize > longContextThreshold,
		ContextSource:        gauge.ContextSourceStatusline,
		ContextBreakdownJSON: breakdown,
		ContextReportedAt:    &now,
		CollectorStatus:      "fresh",
		UpdatedAt:            now,
	}
	switch req.Source {
	case contextSourceModWire:
		row.ContextSource = gauge.ContextSourceMod
	case contextSourceTranscriptWire:
		row.ContextSource = gauge.ContextSourceScraper
	}
	if req.ContextSource != "" {
		row.ContextSource = req.ContextSource
	}
	if req.StatuslineJSON != "" {
		blob := req.StatuslineJSON
		row.StatuslineJSON = &blob
	}

	if rid := s.linkRosterID(ctx, key.SessionID, key.AgentName); rid != "" {
		row.RosterID = &rid
	}

	var werr error
	if req.Source == contextSourceTranscriptWire {
		werr = s.writeTranscriptReport(ctx, key, row)
	} else {
		werr = s.writeEngineAwareReport(ctx, key, row)
	}
	if errors.Is(werr, errReportConflict) {
		http.Error(w, `{"error":"report conflict, retry"}`, http.StatusConflict)
		return
	}
	if werr != nil {
		http.Error(w, `{"error":"gauge upsert failed"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if breakdownDropped != "" {
		w.Write([]byte(`{"status":"ok","breakdown":"` + breakdownDropped + `"}`)) //nolint:errcheck
		return
	}
	w.Write([]byte(`{"status":"ok"}`)) //nolint:errcheck
}

// contextReportDeadline bounds the store calls of one /context request. hookd's
// http.Server has no WriteTimeout (the held /subscribe forbids it), so without
// this a stalled store would hang the reporter's POST indefinitely.
var contextReportDeadline = 5 * time.Second

var breakdownWarned sync.Map

// logBreakdownDropped warns once per reason per process; repeats are Debug so a
// reporter that keeps sending an oversized breakdown cannot flood the log.
func logBreakdownDropped(reason, sessionID string, size int) {
	if _, seen := breakdownWarned.LoadOrStore(reason, struct{}{}); !seen {
		slog.Warn("context report: breakdown dropped, totals stored", "reason", reason, "session", sessionID, "bytes", size, "max_bytes", maxContextBreakdownBytes)
		return
	}
	slog.Debug("context report: breakdown dropped, totals stored", "reason", reason, "session", sessionID, "bytes", size)
}

// rosterLinkTTL bounds how long a resolved roster_id is trusted without asking
// the store again; upsertRoster also drops the entry whenever the server
// (re)registers that agent, so a roster row that was swept and recreated is
// never stamped with its dead predecessor's id.
const rosterLinkTTL = 10 * time.Minute

type cachedRosterID struct {
	rid string
	at  time.Time
}

func rosterLinkKey(sessionID, agentName string) string { return sessionID + "|" + agentName }

// linkRosterID resolves the roster_id for a (session, agent) so the report can
// stamp it onto a gauge row that has none. The collector links rows too, but
// only once a token_ledger row exists; resolving here lets a new session's
// detail view work from its first report. Only a hit is cached (a miss is
// retried by the next report, one indexed lookup). Best effort: "" on no store,
// no roster row yet, or a lookup error; the collector links the row later.
func (s *Server) linkRosterID(ctx context.Context, sessionID, agentName string) string {
	if s.obsStore == nil {
		return ""
	}
	k := rosterLinkKey(sessionID, agentName)
	if v, ok := s.gaugeRosterIDs.Load(k); ok {
		if c := v.(cachedRosterID); time.Since(c.at) < rosterLinkTTL {
			return c.rid
		}
		s.gaugeRosterIDs.Delete(k)
	}
	rid, err := s.obsStore.ResolveRosterID(ctx, sessionID, agentName)
	if err != nil || rid == "" {
		return ""
	}
	s.gaugeRosterIDs.Store(k, cachedRosterID{rid: rid, at: time.Now()})
	return rid
}

// writeContextReport stores a report row column-scoped when the gauge store
// supports it. The fallback (stores without gauge.ColumnScopedWriter, i.e.
// in-memory fakes) is the old read-modify-write.
func (s *Server) writeContextReport(ctx context.Context, key gauge.GaugeKey, report gauge.GaugeRow) error {
	if cw, ok := s.gaugeStore.(gauge.ColumnScopedWriter); ok {
		return cw.UpsertContextReport(ctx, report)
	}
	row, found, err := s.gaugeStore.Get(ctx, key)
	if err != nil {
		return err
	}
	if !found {
		row = gauge.GaugeRow{Host: report.Host, SessionID: report.SessionID, AgentName: report.AgentName, Runtime: report.Runtime}
		if row.Runtime == "" {
			row.Runtime = store.RateRuntimeClaudeCode
		}
	} else if report.Runtime != "" {
		row.Runtime = report.Runtime
	}
	if row.RosterID == nil && report.RosterID != nil {
		row.RosterID = report.RosterID
	}
	row.ContextWindowTokens = report.ContextWindowTokens
	row.ContextTokensUsed = report.ContextTokensUsed
	row.ContextTokensFree = report.ContextTokensFree
	row.ContextFillPct = report.ContextFillPct
	row.LongContextActive = report.LongContextActive
	row.ContextSource = report.ContextSource
	if report.ContextBreakdownJSON != "" {
		row.ContextBreakdownJSON = report.ContextBreakdownJSON
	}
	row.ContextReportedAt = report.ContextReportedAt
	if report.Model != "" {
		row.Model = report.Model
	}
	if report.StatuslineJSON != nil {
		row.StatuslineJSON = report.StatuslineJSON
	}
	row.CollectorStatus = report.CollectorStatus
	row.UpdatedAt = report.UpdatedAt
	return s.gaugeStore.Upsert(ctx, row)
}

// breakdownSourceIs reports whether the breakdown object's own "source" is want.
func breakdownSourceIs(b []byte, want string) bool {
	var probe struct {
		Source string `json:"source"`
	}
	return json.Unmarshal(b, &probe) == nil && probe.Source == want
}

// errReportConflict is a transcript report that lost the compare-and-set twice.
var errReportConflict = errors.New("context report conflict")

// writeTranscriptReport stores a source:"transcript" report under CONTRACT §3b:
// it never overwrites a fresh mod/statusline report's totals, never replaces an
// engine breakdown (it attaches message children to it instead), and replaces
// an absent or transcript breakdown. It reads the stored row and writes with a
// compare-and-set on context_reported_at and the stored breakdown, retrying
// once, so a mod post landing in between is never reverted. Stores without
// gauge.ConditionalReportWriter (in-memory fakes) get the plain write.
func (s *Server) writeTranscriptReport(ctx context.Context, key gauge.GaugeKey, report gauge.GaugeRow) error {
	cw, ok := s.gaugeStore.(gauge.ConditionalReportWriter)
	if !ok {
		stored, found, err := s.gaugeStore.Get(ctx, key)
		if err != nil {
			return err
		}
		lead, haveLead := s.leadRowFor(ctx, key)
		return s.writeContextReport(ctx, key, mergeTranscriptReport(report, stored, found, lead, haveLead, func() bool { return s.engineCapable(ctx, key) }))
	}
	for attempt := 0; attempt < 2; attempt++ {
		stored, found, err := s.gaugeStore.Get(ctx, key)
		if err != nil {
			return err
		}
		lead, haveLead := s.leadRowFor(ctx, key)
		applied, err := cw.UpsertContextReportIf(ctx, mergeTranscriptReport(report, stored, found, lead, haveLead, func() bool { return s.engineCapable(ctx, key) }), found, stored.ContextReportedAt, stored.ContextBreakdownJSON)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errReportConflict
}

// resolveReportWindow decides the context window a transcript post is stored
// with. The window is a property of the agent's session, which a scraper that
// only knows the static model table (200k unless the model says [1m]) must not
// shrink: the stored row's window if it came from a reported source and is
// positive (any age), else the same session's lead row's reported window (a
// subagent inherits its session's), else the posted value.
func resolveReportWindow(posted int64, stored gauge.GaugeRow, found bool, lead gauge.GaugeRow, haveLead bool) int64 {
	if found && gauge.IsReportedSource(stored.ContextSource) && stored.ContextWindowTokens > 0 {
		return stored.ContextWindowTokens
	}
	if haveLead && gauge.IsReportedSource(lead.ContextSource) && lead.ContextWindowTokens > 0 {
		return lead.ContextWindowTokens
	}
	return posted
}

// engineCapable reports whether the row can legitimately hold an engine
// breakdown: the lead's (agent_name ""), or a pane-backend teammate's, decided by
// the roster's stored backend, never by name.
func (s *Server) engineCapable(ctx context.Context, key gauge.GaugeKey) bool {
	if key.AgentName == "" {
		return true
	}
	if s.obsStore == nil {
		return false
	}
	entries, err := s.obsStore.ListRosterEntries(ctx, store.RosterFilter{SessionID: key.SessionID})
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.AgentName == key.AgentName {
			return e.Backend == store.BackendPane
		}
	}
	return false
}

// mergeTranscriptReport applies CONTRACT §3b precedence to a posted transcript
// report against the stored row (and the session's lead row, for the window;
// engineCapable is called, a roster query, only when the stored breakdown is an
// engine one),
// returning the report columns to write (empty Runtime/Model/ContextBreakdownJSON
// and nil StatuslineJSON keep stored values).
func mergeTranscriptReport(report, stored gauge.GaugeRow, found bool, lead gauge.GaugeRow, haveLead bool, engineCapable func() bool) gauge.GaugeRow {
	row := report
	if found && (stored.ContextSource == gauge.ContextSourceMod || stored.ContextSource == gauge.ContextSourceStatusline) &&
		gauge.FreshReport(stored, true, report.UpdatedAt) {
		row.ContextWindowTokens = stored.ContextWindowTokens
		row.ContextTokensUsed = stored.ContextTokensUsed
		row.ContextTokensFree = stored.ContextTokensFree
		row.ContextFillPct = stored.ContextFillPct
		row.LongContextActive = stored.LongContextActive
		row.ContextSource = stored.ContextSource
		row.ContextReportedAt = stored.ContextReportedAt
		row.Model = ""
		row.StatuslineJSON = nil
	} else if w := resolveReportWindow(report.ContextWindowTokens, stored, found, lead, haveLead); w > 0 {
		row.ContextWindowTokens = w
		row.ContextTokensFree = max(w-row.ContextTokensUsed, 0)
		row.ContextFillPct = float64(row.ContextTokensUsed) / float64(w)
		row.LongContextActive = w > longContextThreshold
	}
	posted := report.ContextBreakdownJSON
	row.ContextBreakdownJSON = ""
	replaceWithPosted := func() {
		row.ContextBreakdownJSON = posted
		// The stored envelope must agree with the row's window and free.
		if posted != "" && row.ContextWindowTokens > 0 && envelopeWindow(posted) != int(row.ContextWindowTokens) {
			if aligned, ok := healthbd.WithWindow(posted, int(row.ContextWindowTokens)); ok {
				row.ContextBreakdownJSON = aligned
			}
		}
	}
	switch healthbd.Source(stored.ContextBreakdownJSON) {
	case "", transcript.EnvelopeSource:
		replaceWithPosted()
	case healthbd.EngineSource:
		if engineCapable() {
			row.ContextBreakdownJSON = attachPostedChildren(stored.ContextBreakdownJSON, posted)
		} else {
			// An engine breakdown on a row that can never legitimately hold one
			// (not the lead, not a pane teammate) was forged or misrouted before
			// hookd refused it: the posted envelope replaces it.
			replaceWithPosted()
		}
	}
	return row
}

// leadRowFor reads the (session,"") lead row for a non-lead key, for window
// inheritance. Zero/false for the lead itself or when unavailable.
func (s *Server) leadRowFor(ctx context.Context, key gauge.GaugeKey) (gauge.GaugeRow, bool) {
	if key.AgentName == "" {
		return gauge.GaugeRow{}, false
	}
	row, ok, err := s.gaugeStore.Get(ctx, gauge.GaugeKey{Host: key.Host, SessionID: key.SessionID})
	if err != nil || !ok {
		return gauge.GaugeRow{}, false
	}
	return row, true
}

// attachPostedChildren adds message children computed from a posted transcript
// envelope to a stored engine breakdown; "" (keep the stored one) when nothing
// can be attached.
func attachPostedChildren(engineJSON, postedEnvelope string) string {
	if postedEnvelope == "" {
		return ""
	}
	ev, ok := healthbd.ParseEngine(engineJSON)
	if !ok {
		return ""
	}
	env, err := transcript.ParseEnvelope([]byte(postedEnvelope))
	if err != nil {
		return ""
	}
	split := transcript.MessagesSplitFromEnvelope(env, ev.MessagesTokens)
	if len(split) == 0 {
		return ""
	}
	kids := make([]healthbd.Child, len(split))
	for i, c := range split {
		kids[i] = healthbd.Child{Name: c.Name, Tokens: c.Tokens, Kind: c.Kind}
	}
	out, ok := healthbd.SetMessageChildren(engineJSON, kids, env.MeasuredAt)
	if !ok {
		return ""
	}
	return out
}

const (
	paneLookupHitTTL  = 60 * time.Second
	paneLookupMissTTL = 2 * time.Second // short: a pane teammate's roster row appears seconds after its session starts
	paneLookupMax     = 512
)

type paneLookupEntry struct {
	name    string
	ok      bool
	expires time.Time
}

// paneLookupCache is a small per-Server TTL cache of session -> pane teammate,
// bounded by paneLookupMax (expired entries are swept on insert; if still full
// it is emptied, since every entry is cheap to recompute).
type paneLookupCache struct {
	mu      sync.Mutex
	m       map[string]paneLookupEntry
	cleaned map[string]struct{} // sessions whose phantom lead row was already removed
}

// firstCleanup reports true the first time it is called for a session (bounded
// like the lookup map: emptied when full, costing at most one repeated DELETE).
func (c *paneLookupCache) firstCleanup(session string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cleaned == nil || len(c.cleaned) >= paneLookupMax {
		c.cleaned = make(map[string]struct{})
	}
	if _, done := c.cleaned[session]; done {
		return false
	}
	c.cleaned[session] = struct{}{}
	return true
}

func (c *paneLookupCache) forgetCleanup(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.cleaned, session)
}

func (c *paneLookupCache) get(session string, now time.Time) (paneLookupEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[session]
	if !ok || now.After(e.expires) {
		return paneLookupEntry{}, false
	}
	return e, true
}

func (c *paneLookupCache) invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

func (c *paneLookupCache) put(session, name string, ok bool, now time.Time) {
	ttl := paneLookupMissTTL
	if ok {
		ttl = paneLookupHitTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]paneLookupEntry)
	}
	if len(c.m) >= paneLookupMax {
		for k, e := range c.m {
			if now.After(e.expires) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= paneLookupMax {
			c.m = make(map[string]paneLookupEntry)
		}
	}
	c.m[session] = paneLookupEntry{name: name, ok: ok, expires: now.Add(ttl)}
}

// removePhantomLead self-heals the lead-shaped (session,"") row a pane
// teammate's first report created before its roster registration: once per
// session per process, deleted only if it has no roster_id (every real row gets
// one from the collector). Safe for real leads because this is only reached for
// a session whose roster has no agent_name "" row and a single pane row.
func (s *Server) removePhantomLead(ctx context.Context, host, sessionID string) {
	cl, ok := s.gaugeStore.(gauge.PhantomLeadCleaner)
	if !ok || !s.paneCache.firstCleanup(sessionID) {
		return
	}
	if removed, err := cl.DeletePhantomLead(ctx, host, sessionID); err != nil {
		s.paneCache.forgetCleanup(sessionID) // retry on the next report
		slog.Warn("context report: remove phantom lead row", "session", sessionID, "error", err)
	} else if removed {
		slog.Info("context report: removed phantom lead-shaped row of a pane teammate session", "session", sessionID)
	}
}

// paneTeammateForSession returns the roster name of the pane teammate that owns
// sessionID, using only the roster's stored identity (never a guess): the
// session must have no lead row (agent_name "") and exactly one row with stored
// backend "pane"; other rows (subagents the pane teammate spawned) are ignored.
// No roster entry yet, a lead row, several pane rows or none keep today's
// behaviour (the report lands on (session,"")). A miss is cached only briefly
// so a report that raced the roster registration is re-attributed within
// seconds; every lead statusLine refresh passes here, hence the cache at all.
func (s *Server) paneTeammateForSession(ctx context.Context, sessionID string) (string, bool) {
	if sessionID == "" || s.obsStore == nil {
		return "", false
	}
	now := time.Now()
	if e, ok := s.paneCache.get(sessionID, now); ok {
		return e.name, e.ok
	}
	name, ok := s.queryPaneTeammate(ctx, sessionID)
	s.paneCache.put(sessionID, name, ok, now)
	return name, ok
}

func (s *Server) queryPaneTeammate(ctx context.Context, sessionID string) (string, bool) {
	entries, err := s.obsStore.ListRosterEntries(ctx, store.RosterFilter{SessionID: sessionID})
	if err != nil {
		return "", false
	}
	return pane.TeammateName(entries)
}

// writeEngineAwareReport is writeContextReport, except that a mod report whose
// breakdown is an engine envelope keeps the stored message children alive: each
// engine post replaces the whole breakdown and would otherwise drop the
// transcript children until the next collector tick or scraper post. The
// stored children are carried onto the new envelope's messages row, rescaled to
// its tokens, with their ORIGINAL children_measured_at (they remain that
// estimate), only while younger than healthbd.ChildrenCarryMaxAge. The write is
// a single compare-and-set on the stored breakdown (read, carry, write if the
// breakdown is still what was read; retry once); two conflicts fall back to the
// plain write, losing the children for one cycle rather than the report.
func (s *Server) writeEngineAwareReport(ctx context.Context, key gauge.GaugeKey, row gauge.GaugeRow) error {
	if healthbd.Source(row.ContextBreakdownJSON) != healthbd.EngineSource {
		return s.writeContextReport(ctx, key, row)
	}
	cw, ok := s.gaugeStore.(gauge.ConditionalReportWriter)
	attempts := 2
	if !ok {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		stored, found, err := s.gaugeStore.Get(ctx, key)
		if err != nil {
			return err
		}
		r := row
		r.ContextBreakdownJSON = carryChildren(stored.ContextBreakdownJSON, row.ContextBreakdownJSON, time.Now())
		if !ok {
			return s.writeContextReport(ctx, key, r)
		}
		applied, err := cw.UpsertContextReportIfBreakdown(ctx, r, found, stored.ContextBreakdownJSON)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return s.writeContextReport(ctx, key, row)
}

// carryChildren returns the new engine envelope with the stored envelope's
// fresh transcript children rescaled onto its messages row; newEngine unchanged
// when there is nothing fresh to carry or no messages row to carry it to.
func carryChildren(storedJSON, newEngine string, now time.Time) string {
	kids, measuredAt, at, ok := healthbd.MessageChildren(storedJSON)
	if !ok || now.Sub(at) > healthbd.ChildrenCarryMaxAge || at.After(now.Add(time.Minute)) {
		return newEngine
	}
	ev, ok := healthbd.ParseEngine(newEngine)
	if !ok {
		return newEngine
	}
	scaled := healthbd.Rescale(kids, ev.MessagesTokens)
	if len(scaled) == 0 {
		return newEngine
	}
	if out, ok := healthbd.SetMessageChildren(newEngine, scaled, measuredAt); ok {
		return out
	}
	return newEngine
}

// envelopeWindow is a breakdown envelope's own "window" (0 when absent).
func envelopeWindow(raw string) int {
	var probe struct {
		Window int `json:"window"`
	}
	_ = json.Unmarshal([]byte(raw), &probe)
	return probe.Window
}
