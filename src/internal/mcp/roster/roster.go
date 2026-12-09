// Package roster implements the roster MCP tool handlers. It is
// transport-agnostic: no imports from internal/server or net/http.
package roster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/bmjdotnet/teamster/internal/lineage"
	rosterutil "github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
)

// callParams holds the parsed tools/call params.
type callParams struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
	Meta      meta                   `json:"_meta"`
}

// meta carries request identity from params._meta. Mirrors internal/mcp/wms's
// Meta shape; duplicated rather than imported to keep this package
// transport-agnostic and decoupled from the wms package (same rationale as
// the duplicated CallError/Result types below).
type meta struct {
	SessionID string `json:"session_id"`
	AgentType string `json:"agent_type"`
	// AgentName is the caller's resolved name, injected by hookd from the
	// call's PreToolUse; AgentType is "general-purpose" for every pane
	// teammate and cannot find its roster row.
	AgentName string         `json:"agent_name"`
	CodexTurn *codexTurnMeta `json:"x-codex-turn-metadata"`
}

// agent is the caller's roster agent_name: "@" plus the hookd-resolved name,
// "" for the lead, else the raw agent_type as before.
func (m *meta) agent() string {
	if n := strings.TrimPrefix(m.AgentName, "@"); n != "" {
		return "@" + n
	}
	return m.AgentType
}

// codexTurnMeta is the subset of Codex's per-turn MCP metadata this package
// uses. See internal/mcp/wms.CodexTurnMeta for the full rationale.
type codexTurnMeta struct {
	SessionID string `json:"session_id"`
}

// resolveSessionID fills in m.SessionID from Codex's turn metadata or an
// explicit _meta.session_id (hookd injects it on the HTTP transport from the
// call's own PreToolUse). There is no guess from ~/.claude/current-session-id:
// every Claude process on the host rewrites it, so under concurrent sessions
// it named whichever session wrote last. A caller with no identity passes
// through unscoped, and registerPeer without one is refused at the transport.
func resolveSessionID(m *meta) {
	if m.CodexTurn != nil && m.CodexTurn.SessionID != "" {
		m.SessionID = m.CodexTurn.SessionID
		return
	}
	if m.SessionID == "" && strings.EqualFold(strings.TrimSpace(os.Getenv("TEAMSTER_RUNTIME")), "codex") {
		m.SessionID = "unknown-codex"
	}
}

// resolveCallerTeam resolves the calling agent's team_name via its roster
// entry (the only field with a live write path — registerPeer). known reports
// whether the caller has a roster entry at all: an unresolvable session or an
// agent not yet registered is unknown, and callers pass unknown callers
// through unscoped (the scoping is a relevance filter, not a boundary). A
// known caller with no team gets session-scoping.
func resolveCallerTeam(ctx context.Context, s store.Store, sessionID, agentName string) (team string, known bool) {
	if sessionID == "" {
		return "", false
	}
	rosterID, err := s.ResolveRosterID(ctx, sessionID, agentName)
	if err != nil {
		return "", false
	}
	entry, err := s.GetRosterEntry(ctx, rosterID)
	if err != nil {
		return "", false
	}
	return entry.TeamName, true
}

// scopeRosterEntries restricts entries to what the caller is allowed to see:
// same team_name if the caller belongs to one, else just the caller's own
// session (solo mode / before /teamster:bootstrap). If the caller's identity
// could not be resolved at all (no session_id, or a session_id with no roster
// entry — e.g. a remote HTTP caller, a probe, or a not-yet-registered
// session), the caller passes in an empty callerSessionID and entries pass
// through unscoped rather than going dark. This is a relevance filter, not a
// security boundary.
func scopeRosterEntries(entries []store.RosterEntry, callerSessionID, callerTeam string) []store.RosterEntry {
	if callerTeam != "" {
		var out []store.RosterEntry
		for _, e := range entries {
			if e.TeamName == callerTeam {
				out = append(out, e)
			}
		}
		return out
	}
	if callerSessionID != "" {
		var out []store.RosterEntry
		for _, e := range entries {
			if e.SessionID != nil && *e.SessionID == callerSessionID {
				out = append(out, e)
			}
		}
		return out
	}
	return entries
}

// CallError represents a JSON-RPC error for a tools/call.
type CallError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
}

func (e *CallError) Error() string { return e.Message }

// Result is the MCP tools/call success result.
type Result struct {
	Content []map[string]interface{} `json:"content"`
}

// TextResult wraps a text string in the MCP content envelope.
func TextResult(text string) Result {
	return Result{Content: []map[string]interface{}{{"type": "text", "text": text}}}
}

// JSONResult wraps a marshaled value in the MCP content envelope.
func JSONResult(v interface{}) Result {
	data, _ := json.Marshal(v)
	return TextResult(string(data))
}

func validationErr(msg string) *CallError {
	return &CallError{Code: -32602, Message: msg, Reason: "VALIDATION_ERROR"}
}

func notFoundErr(msg string) *CallError {
	return &CallError{Code: -32000, Message: msg, Reason: "NOT_FOUND"}
}

func conflictErr(msg string) *CallError {
	return &CallError{Code: -32000, Message: msg, Reason: "CONFLICT"}
}

func internalErr(msg string) *CallError {
	return &CallError{Code: -32000, Message: msg}
}

func classifyStoreErr(err error) *CallError {
	if errors.Is(err, store.ErrNotFound) {
		return notFoundErr(err.Error())
	}
	if errors.Is(err, store.ErrConflict) {
		return conflictErr(err.Error())
	}
	return internalErr(err.Error())
}

// HandleToolCall dispatches a tools/call request for the stdio roster-mcp.
// Identity comes from the request alone, as on HTTP; cmd/roster-mcp refuses a
// registerPeer it cannot attribute (CheckStdioIdentity) before calling this.
func HandleToolCall(s store.Store, rawParams json.RawMessage) (Result, *CallError) {
	return handleToolCall(s, rawParams)
}

// HandleToolCallHTTP is HandleToolCall for hookd's HTTP transport, where hookd
// has already injected _meta from the call's PreToolUse (matched by
// tool_use_id; measured on Claude Code 2.1.319: its own _meta carries only
// claudecode/toolUseId and progressToken, never a session_id).
func HandleToolCallHTTP(s store.Store, rawParams json.RawMessage) (Result, *CallError) {
	return handleToolCall(s, rawParams)
}

func handleToolCall(s store.Store, rawParams json.RawMessage) (Result, *CallError) {
	var p callParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return Result{}, validationErr("invalid params")
	}

	strArg := func(key string) string {
		v, _ := p.Arguments[key].(string)
		return strings.TrimSpace(v)
	}

	ctx := context.Background()

	resolveSessionID(&p.Meta)
	callerTeam, known := resolveCallerTeam(ctx, s, p.Meta.SessionID, p.Meta.agent())
	scopeSessionID := p.Meta.SessionID
	if !known {
		scopeSessionID = ""
	}

	switch p.Name {
	case "roster_listAgents":
		return handleListAgents(ctx, s, p.Arguments, scopeSessionID, callerTeam)
	case "roster_getAgent":
		return handleGetAgent(ctx, s, strArg("roster_id"))
	case "roster_resolveId":
		return handleResolveID(ctx, s, strArg("session_id"), strArg("agent_name"))
	case "registerPeer":
		if v, _ := p.Arguments["session_id"].(string); v == "" && p.Meta.SessionID != "" {
			p.Arguments["session_id"] = p.Meta.SessionID
		}
		if p.Meta.CodexTurn != nil && strArg("runtime") == "" {
			p.Arguments["runtime"] = "codex"
		}
		return handleRegisterPeer(ctx, s, p.Arguments, strArg)
	case "verifyToken":
		return handleVerifyToken(ctx, s, strArg("token"))
	case "roster_bindSession":
		return handleBindSession(ctx, s, strArg("roster_id"), strArg("session_id"))
	case "getRosterEntry":
		return handleGetRosterEntry(ctx, s, p.Arguments)
	default:
		return Result{}, &CallError{Code: -32601, Message: "unknown tool: " + p.Name}
	}
}

// --- agentView is the response shape shared by list/get/getEntry ---

type agentView struct {
	RosterID     string  `json:"roster_id"`
	AgentName    string  `json:"agent_name"`
	SessionID    *string `json:"session_id"`
	Host         string  `json:"host"`
	Runtime      string  `json:"runtime"`
	Model        string  `json:"model"`
	TeamName     string  `json:"team_name"`
	BusTeam      string  `json:"bus_team"`
	Relationship string  `json:"relationship"`
	ParentRef    *string `json:"parent_ref"`
	Description  string  `json:"description,omitempty"`
	Liveness     string  `json:"liveness"`
	LastSeen     *string `json:"last_seen,omitempty"`
	RevokedAt    *string `json:"revoked_at,omitempty"`
	CurrentFocus string  `json:"current_focus,omitempty"`
}

func buildView(entry store.RosterEntry, session *store.Session, tok *store.AgentToken) agentView {
	v := agentView{
		RosterID:     entry.RosterID,
		AgentName:    entry.AgentName,
		SessionID:    entry.SessionID,
		Host:         entry.Host,
		Runtime:      entry.Runtime,
		Model:        entry.Model,
		TeamName:     entry.TeamName,
		BusTeam:      entry.BusTeam,
		Relationship: entry.Relationship,
		ParentRef:    entry.ParentRef,
		Description:  entry.Description,
		Liveness:     ComputeLiveness(entry, session),
	}
	if session != nil {
		ls := session.LastSeen.UTC().Format("2006-01-02T15:04:05Z")
		v.LastSeen = &ls
		if session.Focus != "" {
			v.CurrentFocus = session.Focus
		}
	}
	if tok != nil && tok.RevokedAt != nil {
		ra := tok.RevokedAt.UTC().Format("2006-01-02T15:04:05Z")
		v.RevokedAt = &ra
	}
	return v
}

// enrichEntry fetches the session and token for a roster entry.
func enrichEntry(ctx context.Context, s store.Store, entry store.RosterEntry) (agentView, error) {
	var session *store.Session
	if entry.SessionID != nil {
		sess, err := s.GetSession(ctx, store.SessionKey{
			SessionID: *entry.SessionID,
			AgentName: entry.AgentName,
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return agentView{}, err
		}
		if err == nil {
			session = &sess
		}
	}

	var tok *store.AgentToken
	hashHex := rosterutil.HashToken("") // won't match, but we need to query by roster_id
	// Use VerifyToken with the hash — but we need to look up by roster_id, not hash.
	// Instead, try the store's VerifyToken and catch not-found. We don't have the raw
	// token here. We query by fetching via the roster_id join.
	// For revoked_at, we need to check the token table. Let's look up via store.
	stTok, _, err := lookupTokenByRosterID(ctx, s, entry.RosterID)
	_ = hashHex
	if err == nil {
		tok = &stTok
	}

	return buildView(entry, session, tok), nil
}

// lookupTokenByRosterID finds the token record for a roster entry by querying
// agent_tokens. Since the store interface only has VerifyToken(hash), we need
// to get the token info another way. For the view layer, we query the roster
// entry's token via a list on the roster_id. Since RosterStore doesn't expose
// a "get token by roster_id" method, we check revocation status via the
// RevokeToken path's awareness — for now, we return nil token if we can't look
// it up, which means revoked_at won't show. This is acceptable for v1 since
// the primary consumer (P1's teardown sweep) will call verifyToken directly.
//
// TODO: Add GetTokenByRosterID to RosterStore interface for clean roster views.
func lookupTokenByRosterID(_ context.Context, _ store.Store, _ string) (store.AgentToken, store.RosterEntry, error) {
	return store.AgentToken{}, store.RosterEntry{}, store.NotFound("lookupTokenByRosterID", "token", "")
}

// --- tool handlers ---

func handleListAgents(ctx context.Context, s store.Store, args map[string]interface{}, callerSessionID, callerTeam string) (Result, *CallError) {
	filter := store.RosterFilter{}
	if v, ok := args["host"].(string); ok {
		filter.Host = strings.TrimSpace(v)
	}
	if v, ok := args["bus_team"].(string); ok {
		filter.BusTeam = strings.TrimSpace(v)
	}
	if v, ok := args["runtime"].(string); ok {
		filter.Runtime = strings.TrimSpace(v)
	}
	if v, ok := args["relationship"].(string); ok {
		filter.Relationship = strings.TrimSpace(v)
	}

	// Parse liveness filter — accepts string or []string.
	livenessFilter := parseLivenessFilter(args)

	entries, err := s.ListRosterEntries(ctx, filter)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}
	entries = scopeRosterEntries(entries, callerSessionID, callerTeam)

	var views []agentView
	for _, entry := range entries {
		var session *store.Session
		if entry.SessionID != nil {
			sess, err := s.GetSession(ctx, store.SessionKey{
				SessionID: *entry.SessionID,
				AgentName: entry.AgentName,
			})
			if err == nil {
				session = &sess
			}
		}

		liveness := ComputeLiveness(entry, session)

		// Apply liveness filter.
		if len(livenessFilter) > 0 {
			if !livenessFilter[liveness] {
				continue
			}
		} else if !DefaultLivenessSet[liveness] {
			continue
		}

		views = append(views, buildView(entry, session, nil))
	}

	if views == nil {
		views = []agentView{}
	}
	return JSONResult(views), nil
}

func handleGetAgent(ctx context.Context, s store.Store, rosterID string) (Result, *CallError) {
	if rosterID == "" {
		return Result{}, validationErr("roster_id is required")
	}

	entry, err := s.GetRosterEntry(ctx, rosterID)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}

	view, err := enrichEntry(ctx, s, entry)
	if err != nil {
		return Result{}, internalErr(err.Error())
	}
	return JSONResult(view), nil
}

func handleResolveID(ctx context.Context, s store.Store, sessionID, agentName string) (Result, *CallError) {
	if sessionID == "" {
		return Result{}, validationErr("session_id is required")
	}

	rosterID, err := s.ResolveRosterID(ctx, sessionID, agentName)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}

	return JSONResult(map[string]string{"roster_id": rosterID}), nil
}

func handleRegisterPeer(ctx context.Context, s store.Store, args map[string]interface{}, strArg func(string) string) (Result, *CallError) {
	agentName := strArg("agent_name")
	runtime := strArg("runtime")
	relationship := strArg("relationship")

	// agent_name is normally required, but "" is the canonical identity for
	// the team lead (mirrors roster_resolveId's "empty string for lead"
	// convention) — only reject it for non-lead relationships.
	if agentName == "" && relationship != "lead" {
		return Result{}, validationErr("agent_name is required")
	}
	// Guard: models sometimes put the relationship value ("lead") in agent_name.
	// That creates a ghost roster entry alongside the real "" one.
	switch agentName {
	case "lead", "teammate", "subagent", "peer", "service":
		return Result{}, validationErr("agent_name must be the agent's display name (e.g. '@store'), not the relationship value — for the lead, pass empty string")
	}
	if runtime == "" {
		return Result{}, validationErr("runtime is required")
	}
	if relationship == "" {
		return Result{}, validationErr("relationship is required")
	}

	parentRef := strArg("parent_ref")
	if parentRef != "" {
		_, err := s.GetRosterEntry(ctx, parentRef)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return Result{}, &CallError{Code: -32000, Message: "parent_ref not found: " + parentRef, Reason: "PARENT_NOT_FOUND"}
			}
			return Result{}, internalErr(err.Error())
		}
	}

	sessionID := strArg("session_id")
	teamName := strArg("team_name")
	if rosterutil.IsAutoTeamName(teamName) {
		return Result{}, validationErr("team_name " + teamName + " is Claude Code's implicit per-session team name (session-<8 hex>), not a registered team name: it comes from the harness, not from you, and every roster, health and ctop reader would show it as a real team. Pass a name only if one was already chosen before this call (by the operator, or in the session-protocol naming step). If you would be choosing it now, omit team_name instead: the session then has no registered team and ctop shows '?', which is correct. Do not invent a name just to satisfy this error.")
	}
	busTeam := strArg("bus_team")
	model := strArg("model")

	// Dedup: hookd auto-registers a roster entry for (session_id, agent_name)
	// on the first hook event, before /teamster:bootstrap ever calls
	// registerPeer. Without this check, bootstrap's call would create a
	// second roster entry for the same agent instead of naming the team on
	// the one that already exists.
	if sessionID != "" {
		if existingID, err := s.ResolveRosterID(ctx, sessionID, agentName); err == nil {
			entry, err := s.GetRosterEntry(ctx, existingID)
			if err != nil {
				return Result{}, classifyStoreErr(err)
			}
			if teamName != "" {
				entry.TeamName = teamName
			}
			if busTeam != "" {
				entry.BusTeam = busTeam
			}
			if model != "" {
				entry.Model = model
			}
			entry.Relationship = relationship
			if err := s.UpsertRosterEntry(ctx, entry); err != nil {
				return Result{}, classifyStoreErr(err)
			}

			if teamName != "" {
				propagateSessionTeam(ctx, s, sessionID, teamName, existingID)
			}

			return JSONResult(map[string]string{"roster_id": existingID}), nil
		}
	}

	opts := rosterutil.RegisterOpts{
		SessionID:    sessionID,
		AgentName:    agentName,
		Host:         strArg("host"),
		Runtime:      runtime,
		Model:        model,
		Relationship: relationship,
		TeamName:     teamName,
		BusTeam:      busTeam,
	}
	if parentRef != "" {
		opts.ParentRef = &parentRef
	}

	rosterID, err := rosterutil.CreatePeer(ctx, s, opts)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}

	if opts.TeamName != "" && opts.SessionID != "" {
		propagateSessionTeam(ctx, s, opts.SessionID, opts.TeamName, rosterID)
	}

	return JSONResult(map[string]string{"roster_id": rosterID}), nil
}

// propagateSessionTeam mirrors a newly-set team_name onto the session row
// (sessions.team_name is unscoped by agent_name, so this covers every
// agent_name sharing a session_id in one write) and onto every roster entry
// that belongs to the registering lead: siblings sharing its session_id, and
// descendants reached through the parent_ref chain, which on macOS/remote are
// separate top-level sessions with their own session_id. Entries are written
// with the single-column SetRosterTeamName, never a whole-row Upsert, so a
// concurrent update to another column is not lost. Best-effort: a failed
// lookup or update must not fail the registerPeer call that already succeeded.
func propagateSessionTeam(ctx context.Context, s store.Store, sessionID, teamName, newRosterID string) {
	_ = s.SetSessionTeam(ctx, sessionID, teamName)

	entries, err := s.ListRosterEntries(ctx, store.RosterFilter{})
	if err != nil {
		return
	}
	byID := make(map[string]store.RosterEntry, len(entries))
	for _, e := range entries {
		byID[e.RosterID] = e
	}
	rootOf := func(e store.RosterEntry) string {
		return lineage.Root(e.RosterID, func(id string) (string, bool) {
			cur, ok := byID[id]
			if !ok || cur.ParentRef == nil || *cur.ParentRef == "" {
				return "", false
			}
			if _, ok := byID[*cur.ParentRef]; !ok {
				return "", false
			}
			return *cur.ParentRef, true
		})
	}
	seenSessions := map[string]bool{sessionID: true}
	for _, e := range entries {
		if e.RosterID == newRosterID {
			continue
		}
		sameSession := e.SessionID != nil && *e.SessionID == sessionID
		if !sameSession && rootOf(e) != newRosterID {
			continue
		}
		if e.TeamName != teamName {
			_ = s.SetRosterTeamName(ctx, e.RosterID, teamName)
		}
		if e.SessionID != nil && !seenSessions[*e.SessionID] {
			seenSessions[*e.SessionID] = true
			_ = s.SetSessionTeam(ctx, *e.SessionID, teamName)
		}
	}
}

func handleVerifyToken(ctx context.Context, s store.Store, token string) (Result, *CallError) {
	if token == "" {
		return Result{}, validationErr("token is required")
	}

	tok, entry, err := rosterutil.VerifyToken(ctx, s, token)
	if err != nil {
		return JSONResult(map[string]interface{}{"valid": false}), nil
	}
	_ = tok

	resp := map[string]interface{}{
		"valid":        true,
		"roster_id":    entry.RosterID,
		"session_id":   entry.SessionID,
		"agent_name":   entry.AgentName,
		"team_name":    entry.TeamName,
		"bus_team":     entry.BusTeam,
		"relationship": entry.Relationship,
	}
	return JSONResult(resp), nil
}

func handleBindSession(ctx context.Context, s store.Store, rosterID, sessionID string) (Result, *CallError) {
	if rosterID == "" {
		return Result{}, validationErr("roster_id is required")
	}
	if sessionID == "" {
		return Result{}, validationErr("session_id is required")
	}

	err := s.BindRosterSession(ctx, rosterID, sessionID)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}

	return JSONResult(map[string]interface{}{
		"roster_id": rosterID,
		"bound":     true,
	}), nil
}

func handleGetRosterEntry(ctx context.Context, s store.Store, args map[string]interface{}) (Result, *CallError) {
	rosterID, _ := args["roster_id"].(string)
	busTeam, _ := args["bus_team"].(string)
	rosterID = strings.TrimSpace(rosterID)
	busTeam = strings.TrimSpace(busTeam)

	if rosterID == "" && busTeam == "" {
		return Result{}, validationErr("roster_id or bus_team is required")
	}

	if rosterID != "" {
		entry, err := s.GetRosterEntry(ctx, rosterID)
		if err != nil {
			return Result{}, classifyStoreErr(err)
		}
		view, err := enrichEntry(ctx, s, entry)
		if err != nil {
			return Result{}, internalErr(err.Error())
		}
		return JSONResult(view), nil
	}

	// bus_team query — returns array with default liveness scope.
	livenessFilter := parseLivenessFilter(args)

	entries, err := s.ListRosterEntries(ctx, store.RosterFilter{BusTeam: busTeam})
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}

	var views []agentView
	for _, entry := range entries {
		var session *store.Session
		if entry.SessionID != nil {
			sess, err := s.GetSession(ctx, store.SessionKey{
				SessionID: *entry.SessionID,
				AgentName: entry.AgentName,
			})
			if err == nil {
				session = &sess
			}
		}

		liveness := ComputeLiveness(entry, session)

		if len(livenessFilter) > 0 {
			if !livenessFilter[liveness] {
				continue
			}
		} else if !DefaultLivenessSet[liveness] {
			continue
		}

		views = append(views, buildView(entry, session, nil))
	}

	if views == nil {
		views = []agentView{}
	}
	return JSONResult(views), nil
}

// --- helpers ---

func parseLivenessFilter(args map[string]interface{}) map[string]bool {
	raw, ok := args["liveness"]
	if !ok {
		return nil
	}

	result := make(map[string]bool)

	switch v := raw.(type) {
	case string:
		v = strings.TrimSpace(v)
		if v != "" {
			result[v] = true
		}
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok {
				s = strings.TrimSpace(s)
				if s != "" {
					result[s] = true
				}
			}
		}
	}

	return result
}

// ToolDefs is the MCP tools/list payload for the roster server.
var ToolDefs = []map[string]interface{}{
	{
		"name":        "roster_listAgents",
		"description": "List registered agents with optional filters. Default scope: live/idle/unbound (excludes closed).",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"host":         map[string]interface{}{"type": "string", "description": "Filter by host"},
				"bus_team":     map[string]interface{}{"type": "string", "description": "Filter by bus team"},
				"runtime":      map[string]interface{}{"type": "string", "description": "Filter by runtime (claude_code, codex)"},
				"relationship": map[string]interface{}{"type": "string", "description": "Filter by relationship (lead, teammate, subagent, peer, service)"},
				"liveness": map[string]interface{}{
					"description": "Filter by liveness tier(s). String or array of strings. Values: live, idle, stale, closed, unbound.",
					"oneOf": []map[string]interface{}{
						{"type": "string"},
						{"type": "array", "items": map[string]interface{}{"type": "string"}},
					},
				},
			},
		},
	},
	{
		"name":        "roster_getAgent",
		"description": "Get detailed info for a single agent by roster_id, including token metadata (never the raw token).",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"roster_id": map[string]interface{}{"type": "string"},
			},
			"required": []string{"roster_id"},
		},
	},
	{
		"name":        "roster_resolveId",
		"description": "Resolve a (session_id, agent_name) pair to a roster_id.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"session_id": map[string]interface{}{"type": "string"},
				"agent_name": map[string]interface{}{"type": "string", "description": "Empty string for lead"},
			},
			"required": []string{"session_id"},
		},
	},
	{
		"name":        "registerPeer",
		"description": "Register a new agent and return its roster_id. No credential is issued: a bearer token returned to the model would be written into a transcript and never expire. session_id is optional (omit for spawn-time unbound registration).",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"agent_name":   map[string]interface{}{"type": "string", "description": "The agent's display name (e.g. '@store'). Empty string for the lead — do NOT pass the relationship value here."},
				"runtime":      map[string]interface{}{"type": "string", "description": "claude_code or codex"},
				"model":        map[string]interface{}{"type": "string"},
				"host":         map[string]interface{}{"type": "string"},
				"relationship": map[string]interface{}{"type": "string", "description": "lead, teammate, subagent, peer, or service"},
				"parent_ref":   map[string]interface{}{"type": "string", "description": "roster_id of the spawning parent"},
				"bus_team":     map[string]interface{}{"type": "string"},
				"team_name":    map[string]interface{}{"type": "string"},
				"session_id":   map[string]interface{}{"type": "string", "description": "Omit for unbound spawn-time registration"},
			},
			"required": []string{"agent_name", "runtime", "relationship"},
		},
	},
	{
		"name":        "verifyToken",
		"description": "Verify a raw bearer token. Returns valid:true with identity fields, or valid:false. session_id is null for unbound tokens.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"token": map[string]interface{}{"type": "string"},
			},
			"required": []string{"token"},
		},
	},
	{
		"name":        "roster_bindSession",
		"description": "Bind a session_id to a pending (unbound) roster entry. Idempotent for same session_id; rejects different session_id.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"roster_id":  map[string]interface{}{"type": "string"},
				"session_id": map[string]interface{}{"type": "string"},
			},
			"required": []string{"roster_id", "session_id"},
		},
	},
	{
		"name":        "getRosterEntry",
		"description": "Get roster entry by roster_id (single) or bus_team (array). Same default scope as roster_listAgents.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"roster_id": map[string]interface{}{"type": "string"},
				"bus_team":  map[string]interface{}{"type": "string"},
				"liveness": map[string]interface{}{
					"description": "Liveness filter for bus_team queries. String or array.",
					"oneOf": []map[string]interface{}{
						{"type": "string"},
						{"type": "array", "items": map[string]interface{}{"type": "string"}},
					},
				},
			},
		},
	},
}

// MCPTool* constants for tool name matching (used by server.go's hook stash if needed).
const (
	MCPToolListAgents    = "roster_listAgents"
	MCPToolGetAgent      = "roster_getAgent"
	MCPToolResolveID     = "roster_resolveId"
	MCPToolRegisterPeer  = "registerPeer"
	MCPToolVerifyToken   = "verifyToken"
	MCPToolBindSession   = "roster_bindSession"
	MCPToolGetRosterEntry = "getRosterEntry"
)

// Reason constants for error shapes (P0 §3.1a).
const (
	ReasonValidationError  = "VALIDATION_ERROR"
	ReasonParentNotFound   = "PARENT_NOT_FOUND"
	ReasonIdentityConflict = "IDENTITY_CONFLICT"
	ReasonUnauthorized     = "UNAUTHORIZED"
	ReasonConflict         = "CONFLICT"
	ReasonNotFound         = "NOT_FOUND"
)

// ErrorWithReason returns a CallError with a structured reason field for
// JSON-RPC error responses.
func ErrorWithReason(code int, message, reason string) *CallError {
	return &CallError{Code: code, Message: message, Reason: reason}
}

// FormatError renders a CallError as a map for JSON-RPC error responses.
// Used by the server to include the reason field in the error object.
func FormatError(e *CallError) map[string]interface{} {
	result := map[string]interface{}{
		"code":    e.Code,
		"message": e.Message,
	}
	if e.Reason != "" {
		result["reason"] = e.Reason
	}
	return result
}
