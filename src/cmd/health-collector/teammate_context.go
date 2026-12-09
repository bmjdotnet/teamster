// Transcript-derived context occupancy for Agent-Teams teammates.
//
// The mod reporter (see internal/server/context_report.go) is what lets
// health-collector trust an exact, plan-aware context_window_size for an agent
// while its report is fresh. Without it (no mod: Claude Code below the mod
// floor, or the mod not running) the statusLine channels cover only the lead
// and, via the deprecated subagentStatusLine, Agent-tool subagents; they never
// fire for Agent-Teams teammates. This file is the fallback: an in-process
// teammate writes its own transcript JSONL + .meta.json sidecar under
// ~/.claude/projects/<project>/<sessionID>/subagents/agent-<id>.{jsonl,meta.json}
// (sessionID here is the LEAD's session id — teammates share it).
//
// Which roster rows have a transcript here, and which file is theirs, comes
// from hookd's resolved record (roster backend, agent_id, session), never from
// the sidecar: the sidecar is read only for the model string. Three layouts:
//
//   - in-process teammates and Agent-tool subagents (backends "in-process",
//     "subagent"): <session>/subagents/agent-<agent_id>.jsonl. The sidecar's
//     taskKind is "in_process_teammate" for a teammate and ABSENT for an
//     Agent-tool subagent (verified against real sidecars), so it is not used
//     as a gate.
//   - pane teammates (backend "pane", tmux/iTerm2): a separate top-level
//     session, <project>/<own session id>.jsonl, no sidecar.
//   - the lead (backend "lead"): <project>/<session>.jsonl.
//
// Occupancy is the same formula the main statusLine uses: the most recent
// assistant usage row's input_tokens + cache_read_input_tokens +
// cache_creation_input_tokens — NOT a cumulative sum across the transcript.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/breakdown"
	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/transcript"
)

// longContextWindowThreshold mirrors internal/server's longContextThreshold
// (not imported directly — that package is server-scoped, this is cmd-local
// and already has its own defaultContextWindow at the same value).
const longContextWindowThreshold = 200_000

// modelClassContextWindows maps a Claude model class (matched as a
// substring, same technique as internal/pricing.classFor) to its context
// window. Empirically confirmed 2026-07-12/13 on this host: a
// claude-sonnet-5 teammate sharing a session with a claude-opus-4-6 lead
// whose StatusLine reports 1,000,000 also has a 1,000,000 window — every
// known class gets the account's long-context entitlement, not just
// whichever model the lead happens to be running. Revisit if a class is ever
// observed capped below the account's max (e.g. a smaller-context variant).
var modelClassContextWindows = map[string]int64{
	"opus":   1_000_000,
	"sonnet": 1_000_000,
	"haiku":  1_000_000,
	"fable":  1_000_000,
}

// contextWindowForModel resolves a model string (from a teammate's
// .meta.json "model" field, e.g. "sonnet" or "claude-sonnet-5") to its
// context window via modelClassContextWindows. ok is false for a model
// string that matches no known class — the caller then tries the
// same-model lead fallback before giving up as ContextSourceUnavailable.
func contextWindowForModel(model string) (window int64, ok bool) {
	for class, w := range modelClassContextWindows {
		if strings.Contains(model, class) {
			return w, true
		}
	}
	return 0, false
}

// agentSidecar is the part of the .meta.json sidecar this package reads: the
// model only. Identity (is this a teammate, which agent) is the roster's.
type agentSidecar struct {
	Model string `json:"model"`
}

// findTeammateTranscript resolves an in-process teammate's or Agent-tool
// subagent's transcript from the roster's agent_id: Claude Code names the file
// agent-<agent_id>.jsonl under the lead's session directory. The sidecar
// beside it supplies the model; a missing or unreadable sidecar leaves the
// model empty, it does not hide the transcript. ok is false when the
// transcript is not on this host (not yet written, remote, or macOS without a
// shared home).
func findTeammateTranscript(sessionID, agentID string) (path string, meta agentSidecar, ok bool) {
	if sessionID == "" || agentID == "" || unsafeGlobPart(sessionID) || unsafeGlobPart(agentID) {
		return "", agentSidecar{}, false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", agentSidecar{}, false
	}
	pattern := filepath.Join(home, ".claude", "projects", "*", sessionID, "subagents", "agent-"+agentID+".jsonl")
	candidates, _ := filepath.Glob(pattern)
	if len(candidates) == 0 {
		return "", agentSidecar{}, false
	}
	path = newestFile(candidates)
	if data, err := os.ReadFile(strings.TrimSuffix(path, ".jsonl") + ".meta.json"); err == nil {
		_ = json.Unmarshal(data, &meta)
	}
	return path, meta, true
}

// findSessionTranscript resolves a top-level session transcript,
// <project>/<sessionID>.jsonl: the lead's own, or a pane teammate's (its own
// session). Located by the session id alone, never by name.
func findSessionTranscript(sessionID string) (string, bool) {
	if sessionID == "" || unsafeGlobPart(sessionID) {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	candidates, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sessionID+".jsonl"))
	if len(candidates) == 0 {
		return "", false
	}
	return newestFile(candidates), true
}

func unsafeGlobPart(s string) bool { return strings.ContainsAny(s, `/\*?[`) }

// locateRetryAfter spaces repeat lookups of a transcript that was not found.
const locateRetryAfter = 30 * time.Second

// transcriptLocator names what a transcript is resolved from: the roster
// agent_id (in-process teammate, subagent) or the session id (pane teammate,
// lead). Empty means this backend has no transcript this tracker reads (an
// unclassified row is not guessed at) or the identity is not known yet. A
// changed locator (a respawn under the same name gets a new agent_id)
// re-resolves the transcript.
func transcriptLocator(sessionID, agentID, backend string) string {
	switch backend {
	case store.BackendInProcess, store.BackendSubagent:
		if agentID != "" {
			return "agent:" + agentID
		}
	case store.BackendPane, store.BackendLead:
		if sessionID != "" {
			return "session:" + sessionID
		}
	}
	return ""
}

// locateTranscript finds the transcript file for a locator, by roster backend.
func locateTranscript(sessionID, agentID, backend string) (path string, meta agentSidecar, ok bool) {
	switch backend {
	case store.BackendInProcess, store.BackendSubagent:
		return findTeammateTranscript(sessionID, agentID)
	case store.BackendPane, store.BackendLead:
		path, ok = findSessionTranscript(sessionID)
		return path, agentSidecar{}, ok
	}
	return "", agentSidecar{}, false
}

// teammateContextState is one teammate's transcript-scan cursor, carried
// across collector ticks so the transcript is never re-walked from the
// start — mirrors compositionState's cursor pattern in composition.go.
type teammateContextState struct {
	transcriptPath string
	model          string // from the sidecar, read once alongside transcriptPath
	seenModel      string // last real assistant message.model in the transcript
	locator        string // what transcriptPath was resolved from (agent id or session)
	lastTouched    time.Time

	cursorOffset int64
	lastUsage    transcript.Usage
	haveUsage    bool

	// Breakdown state, fed from the same cursor: counts only, no message text.
	rec        *transcript.Reconstructor
	cal        *transcript.Calibrator
	latest     transcript.RequestSample
	haveSample bool
	// lastTrusted is the newest sample that passed the format gate: a request
	// the gate rejects on its own (not a version/row-shape rejection) falls
	// back to it rather than blanking the breakdown.
	lastTrusted     transcript.RequestSample
	haveLastTrusted bool

	// toolCounts is this agent's cumulative tool calls by tool name, counted
	// from assistant tool_use blocks deduplicated by tool_use id (two
	// generations of ids bound memory while still catching a re-emitted block,
	// which is always near its original). Rebuilt from the file start whenever
	// the scan resets, so a collector restart or eviction loses nothing.
	oversizeLines int // lines skipped for exceeding maxTranscriptLineBytes
	toolCounts    map[string]int64
	toolSeenCur   map[string]struct{}
	toolSeenPrev  map[string]struct{}

	label      string // session|agent, for logs
	sampleBad  bool   // last observed Trusted state of the latest sample
	divergedOn bool   // last observed calibrator divergence
	gateBad    bool   // last observed state of the reconstructor's format gate
	failedKey  string // locator inputs of the last failed lookup
	failedAt   time.Time
}

// usable returns the sample a breakdown may be built from: the latest when it
// passed the gate, else the last trusted one while the gate itself is still OK
// (a per-request rejection). A version or row-shape rejection (Status not OK)
// yields nothing, so the stored breakdown ages instead of being refreshed from
// data the format gate no longer vouches for.
func (s *teammateContextState) usable() (transcript.RequestSample, bool) {
	if !s.haveSample {
		return transcript.RequestSample{}, false
	}
	if s.latest.Trusted {
		return s.latest, true
	}
	if s.haveLastTrusted && s.rec != nil && s.rec.Status().OK {
		return s.lastTrusted, true
	}
	return transcript.RequestSample{}, false
}

// resetScan clears everything derived from the transcript's bytes (a new file,
// or the same file truncated), keeping the identity fields.
func (s *teammateContextState) resetScan() {
	s.cursorOffset = 0
	s.lastUsage = transcript.Usage{}
	s.haveUsage = false
	s.seenModel = ""
	s.rec = transcript.NewReconstructor()
	s.cal = transcript.NewCalibrator()
	s.latest = transcript.RequestSample{}
	s.haveSample = false
	s.lastTrusted = transcript.RequestSample{}
	s.haveLastTrusted = false
	s.toolCounts = make(map[string]int64)
	s.toolSeenCur, s.toolSeenPrev = make(map[string]struct{}), nil
}

// toolSeenGeneration is how many tool_use ids fill one dedup generation.
const toolSeenGeneration = 50_000

// countToolUse counts one tool_use block unless its id was already seen.
func (s *teammateContextState) countToolUse(id, name string) {
	if name == "" {
		return
	}
	if id != "" {
		if _, dup := s.toolSeenCur[id]; dup {
			return
		}
		if _, dup := s.toolSeenPrev[id]; dup {
			return
		}
		if len(s.toolSeenCur) >= toolSeenGeneration {
			s.toolSeenPrev, s.toolSeenCur = s.toolSeenCur, make(map[string]struct{})
		}
		s.toolSeenCur[id] = struct{}{}
	}
	s.toolCounts[name]++
}

// walk reads any new complete lines since cursorOffset. For each assistant
// line carrying usage it overwrites lastUsage — file order is chronological, so
// the value left after a full scan is always the most recent usage row, never a
// cumulative sum. Every line also feeds the breakdown reconstructor. Only
// newline-terminated lines are consumed: a write still in flight stays
// unconsumed and is read whole on the next tick.
func (s *teammateContextState) walk() error {
	f, err := os.Open(s.transcriptPath)
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if s.rec == nil || fi.Size() < s.cursorOffset {
		s.resetScan() // first walk, or truncated/rotated
	}
	if fi.Size() == s.cursorOffset {
		return nil
	}
	if s.cursorOffset > 0 {
		if _, err := f.Seek(s.cursorOffset, 0); err != nil {
			return err
		}
	}

	br := bufio.NewReaderSize(f, 64*1024)
	pos := s.cursorOffset
	var line []byte
	oversize := false
	lineStart := pos
	for {
		chunk, err := br.ReadSlice('\n')
		if !oversize {
			if len(line)+len(chunk) > maxTranscriptLineBytes {
				oversize, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		pos += int64(len(chunk))
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			// A trailing partial line (a write in flight) is left unconsumed
			// and read whole on the next tick.
			pos = lineStart
			break
		}
		if err != nil {
			s.cursorOffset = lineStart
			return err
		}
		if oversize {
			s.oversizeLines++
			if s.oversizeLines == 1 {
				slog.Warn("transcript line over the size cap skipped", "agent", s.label, "cap_bytes", maxTranscriptLineBytes)
			}
		} else {
			s.consume(bytes.TrimRight(line, "\r\n"))
		}
		line, oversize, lineStart = line[:0], false, pos
	}
	s.cursorOffset = pos
	return nil
}

// maxTranscriptLineBytes caps one transcript line. A larger one (a multi-MB
// pasted image or tool result) is skipped and counted instead of buffered and
// parsed twice; the reconstructor then sees that message as unresolved, which
// its own gate accounts for.
var maxTranscriptLineBytes = 16 << 20

func (s *teammateContextState) consume(raw []byte) {
	if len(raw) == 0 {
		return
	}
	if sample, ok := s.rec.Feed(raw); ok {
		s.cal.Observe(sample)
		s.latest, s.haveSample = sample, true
		if sample.Trusted {
			s.lastTrusted, s.haveLastTrusted = sample, true
		}
	}
	// Only assistant rows carry usage, model and tool_use: skip the second parse
	// for everything else (the reconstructor above already parsed the row).
	if !bytes.Contains(raw, assistantMarker) {
		return
	}
	var line assistantRow
	if json.Unmarshal(raw, &line) != nil || line.Type != "assistant" {
		return
	}
	for _, b := range line.Message.Content {
		if b.Type == "tool_use" {
			s.countToolUse(b.ID, b.Name)
		}
	}
	if m := line.Message.Model; m != "" && m != "<synthetic>" {
		s.seenModel = m
	}
	u := line.Message.Usage
	if u.InputTokens == 0 && u.CacheReadInputTokens == 0 && u.CacheCreationInputTokens == 0 && u.OutputTokens == 0 {
		return
	}
	s.lastUsage = u
	s.haveUsage = true
}

var assistantMarker = []byte(`"assistant"`)

// assistantRow is the part of an assistant transcript row the collector reads.
// Message.Content is decoded leniently (a bare-string content, as user rows
// have, is ignored) and tool inputs are never decoded.
type assistantRow struct {
	Type    string `json:"type"`
	Message struct {
		Model   string           `json:"model"`
		Usage   transcript.Usage `json:"usage"`
		Content contentBlocks    `json:"content"`
	} `json:"message"`
}

type contentBlock struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type contentBlocks []contentBlock

func (c *contentBlocks) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '[' {
		return nil
	}
	var blocks []contentBlock
	if err := json.Unmarshal(b, &blocks); err != nil {
		return nil // a malformed block list must not drop the row's usage
	}
	*c = blocks
	return nil
}

// teammateContextResult is one tick's transcript-derived context fields for
// one teammate.
type teammateContextResult struct {
	Window  int64
	Used    int64
	LongCtx bool
	FillPct float64
	Source  string
}

// teammateContextTracker holds one teammateContextState per (sessionID,
// agentName) for the collector process's lifetime. In-memory only — a
// restart re-resolves the transcript path and re-walks from scratch, which
// converges within one tick (see teammateContextState.walk).
type teammateContextTracker struct {
	states      map[string]*teammateContextState
	codex       map[string]bool // session|agent keys seen running the Codex runtime
	paneCleaned map[string]bool // sessions whose phantom lead row was already looked for
}

// teammateStateIdleTTL bounds how long a state for an agent that stopped being
// polled (finished, swept) is kept. Files are opened per walk and closed, so
// the only unbounded thing would be this map; an evicted agent that resumes is
// simply re-walked from the start.
const teammateStateIdleTTL = 30 * time.Minute

// Evict drops states not touched within teammateStateIdleTTL.
func (t *teammateContextTracker) Evict(now time.Time) {
	for k, st := range t.states {
		if now.Sub(st.lastTouched) > teammateStateIdleTTL {
			delete(t.states, k)
		}
	}
}

func newTeammateContextTracker() *teammateContextTracker {
	return &teammateContextTracker{states: make(map[string]*teammateContextState), codex: make(map[string]bool), paneCleaned: make(map[string]bool)}
}

// Update computes this tick's context fields for one teammate. leadModel/
// leadWindow/leadWindowOK are the session's lead's own StatusLine-resolved
// model and window (leadWindowOK false when the lead has none yet) — used
// only as a last-resort fallback when the teammate's own model string
// matches no known class AND is identical to the lead's, on the theory that
// identical model strings share the same entitlement. Any other case with
// no derivable signal returns ContextSourceUnavailable with every field
// zeroed, rather than fabricating a number.
//
// backend, agentID and sessionID are the roster row's resolved identity; see
// locateTranscript for which backends have a transcript. When the located
// identity changes, the transcript is re-resolved and the walk restarts.
func (t *teammateContextTracker) Update(sessionID, agentName, agentID, backend, leadModel string, leadWindow int64, leadWindowOK bool) teammateContextResult {
	key := sessionID + "|" + agentName
	st, ok := t.states[key]
	if !ok {
		st = &teammateContextState{}
		t.states[key] = st
	}
	st.lastTouched = time.Now()

	st.label = key
	if want := transcriptLocator(sessionID, agentID, backend); want != "" && (want != st.locator || st.transcriptPath == "") {
		// A lookup that found nothing is not repeated every tick (a remote
		// lead or pane row whose file is not on this host would re-glob
		// ~/.claude/projects each pass): retry the same inputs after
		// locateRetryAfter, immediately when they change.
		if want != st.failedKey || time.Since(st.failedAt) >= locateRetryAfter {
			if path, meta, ok := locateTranscript(sessionID, agentID, backend); ok {
				if path != st.transcriptPath {
					st.resetScan()
				}
				st.transcriptPath = path
				st.model = meta.Model
				st.locator = want
				st.failedKey = ""
			} else {
				st.failedKey, st.failedAt = want, time.Now()
			}
		}
	}

	if st.transcriptPath != "" {
		if err := st.walk(); err != nil {
			slog.Warn("teammate transcript walk", "session", sessionID, "agent", agentName, "error", err)
		}
		st.logGateTransition(sessionID, agentName)
	}

	if !st.haveUsage {
		return teammateContextResult{Source: gauge.ContextSourceUnavailable}
	}

	used := st.lastUsage.InputTokens + st.lastUsage.CacheReadInputTokens + st.lastUsage.CacheCreationInputTokens

	model := st.model
	if model == "" {
		model = st.seenModel
	}
	if window, ok := contextWindowForModel(model); ok {
		return buildTeammateContextResult(window, used, gauge.ContextSourceTranscript)
	}
	if leadWindowOK && model != "" && model == leadModel {
		return buildTeammateContextResult(leadWindow, used, gauge.ContextSourceFallback)
	}
	return teammateContextResult{Source: gauge.ContextSourceUnavailable}
}

// teammateContextFromLedger is the last-resort fallback for a teammate whose
// own transcript sidecar was never found (teammateContextTracker.Update
// returned ContextSourceUnavailable) — e.g. a remote teammate whose
// transcript never lands on this collector's host. Resolves the same way
// Update does (own model class, then same-model-as-lead), but against
// token_ledger's model/total_input columns instead of a transcript's usage
// row.
func teammateContextFromLedger(model string, totalInput int64, leadModel string, leadWindow int64, leadWindowOK bool) teammateContextResult {
	if model == "" {
		return teammateContextResult{Source: gauge.ContextSourceUnavailable}
	}
	if window, ok := contextWindowForModel(model); ok {
		return buildTeammateContextResult(window, totalInput, gauge.ContextSourceTokenLedger)
	}
	if leadWindowOK && model == leadModel {
		return buildTeammateContextResult(leadWindow, totalInput, gauge.ContextSourceTokenLedger)
	}
	return teammateContextResult{Source: gauge.ContextSourceUnavailable}
}

func buildTeammateContextResult(window, used int64, source string) teammateContextResult {
	var fillPct float64
	if window > 0 {
		fillPct = float64(used) / float64(window)
	}
	return teammateContextResult{
		Window:  window,
		Used:    used,
		LongCtx: window > longContextWindowThreshold,
		FillPct: fillPct,
		Source:  source,
	}
}

// Breakdown returns the CONTRACT §1 transcript envelope (JSON) for a non-lead
// agent's latest request, or ok=false when nothing should be written: no state,
// no sample, the format gate rejected it, the calibrated estimate diverged from
// the agent's own exact usage, or the result would exceed the size cap. The
// caller then leaves the stored breakdown alone to age. scaleTo is a fresh mod
// total (0 when none): the categories are scaled to it (total_basis "mod").
func (t *teammateContextTracker) Breakdown(sessionID, agentName string, window, scaleTo int64) (string, bool) {
	st := t.states[sessionID+"|"+agentName]
	if st == nil {
		return "", false
	}
	sample, ok := st.usable()
	if !ok {
		return "", false
	}
	env, err := transcript.Breakdown(sample, st.cal, int(window), int(scaleTo))
	if err != nil {
		return "", false
	}
	b, err := breakdown.MarshalNoEscape(env)
	if err != nil || len(b) > breakdown.MaxBytes {
		return "", false
	}
	return string(b), true
}

// leadDivergenceWindow bounds how far apart the engine measurement and the
// transcript's latest request may be for the totals to be comparable.
const leadDivergenceWindow = 60 * time.Second

// LeadChildren adds transcript-estimated children to the "messages" category of
// a lead-like agent's (the lead's, or a pane teammate's) engine breakdown (CONTRACT §2). engineJSON is the stored breakdown;
// changed is false when it should be written back unchanged: on a gate
// failure, a diverged calibrator, a total that differs from the engine's by
// more than the divergence threshold (engine measured within
// leadDivergenceWindow of the latest request), or an unbuildable split. Nothing
// is ever stripped; existing children age by their own children_measured_at.
func (t *teammateContextTracker) LeadChildren(sessionID, agentName, engineJSON string) (out string, changed bool) {
	ev, ok := breakdown.ParseEngine(engineJSON)
	st := t.states[sessionID+"|"+agentName]
	if !ok || st == nil {
		return engineJSON, false
	}
	sample, usable := st.usable()
	if !usable {
		return engineJSON, false
	}
	// Divergence between the transcript estimate and the engine, or a failing
	// calibrator, means this tick's estimate is not trustworthy: write nothing
	// and leave the stored children to age by their own children_measured_at
	// (CONTRACT §5). Nothing is stripped, so a borderline reading cannot make
	// the children flicker in and out.
	if st.cal.Diverged() {
		return engineJSON, false
	}
	// Cross-check against the engine's total only when both describe nearly the
	// same moment. The estimate is of the request INPUT; the engine total is
	// measured after the response, so a long reply or big tool result makes the
	// engine larger by up to that many tokens. A miss only skips this tick's
	// refresh (never strips), so that bias costs freshness, not stability.
	if !ev.MeasuredAt.IsZero() && ev.TotalTokens > 0 {
		gap := ev.MeasuredAt.Sub(sample.Timestamp)
		if gap < 0 {
			gap = -gap
		}
		if gap <= leadDivergenceWindow {
			// The engine total is measured after the response, so it also holds
			// that response's output tokens, which the request-input estimate
			// cannot: compare against the engine total minus them whenever the
			// engine measurement is the later of the two (review N10 / H6).
			refTotal := ev.TotalTokens
			if ev.MeasuredAt.After(sample.Timestamp) {
				refTotal -= int(st.lastUsage.OutputTokens)
				if refTotal < 1 {
					refTotal = ev.TotalTokens
				}
			}
			_, est := st.cal.EstimateTokens(sample.Chars)
			// Images and PDFs carry direct token estimates (not chars): leaving
			// them out would make an image-heavy lead look diverged every tick.
			for _, tk := range sample.Tokens {
				est += float64(tk)
			}
			if transcript.DivergedFrom(int(est), refTotal, transcript.DefaultDivergenceThreshold) {
				return engineJSON, false
			}
		}
	}
	split, err := transcript.MessagesSplit(sample, st.cal, ev.MessagesTokens)
	if err != nil || len(split) == 0 {
		return engineJSON, false
	}
	kids := make([]breakdown.Child, len(split))
	for i, c := range split {
		kids[i] = breakdown.Child{Name: c.Name, Tokens: c.Tokens, Kind: c.Kind}
	}
	o, ok := breakdown.SetMessageChildren(engineJSON, kids, sample.Timestamp.UTC().Format(time.RFC3339Nano))
	return o, ok && o != engineJSON
}

// logGateTransition logs once per agent each time the reconstructor's format
// gate flips between OK and not OK, so a Claude Code update that changes the
// transcript format (and silently disables breakdowns) leaves a trace.
func (s *teammateContextState) logGateTransition(sessionID, agentName string) {
	if s.rec == nil {
		return
	}
	g := s.rec.Status()
	if g.OK == s.gateBad { // state changed (gateBad is "not OK")
		s.gateBad = !g.OK
		if s.gateBad {
			slog.Warn("transcript breakdown disabled: format gate rejected", "session", sessionID, "agent", agentName,
				"reason", g.Reason, "cc_version", g.Version, "rejected_rows", g.Rejected)
		} else {
			slog.Info("transcript breakdown re-enabled: format gate OK again", "session", sessionID, "agent", agentName, "cc_version", g.Version)
		}
	}
	if s.haveSample {
		if bad := !s.latest.Trusted; bad != s.sampleBad {
			s.sampleBad = bad
			if bad {
				slog.Warn("transcript breakdown: latest request untrusted, using last trusted sample", "session", sessionID, "agent", agentName, "reason", s.latest.Untrusted)
			} else {
				slog.Info("transcript breakdown: requests trusted again", "session", sessionID, "agent", agentName)
			}
		}
	}
	if s.cal != nil {
		if d := s.cal.Diverged(); d != s.divergedOn {
			s.divergedOn = d
			if d {
				acc, _ := s.cal.AccuracyPct()
				slog.Warn("transcript breakdown suspended: calibrated estimate diverges from exact usage", "session", sessionID, "agent", agentName, "accuracy_pct", acc)
			} else {
				slog.Info("transcript breakdown resumed: estimate converges again", "session", sessionID, "agent", agentName)
			}
		}
	}
}

// MarkCodex records that the agent runs the Codex runtime (known from its
// ledger rows), so later ticks skip the Claude transcript walk for it without
// depending on the roster's runtime column being filled in.
func (t *teammateContextTracker) MarkCodex(sessionID, agentName string) {
	t.codex[sessionID+"|"+agentName] = true
	delete(t.states, sessionID+"|"+agentName)
}

// IsCodex reports whether MarkCodex was called for the agent.
func (t *teammateContextTracker) IsCodex(sessionID, agentName string) bool {
	return t.codex[sessionID+"|"+agentName]
}

// ToolCounts returns the agent's cumulative per-tool call counts from its own
// transcript, ok=false when no transcript is located for it on this host (the
// caller then falls back to the Prometheus host-wide aggregate). The returned
// map is a copy.
func (t *teammateContextTracker) ToolCounts(sessionID, agentName string) (map[string]int64, bool) {
	st := t.states[sessionID+"|"+agentName]
	if st == nil || st.transcriptPath == "" || st.toolCounts == nil {
		return nil, false
	}
	out := make(map[string]int64, len(st.toolCounts))
	for k, v := range st.toolCounts {
		out[k] = v
	}
	return out, true
}

// firstPaneCleanup reports true once per session (bounded: the set is emptied
// when large, costing at most a repeated, idempotent DELETE).
func (t *teammateContextTracker) firstPaneCleanup(sessionID string) bool {
	if len(t.paneCleaned) > 4096 {
		t.paneCleaned = make(map[string]bool)
	}
	if t.paneCleaned[sessionID] {
		return false
	}
	t.paneCleaned[sessionID] = true
	return true
}
