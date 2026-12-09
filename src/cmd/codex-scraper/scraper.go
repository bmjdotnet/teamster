package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/pricing"
	"github.com/bmjdotnet/teamster/internal/store"
)

// sessionUpserter is the narrow slice of store.SessionStore the tailer needs.
// Defined locally (rather than depending on the full store.SessionStore
// interface, which has a dozen other WMS-pointer methods irrelevant here) so
// tests can fake it with a single method.
// store.Session has no relationship/agent_id fields, so those travel in
// sessionIdentity (consumed by the live HTTP path, httpSessionUpserter).
type sessionUpserter interface {
	UpsertSession(ctx context.Context, s store.Session, ident sessionIdentity) error
}

// sessionIdentity carries the subagent registration fields of POST /session.
// The zero value (root thread) omits both on the wire.
type sessionIdentity struct {
	Relationship string // "subagent" for a subagent thread, else ""
	AgentID      string // the thread's own id, subagent threads only
}

// cursorEntry tracks read progress and cached session identity for one
// rollout JSONL file. Persisted so a scraper restart (or a file relocated by
// `codex archive`/`unarchive`, which moves the file to a new path without
// changing its content) never loses track of what's already been ledgered.
//
// SessionID vs ThreadID (subagent fix, 2026-07-07): Codex's thread_spawn
// subagents write their OWN rollout file whose session_meta.session_id is the
// PARENT thread's id (session_meta.id is the file's own thread id). SessionID
// here is the parent-resolved id (session_meta.session_id, falling back to
// session_meta.id on 0.137.0 files that lack session_id entirely) — it is
// what ledger rows and the sessions-table upsert use, so subagent spend books
// under the SAME session as the parent's own focus intervals and rollup's
// temporal_join can bridge them. ThreadID is always the file's own id,
// regardless of parent/subagent — used ONLY for message_id derivation so a
// parent file's seq 1..N and a subagent file's seq 1..M can never collide
// onto the same codex:<id>:<seq> key (which SessionID-keying would cause,
// since multiple subagent files can share one SessionID).
//
// THIS IS THE SINGLE POINT OF SESSION-IDENTITY RESOLUTION for codex
// subagents — lead ruling (2026-07-07, evidence: chunk-test2 row-level join
// diagnosis, research/evidence-round3/chunk-test2/data/11-rowlevel-join-diagnosis.txt).
// Do NOT also add a child→parent mapping in internal/rollup: once a thread's
// rows are booked under the parent's session_id here, rollup's existing
// temporal_join + temporal_join_lead_session_fallback machinery attributes
// them like any other parent-session message with no further change needed
// (confirmed: subagent message timestamps fall entirely within the parent's
// own focus-interval windows). A second resolution layer in rollup would
// double up on this one and risk double-attribution — this scraper-time
// resolution is the only place child→parent mapping may happen.
//
// SeenUsageRecord is set the first time a token_usage_record envelope
// (Codex 0.159.x+) is ledgered from this file, after which the legacy
// event_msg:token_count that Codex still emits right behind every record is
// skipped — both carry the same per-response usage, so ledgering both would
// double-count. It is persisted (unlike dirty) because this binary is a
// oneshot timer: a poll boundary can fall between a record and its paired
// token_count, and a transient flag would be lost across that restart and let
// the token_count through as a duplicate row. Files from older Codex versions
// never set it and keep ledgering from token_count.
//
// Seq is the number of usage events (token_usage_record, or token_count on
// files without records) already ledgered from this file.
// Codex's usage events carry no content-derived unique id (unlike
// Claude's message.id+requestId), so the tailer manufactures one from
// (ThreadID, Seq) — stable because rollout files are strictly append-only:
// re-scanning the same bytes from offset 0 (e.g. after an archive-triggered
// path change loses the cursor) reproduces the identical sequence, so the
// derived message_id matches what's already in token_ledger and the DB's
// uq_message-keyed upsert makes the re-insert a harmless no-op.
type cursorEntry struct {
	Offset     int64  `json:"offset"`
	Seq        int64  `json:"seq"`
	SessionID  string `json:"session_id"`
	ThreadID   string `json:"thread_id"`
	AgentName  string `json:"agent_name"`         // subagentName() ("@"+nickname||role||id[-8:], whitespace -> "-") for a subagent thread, else ""
	Subagent   bool   `json:"subagent,omitempty"` // parent_thread_id set or thread_source=="subagent"
	Cwd        string `json:"cwd"`
	Originator string `json:"originator"`
	CliVersion string `json:"cli_version"`
	Model      string `json:"model"` // last-known model, updated per turn_context

	SeenUsageRecord bool `json:"seen_usage_record,omitempty"`

	// Guardian marks a Codex 0.174.0 auto-review thread (thread_source ==
	// "guardian_review"): its own rollout file, no session of its own. Its
	// rows are booked under the parent thread's agent_name and model,
	// resolved per row from the parent's cursor (guardianBooking), never
	// from this file (whose every model field is the codex-auto-review
	// sentinel). ParentThreadID is the thread to resolve.
	Guardian       bool   `json:"guardian,omitempty"`
	ParentThreadID string `json:"parent_thread_id,omitempty"`
	// IdentityV2 marks a cursor that has had the guardian/name rules applied;
	// one saved before them is re-derived once from the file's first line.
	IdentityV2 bool `json:"identity_v2,omitempty"`

	// PendingRegistration is set whenever the session identity changes and
	// cleared only after hookd accepts the sessions upsert. Persisted so a
	// failed registration is retried on later polls even when the cursor has
	// already advanced past the metadata that triggered it.
	PendingRegistration bool `json:"pending_registration,omitempty"`

	// dirty is set by processLine when it updates an identity field above, so
	// processFile knows to upsert the sessions row once at the end of a scan
	// rather than on every line. Transient — never persisted (unexported
	// fields are always skipped by encoding/json regardless of tag).
	dirty bool
}

// sessionRow matches hookd's server.SessionRow wire format for POST /session.
type sessionRow struct {
	SessionID  string `json:"session_id"`
	AgentName  string `json:"agent_name"`
	Host       string `json:"host"`
	Username   string `json:"username"`
	Runtime    string `json:"runtime"`
	Cwd        string `json:"cwd"`
	Model      string `json:"model"`
	Originator string `json:"originator"`
	CliVersion string `json:"cli_version"`

	Relationship string `json:"relationship,omitempty"` // "subagent" for subagent threads; omitted for root threads
	AgentID      string `json:"agent_id,omitempty"`     // the subagent thread's own id
}

// telemetryRow matches hookd's server.TelemetryRow wire format.
type telemetryRow struct {
	MessageID             string  `json:"message_id"`
	SessionID             string  `json:"session_id"`
	AgentName             string  `json:"agent_name"`
	Host                  string  `json:"host"`
	Username              string  `json:"username"`
	Model                 string  `json:"model"`
	InputTokens           int64   `json:"input_tokens"`
	OutputTokens          int64   `json:"output_tokens"`
	CacheReadTokens       int64   `json:"cache_read_tokens"`
	CacheWriteTokens      int64   `json:"cache_write_tokens"`
	CacheWrite5m          int64   `json:"cache_write_5m"`
	CostUSD               float64 `json:"cost_usd"`
	RateID                int64   `json:"rate_id,omitempty"`
	Timestamp             string  `json:"timestamp"`
	Runtime               string  `json:"runtime"`
	ReasoningOutputTokens int64   `json:"reasoning_output_tokens"`
}

// scraper is the codex-scraper's whole state: HTTP client for hookd's
// /telemetry (ledger rows, batched/queued/fallback-protected by hookd itself,
// same as token-scraper), and a direct store connection for the sessions row
// (hookd's /telemetry never touches sessions — see package doc in main.go).
type scraper struct {
	client       *http.Client
	resolver     *pricing.Resolver
	telemetryURL string
	host         string
	username     string
	roots        []string // directories walked for *.jsonl (sessions/ + archived_sessions/)
	cursorPath   string
	// guardianWarned dedupes the "waits for its parent" warning within one run
	// (each oneshot run warns again while a guardian is still waiting).
	guardianWarned map[string]bool
	dryRun       bool
	cursors      map[string]*cursorEntry
	st           sessionUpserter // nil-able: session upsert is skipped (logged) when unset
}

// errPostFailed marks a telemetry POST failure so processFile stops advancing
// the cursor past the unsent row.
var errPostFailed = fmt.Errorf("telemetry post failed")

// errGuardianWait marks a guardian_review row that cannot be booked yet: its
// parent thread's cursor is unknown or has no model. processFile stops at the
// row exactly as for errPostFailed (the offset does not advance past it) but
// returns no error: it is an expected, logged-once wait, not a failure.
var errGuardianWait = fmt.Errorf("guardian parent not known yet")

// discoverFiles walks every configured root for *.jsonl files. Missing roots
// are skipped silently (a fresh CODEX_HOME may not have archived_sessions/
// yet). Sorted for deterministic processing order across runs.
func (s *scraper) discoverFiles() []string {
	var files []string
	for _, root := range s.roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // vanished/unreadable entries are skipped, not fatal
			}
			if d.IsDir() {
				return nil
			}
			if filepath.Ext(path) == ".jsonl" {
				files = append(files, path)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files
}

// poll processes new bytes in every discovered rollout file once, then
// persists cursor state. codex-scraper is a oneshot binary driven by a
// systemd timer (mirroring classify, not token-scraper's daemon loop) — poll
// is called exactly once per invocation.
func (s *scraper) poll(ctx context.Context) error {
	files := s.discoverFiles()

	// Migrate every old cursor before any file is processed, so a guardian
	// scanned before its parent never reads the parent's un-migrated name.
	for _, path := range files {
		if c := s.cursors[path]; c != nil && c.Offset > 0 && !c.IdentityV2 {
			migrateIdentity(path, c)
		}
	}
	for _, path := range files {
		if ctx.Err() != nil {
			break
		}
		if err := s.processFile(ctx, path); err != nil {
			slog.Error("process file error", "path", path, "error", err)
		}
	}
	// A guardian file sorted before its parent's waited above; the parent's
	// cursor exists now, so give those files one more pass in the same poll.
	for _, path := range files {
		if c := s.cursors[path]; c != nil && c.Guardian && ctx.Err() == nil {
			if err := s.processFile(ctx, path); err != nil {
				slog.Error("process file error", "path", path, "error", err)
			}
		}
	}

	if s.dryRun {
		return nil
	}
	return s.saveCursors()
}

// processFile ingests new bytes from one rollout JSONL file: parses each
// complete line, updates the cursor's cached session identity, emits ledger
// rows for token_count events, and upserts the sessions row (via s.st) once
// per call if anything session-identifying changed.
func (s *scraper) processFile(ctx context.Context, path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return nil // file disappeared between discovery and stat
	}

	cursor, ok := s.cursors[path]
	if !ok {
		cursor = &cursorEntry{}
		s.cursors[path] = cursor
	}

	// Reset if the file was truncated/rotated (defensive; rollout files are
	// normally append-only, but history.max_bytes retention is a documented
	// Codex-side event whose exact on-disk effect isn't guaranteed forever).
	if fi.Size() < cursor.Offset {
		*cursor = cursorEntry{}
	}
	if cursor.Offset > 0 && !cursor.IdentityV2 {
		migrateIdentity(path, cursor)
	}

	if fi.Size() == cursor.Offset {
		s.flushPendingRegistration(ctx, cursor)
		return nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close() //nolint:errcheck

	if cursor.Offset > 0 {
		if _, err := f.Seek(cursor.Offset, io.SeekStart); err != nil {
			return err
		}
	}

	defer s.flushPendingRegistration(ctx, cursor)

	reader := bufio.NewReaderSize(f, 64*1024)
	pos := cursor.Offset
	newOffset := cursor.Offset

	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if readErr == io.EOF {
			if len(line) > 0 {
				// Trailing bytes with no newline yet: Codex may still be
				// writing this line. Leave it uncommitted; the next poll
				// re-reads it once the write completes (mirrors
				// token-scraper's never-advance-past-an-open-group rule,
				// adapted to Codex's one-line-per-event shape).
				break
			}
			break
		}

		lineLen := int64(len(line))
		trimmed := bytes.TrimRight(line, "\r\n")

		if len(bytes.TrimSpace(trimmed)) > 0 {
			err := s.processLine(ctx, trimmed, cursor, path)
			if cursor.dirty {
				cursor.PendingRegistration = true
				cursor.dirty = false
			}
			if err != nil {
				if err == errPostFailed || err == errGuardianWait {
					// Stop here; do not advance past this unsent row. It will
					// be retried from this offset on the next poll.
					cursor.Offset = newOffset
					if err == errGuardianWait {
						return nil
					}
					return err
				}
				slog.Debug("skipping unparseable rollout line", "path", path, "error", err)
			}
		}

		pos += lineLen
		newOffset = pos
	}

	cursor.Offset = newOffset
	return nil
}

// flushPendingRegistration retries a registration left pending by an earlier
// failed upsert (or by a scan that returned early on a telemetry failure).
func (s *scraper) flushPendingRegistration(ctx context.Context, cursor *cursorEntry) {
	if !cursor.PendingRegistration || cursor.SessionID == "" {
		return
	}
	if s.upsertCodexSession(ctx, cursor) {
		cursor.PendingRegistration = false
	}
}

// identityWS is the explicit ASCII whitespace class shared byte for byte with
// the Python scraper and context subscriber (not unicode.IsSpace).
const identityWS = " \t\n\r\f\v"

// subagentName derives the agent_name for a subagent thread: "@" + nickname,
// falling back to role, then the LAST 8 chars of the thread id (the random
// tail of a UUIDv7; the first 8 are a millisecond timestamp, so threads
// started seconds apart shared a prefix). Each candidate is trimmed before
// falling back; whitespace runs collapse to "-".
func subagentName(p sessionMetaPayload) string {
	name := strings.Trim(p.AgentNickname, identityWS)
	if name == "" {
		name = strings.Trim(p.AgentRole, identityWS)
	}
	if name == "" {
		name = p.ID
		if len(name) > 8 {
			name = name[len(name)-8:]
		}
	}
	parts := strings.FieldsFunc(name, func(r rune) bool { return strings.ContainsRune(identityWS, r) })
	return "@" + strings.Join(parts, "-")
}

func (s *scraper) processLine(ctx context.Context, raw []byte, cursor *cursorEntry, path string) error {
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("parse envelope: %w", err)
	}

	switch env.Type {
	case "session_meta":
		var p sessionMetaPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("parse session_meta: %w", err)
		}
		if p.ID != "" {
			cursor.ThreadID = p.ID
			// session_id is the parent thread's id for a subagent file (or
			// this file's own id for a top-level file on 0.142.x, where
			// session_id == id); fall back to id on 0.137.0 files, which
			// have no session_id field at all.
			if p.SessionID != "" {
				cursor.SessionID = p.SessionID
			} else {
				cursor.SessionID = p.ID
			}
			cursor.Subagent = p.ParentThreadID != "" || p.ThreadSource == "subagent"
			cursor.IdentityV2 = true
			cursor.ParentThreadID = p.ParentThreadID
			cursor.Cwd = p.Cwd
			cursor.Originator = p.Originator
			cursor.CliVersion = p.CliVersion
			if p.ThreadSource == "guardian_review" {
				// No session of its own: nothing to register (dirty stays
				// false); rows resolve their identity per row.
				cursor.Guardian = true
				cursor.AgentName = ""
				return nil
			}
			cursor.Guardian = false
			if cursor.Subagent {
				cursor.AgentName = subagentName(p)
			} else {
				cursor.AgentName = ""
			}
			cursor.dirty = true
		}

	case "turn_context":
		var p turnContextPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("parse turn_context: %w", err)
		}
		// Upstream bug (openai/codex#20981): some internal Codex sub-tasks
		// (e.g. an auto-review pass) report the literal model string
		// "codex-auto-review" instead of the real underlying model. That
		// string is not a billable model ID and the pricing resolver would
		// just log a loud unknown-model warning and price it at 0 — instead,
		// ignore the sentinel and keep whichever real model was last seen,
		// which is a much better cost approximation for that turn.
		if p.Model != "" && p.Model != "codex-auto-review" && p.Model != cursor.Model {
			cursor.Model = p.Model
			cursor.dirty = !cursor.Guardian
		}

	case "event_msg":
		var p eventMsgPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("parse event_msg: %w", err)
		}
		switch p.Type {
		case "token_count":
			// Legacy twin of token_usage_record; once a record has been seen
			// in this file it is a duplicate (see cursorEntry).
			if p.Info == nil || cursor.SeenUsageRecord {
				return nil
			}
			return s.emitLedgerRow(ctx, env.Timestamp, p.Info.LastTokenUsage, cursor)
		case "mcp_tool_call_end":
			// Branch on result.Ok vs result.Err (non-negotiable: a
			// cancelled/denied call is an Err, same event type as a
			// success — see mcpResult doc). No wire contract exists yet
			// to ship this as telemetry; logged for now as the documented
			// v1 scope boundary (see codex-scraper package doc).
			ok, matched := mcpCallOK(p.Result)
			if matched && p.Invocation != nil {
				slog.Debug("mcp tool call", "path", path,
					"server", p.Invocation.Server, "tool", p.Invocation.Tool, "ok", ok)
			}
		}

	case "token_usage_record":
		var p tokenUsageRecordPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("parse token_usage_record: %w", err)
		}
		if (p.Usage == tokenUsage{}) {
			return nil
		}
		cursor.SeenUsageRecord = true
		return s.emitLedgerRow(ctx, env.Timestamp, p.Usage, cursor)

	case "response_item":
		// function_call/function_call_output (non-MCP tool calls, e.g.
		// exec_command) — schema understood, not consumed in v1 (no ledger
		// or session-identity signal lives here).
	}

	return nil
}

// emitLedgerRow builds and posts one telemetry row from one response's usage:
// a token_usage_record's usage, or a legacy token_count event's
// last_token_usage. Ledger derivation rule (binding, redteam m4): use the
// per-response figures only, never total_token_usage / turn_token_usage /
// thread_token_usage (cumulative — summing them double-counts).
//
// Token bucket derivation (corrected 2026-07-07 — the first version of this
// function wrongly treated cached_input_tokens/reasoning_output_tokens as
// additional tokens on top of input/output; they are SUBSETS already
// counted inside input_tokens/output_tokens respectively). Verified against
// live evidence (surface-map.md and this package's own resumed-rollout
// fixture): total_tokens == input_tokens + output_tokens exactly, with
// cached_input never adding to that sum. So:
//   - uncached input (billed at the full input rate) = input_tokens - cached_input_tokens - cache_write_input_tokens
//   - cache-read tokens (billed at the cheaper cache-read rate) = cached_input_tokens
//   - output tokens, as-is (reasoning_output_tokens is already inside this
//     number — OpenAI bills it at the output rate by inclusion, not by adding
//     it again)
//   - cache-write tokens, as-is (billed at 1.25x input for gpt-6 family;
//     0 in all observed rollouts as of 2026-10-03, but priced for completeness)
//
// This differs from Claude Code's transcript semantics, where input_tokens
// already excludes cache reads — do not copy that assumption here.
func (s *scraper) emitLedgerRow(ctx context.Context, timestamp string, u tokenUsage, cursor *cursorEntry) error {
	agentName, model := cursor.AgentName, cursor.Model
	if cursor.Guardian {
		var ok bool
		if agentName, model, ok = s.guardianBooking(cursor); !ok {
			return errGuardianWait
		}
	}
	seq := cursor.Seq
	cursor.Seq++

	// Keyed by ThreadID (this file's own id), never SessionID: SessionID is
	// shared across a parent and all its subagent files (see cursorEntry
	// doc), so keying on it here would let two different files' seq counters
	// collide onto the same codex:<id>:<seq> message_id and silently swallow
	// one file's rows via the uq_message upsert.
	messageID := fmt.Sprintf("codex:%s:%06d", cursor.ThreadID, seq)

	if u.TotalTokens != 0 && u.TotalTokens != u.InputTokens+u.OutputTokens {
		slog.Warn("codex-scraper: token_count arithmetic violated expected invariant "+
			"(total_tokens != input_tokens + output_tokens) — upstream semantics may have "+
			"drifted; derivation below may be wrong for this row",
			"session_id", cursor.SessionID, "input", u.InputTokens, "output", u.OutputTokens,
			"total", u.TotalTokens)
	}

	uncachedInput := u.InputTokens - u.CachedInputTokens - u.CacheWriteInputTokens
	if uncachedInput < 0 {
		slog.Warn("codex-scraper: cached+cache_write input exceeds input_tokens, clamping to 0",
			"session_id", cursor.SessionID, "input", u.InputTokens,
			"cached_input", u.CachedInputTokens, "cache_write_input", u.CacheWriteInputTokens)
		uncachedInput = 0
	}

	ts, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		ts, err = time.Parse(time.RFC3339, timestamp)
		if err != nil {
			slog.Warn("codex-scraper: bad timestamp, using now", "raw", timestamp, "error", err)
			ts = time.Now().UTC()
		}
	}

	priced := s.resolver.Price(ctx, store.RateRuntimeCodex, model, ts, pricing.Tokens{
		Input:        uncachedInput,
		Output:       u.OutputTokens,
		CacheRead:    u.CachedInputTokens,
		CacheWrite5m: u.CacheWriteInputTokens,
	})
	costUSD := priced.CostUSD
	rateID := priced.RateID
	if priced.Source == pricing.SourceFallback {
		rateID = store.RateIDEmbeddedFallback
	}

	row := telemetryRow{
		MessageID:             messageID,
		SessionID:             cursor.SessionID,
		AgentName:             agentName, // "" for direct/parent spend, "@"+nickname for a subagent thread; a guardian's rows carry its parent's
		Host:                  s.host,
		Username:              s.username,
		Model:                 model, // a guardian's rows are priced at its parent thread's model
		InputTokens:           uncachedInput,
		OutputTokens:          u.OutputTokens,
		CacheReadTokens:       u.CachedInputTokens,
		CacheWriteTokens:      u.CacheWriteInputTokens,
		CacheWrite5m:          u.CacheWriteInputTokens, // OpenAI has no TTL split; priced and recomputed in the 5m bucket
		CostUSD:               costUSD,
		RateID:                rateID,
		Timestamp:             ts.UTC().Format(time.RFC3339Nano),
		Runtime:               "codex",
		ReasoningOutputTokens: u.ReasoningOutputTokens,
	}

	if s.dryRun {
		slog.Info("dry-run",
			"session_id", row.SessionID, "message_id", row.MessageID,
			"model", row.Model, "cost_usd", row.CostUSD,
			"input", row.InputTokens, "output", row.OutputTokens)
		return nil
	}

	if err := s.postTelemetry(row); err != nil {
		slog.Error("telemetry POST failed", "session_id", row.SessionID, "message_id", row.MessageID, "error", err)
		cursor.Seq = seq // do not consume the sequence number for an unsent row
		return errPostFailed
	}
	return nil
}

// guardianBooking returns the agent_name and model a guardian_review thread's
// rows are booked under: its parent thread's, read from the parent's cursor
// (the parent's file is usually scanned earlier in the same poll). ok is false
// until the parent is known AND has a model: the caller waits rather than
// booking under a guessed name. The model is the parent's latest, an estimate
// of what the guardian ran (its own rollout only ever names the sentinel).
func (s *scraper) guardianBooking(cursor *cursorEntry) (agentName, model string, ok bool) {
	var parent *cursorEntry
	for _, c := range s.cursors {
		// a thread seen under two paths (sessions -> archived_sessions): the further-read cursor wins
		if c != nil && !c.Guardian && c.ThreadID == cursor.ParentThreadID && c.ThreadID != "" &&
			(parent == nil || c.Offset > parent.Offset) {
			parent = c
		}
	}
	if parent == nil || parent.Model == "" {
		if !s.guardianWarned[cursor.ThreadID] {
			if s.guardianWarned == nil {
				s.guardianWarned = map[string]bool{}
			}
			s.guardianWarned[cursor.ThreadID] = true
			slog.Warn("guardian_review thread waits for its parent (not scanned yet, or no model yet); its usage is not booked until then",
				"thread", cursor.ThreadID, "parent", cursor.ParentThreadID)
		}
		return "", "", false
	}
	return parent.AgentName, parent.Model, true
}

// migrateIdentity re-derives the guardian flag and nameless-subagent name
// once for a cursor saved before those rules: its offset is past session_meta,
// so the first line is re-read. Rows already booked are left to the backfill.
func migrateIdentity(path string, cursor *cursorEntry) {
	cursor.IdentityV2 = true
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close() //nolint:errcheck
	first, err := bufio.NewReaderSize(f, 64*1024).ReadBytes('\n')
	if err != nil {
		return
	}
	var env envelope
	if json.Unmarshal(first, &env) != nil || env.Type != "session_meta" {
		return
	}
	var p sessionMetaPayload
	if json.Unmarshal(env.Payload, &p) != nil || p.ID == "" {
		return
	}
	cursor.ParentThreadID = p.ParentThreadID
	switch {
	case p.ThreadSource == "guardian_review":
		cursor.Guardian = true
		cursor.AgentName = ""
		cursor.PendingRegistration = false
	case cursor.Subagent:
		if name := subagentName(p); name != cursor.AgentName {
			cursor.AgentName = name
			cursor.PendingRegistration = true // post /session for the new name
		}
	}
}

func (s *scraper) postTelemetry(row telemetryRow) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	resp, err := s.client.Post(s.telemetryURL, "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer resp.Body.Close()        //nolint:errcheck
	io.Copy(io.Discard, resp.Body) //nolint:errcheck

	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("telemetry POST returned %d", resp.StatusCode)
	}
	return nil
}

// upsertCodexSession writes the tailer's owned view of the Codex sessions
// row: since hookd's /telemetry never touches sessions and WP8 hooks are not
// a dependency for WMS/cost, this is the only writer. Best-effort: an error
// is logged, not fatal to the poll (session-row freshness is not the ledger's
// correctness boundary — cost still flows even if this upsert lags/fails).
func (s *scraper) upsertCodexSession(ctx context.Context, cursor *cursorEntry) bool {
	if s.st == nil {
		slog.Warn("codex-scraper: no store configured, skipping session upsert",
			"session_id", cursor.SessionID)
		return false
	}
	now := time.Now().UTC()
	var ident sessionIdentity
	if cursor.Subagent {
		ident = sessionIdentity{Relationship: "subagent", AgentID: cursor.ThreadID}
	}
	err := s.st.UpsertSession(ctx, store.Session{
		SessionID:  cursor.SessionID,
		AgentName:  cursor.AgentName, // "" for the parent/direct-spend row, "@"+nickname for a subagent thread's own row
		Host:       s.host,
		Username:   s.username,
		FirstSeen:  now,
		LastSeen:   now,
		Status:     store.SessionStatusActive,
		Runtime:    "codex",
		Cwd:        cursor.Cwd,
		Model:      cursor.Model,
		Originator: cursor.Originator,
		CliVersion: cursor.CliVersion,
	}, ident)
	if err != nil {
		slog.Error("codex-scraper: session upsert failed", "session_id", cursor.SessionID, "error", err)
		return false
	}
	return true
}

// httpSessionUpserter implements sessionUpserter by POSTing to hookd's
// POST /session endpoint (docs/specs/CODEX-INSTALL.md, "Migration path for
// later") instead of writing through a direct store.Open connection. The hub
// Go scraper uses this same client, not just a future remote tailer — one
// code path for sessions upserts, continuously exercised by the hub itself
// (README Open decision 4). upsertCodexSession above is unchanged: it only
// ever depended on the sessionUpserter interface, never on how a call reaches
// the sessions table.
type httpSessionUpserter struct {
	client     *http.Client
	sessionURL string
}

func (u *httpSessionUpserter) UpsertSession(_ context.Context, sess store.Session, ident sessionIdentity) error {
	data, err := json.Marshal(sessionRow{
		SessionID:  sess.SessionID,
		AgentName:  sess.AgentName,
		Host:       sess.Host,
		Username:   sess.Username,
		Runtime:    sess.Runtime,
		Cwd:        sess.Cwd,
		Model:      sess.Model,
		Originator: sess.Originator,
		CliVersion: sess.CliVersion,

		Relationship: ident.Relationship,
		AgentID:      ident.AgentID,
	})
	if err != nil {
		return err
	}

	resp, err := u.client.Post(u.sessionURL, "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer resp.Body.Close()        //nolint:errcheck
	io.Copy(io.Discard, resp.Body) //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("session POST returned %d", resp.StatusCode)
	}
	return nil
}

func (s *scraper) loadCursors() error {
	data, err := os.ReadFile(s.cursorPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &s.cursors)
}

func (s *scraper) saveCursors() error {
	data, err := json.Marshal(s.cursors)
	if err != nil {
		return err
	}
	tmp := s.cursorPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.cursorPath)
}
