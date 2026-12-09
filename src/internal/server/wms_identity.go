package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	mcpwms "github.com/bmjdotnet/teamster/internal/mcp/wms"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/wms"
)

// callerIdentityPrefixes are the hookd-served MCP servers whose calls are
// identified from their own PreToolUse by tool_use_id. The mailbox has its
// own stash call (stashMailboxIdentity) into the same stash.
var callerIdentityPrefixes = []string{"mcp__wms__", "mcp__roster__", "mcp__health__"}

const (
	errWMSIdentityMissing = "cannot identify the calling session: no PreToolUse hook event with a matching tool_use_id reached hookd " +
		"(is the Teamster hook client installed and posting to this hookd?)"
	errWMSIdentityExpired = "cannot identify the calling session: the PreToolUse identity for this tool_use_id expired before the call arrived " +
		"(a permission prompt held longer than the stash TTL? allow this server's tools in settings)"
	errCallerIdentityNoToolUse = "cannot identify the calling session: the call carries neither _meta.session_id nor Claude Code's tool_use_id"
)

// codexTurnMetaKey is the _meta key under which Codex sends its per-call
// session identity.
const codexTurnMetaKey = "x-codex-turn-metadata"

func hasCallerIdentityPrefix(tool string) bool {
	for _, p := range callerIdentityPrefixes {
		if strings.HasPrefix(tool, p) {
			return true
		}
	}
	return false
}

// stashCallerIdentity records the caller of a wms/roster/health PreToolUse under its
// tool_use_id, which Claude Code also sends on the MCP call itself as
// _meta["claudecode/toolUseId"] on both the HTTP and the stdio transport. The
// name is the resolved one (spawn name, roster name, "" for the lead), never
// the harness agent_type, which is "general-purpose" for every pane teammate.
// Shares the mailbox's stash: tool_use_ids are unique across tools, and the
// TTL and non-consuming reads suit a retried WMS call the same way.
func (s *Server) stashCallerIdentity(event hook.HookEvent, data map[string]interface{}) {
	if event.HookEventName != "PreToolUse" || !hasCallerIdentityPrefix(event.ToolName) {
		return
	}
	toolUseID, _ := data["tool_use_id"].(string)
	if toolUseID == "" || event.SessionID == "" || s.preEnriched(data) {
		return
	}
	s.mailboxIdents.put(toolUseID, mailboxIdent{
		SessionID:   event.SessionID,
		SessionRoot: s.mailboxRootFor(event, data),
		AgentType:   event.AgentType,
		AgentID:     event.AgentID,
		AgentName:   s.mailboxAgentName(event, data),
	}, time.Now())
}

// keepExactKeys returns a new map holding only the entries of in whose key is
// exactly one of keys. A nil in gives an empty map. Any other spelling of a
// kept key, which encoding/json would still decode into the same field, is
// dropped with every key not named, so a field added to a handler later is
// stripped by default.
func keepExactKeys(in map[string]interface{}, keys ...string) map[string]interface{} {
	out := make(map[string]interface{}, len(keys))
	for _, k := range keys {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	return out
}

// callerRefusal is a JSON-RPC error injectCallerIdentity answers with when a
// call that needs its caller cannot be identified.
type callerRefusal struct {
	Code    int
	Message string
}

// injectCallerIdentity names the caller of a hookd-served MCP tools/call from
// the stash. Only hookd may name the agent, so a client-supplied agent_name is
// discarded. An explicit _meta.session_id (scripts, curl) is trusted. A call
// for which requires() answers true is refused rather than run as an unknown
// caller when no identity is found; any other call runs either way, carrying
// the identity when the stash has it. Codex's x-codex-turn-metadata
// session_id counts as an explicit session_id.
func (s *Server) injectCallerIdentity(raw json.RawMessage, wait time.Duration,
	requires func(name string, args map[string]interface{}) bool) (json.RawMessage, *callerRefusal) {
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw, nil
	}
	// The handlers decode this object with encoding/json, which matches field
	// names case-insensitively and folds a few non-ASCII look-alikes (U+017F
	// long s, U+212A Kelvin). Reading and stripping by exact key therefore
	// misses "NAME", "ARGUMENTS", "_META" and "\u017fession_id".
	//
	// Folding is only half of it. This function re-marshals the map, and
	// json.Marshal SORTS keys by byte, while the decoder takes the LAST key
	// that fold-matches a field. So a variant wins or loses purely on byte
	// order: "Session_Id" and "SESSION_ID" sort before "session_id" and lose to
	// hookd's exact key, but "\u017fession_id" (0xC5 0xBF) sorts after it and
	// WINS, even over the session hookd resolved from the verified PreToolUse.
	// That is why ASCII-only tests found nothing, and why this must not be
	// "fixed" with a lowercasing compare.
	//
	// A denylist also misses every field nobody thought of: _meta.agent_type is
	// the harness role the transition_rules gate evaluates and _meta.host feeds
	// host attribution. So rebuild the request from an allowlist of exact keys:
	// what survives is what this function reads or what hookd sets below.
	m = keepExactKeys(m, "name", "arguments", "_meta")
	name, _ := m["name"].(string)
	args, _ := m["arguments"].(map[string]interface{})
	meta, _ := m["_meta"].(map[string]interface{})
	meta = keepExactKeys(meta, "session_id", toolUseIDMetaKey, codexTurnMetaKey)
	if turn, ok := meta[codexTurnMetaKey].(map[string]interface{}); ok {
		meta[codexTurnMetaKey] = keepExactKeys(turn, "session_id", "thread_id", "model")
	}
	m["_meta"] = meta
	repack := func() json.RawMessage {
		out, err := json.Marshal(m)
		if err != nil {
			return raw
		}
		return out
	}
	if sid, _ := meta["session_id"].(string); sid != "" {
		return repack(), nil
	}
	// Codex names its session on every call in x-codex-turn-metadata. It gets
	// the same trust as an explicit _meta.session_id, the same as the stdio
	// binaries give it; copying it there lets hookd's own consumers (the
	// claim focus) see it. Runtime is derived downstream from the metadata.
	if turn, _ := meta[codexTurnMetaKey].(map[string]interface{}); turn != nil {
		if sid, _ := turn["session_id"].(string); sid != "" {
			meta["session_id"] = sid
			return repack(), nil
		}
	}
	needed := requires(name, args)

	toolUseID, _ := meta[toolUseIDMetaKey].(string)
	if toolUseID == "" {
		if needed {
			return nil, &callerRefusal{Code: -32001, Message: name + ": " + errCallerIdentityNoToolUse}
		}
		return repack(), nil
	}

	deadline := time.Now().Add(wait)
	for {
		id, ok, expired := s.mailboxIdents.get(toolUseID, time.Now())
		if ok {
			meta["session_id"] = id.SessionID
			meta["agent_type"] = id.AgentType
			meta["agent_name"] = id.AgentName
			return repack(), nil
		}
		if expired || !time.Now().Before(deadline) {
			if !needed {
				return repack(), nil
			}
			msg := errWMSIdentityMissing
			if expired {
				msg = errWMSIdentityExpired
			}
			return nil, &callerRefusal{Code: -32001, Message: name + ": " + msg}
		}
		time.Sleep(mailboxStashPoll)
	}
}

// injectWMSIdentity is injectCallerIdentity with WMS's rule: every mutating
// tool needs its caller.
func (s *Server) injectWMSIdentity(raw json.RawMessage, wait time.Duration) (json.RawMessage, *mcpwms.CallError) {
	out, refused := s.injectCallerIdentity(raw, wait, func(name string, _ map[string]interface{}) bool {
		return mcpwms.RequiresIdentity(name)
	})
	if refused != nil {
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(raw, &p)
		if strings.HasSuffix(refused.Message, errCallerIdentityNoToolUse) {
			return nil, mcpwms.ErrIdentityRequired(p.Name)
		}
		return nil, &mcpwms.CallError{Code: refused.Code, Message: refused.Message}
	}
	return out, nil
}

// wmsAgentKey is the agent_name WMS focus intervals and the focus nudge key on:
// "@" plus the resolved name, or "" for the lead.
func (s *Server) wmsAgentKey(event hook.HookEvent, data map[string]interface{}) string {
	if n := s.mailboxAgentName(event, data); n != "" {
		return "@" + n
	}
	return ""
}

// focusClaimer opens the caller's focus interval on the work unit a successful
// wms_claimWorkUnit claimed, under the identity hookd injected into the call.
// A pending unit's claim also opens it through the WMSStatusChange it raises;
// a unit the lead created active and pre-assigned raises none, so without
// this its owner's cost stays unattributed. Opening an already-open interval
// is a no-op.
func (s *Server) focusClaimer(params json.RawMessage) {
	if s.obsStore == nil {
		return
	}
	var p struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
		Meta      struct {
			SessionID string `json:"session_id"`
			AgentName string `json:"agent_name"`
		} `json:"_meta"`
	}
	if json.Unmarshal(params, &p) != nil || p.Name != mcpwms.ToolClaimWorkUnit || p.Meta.SessionID == "" {
		return
	}
	id, _ := p.Arguments["id"].(string)
	if id == "" {
		return
	}
	key := store.SessionKey{SessionID: p.Meta.SessionID, AgentName: agentNameFor(p.Meta.AgentName)}
	s.focusNudge.setFocus(key.SessionID, key.AgentName)
	go func() {
		if err := s.obsStore.OpenFocusInterval(context.Background(), key, wms.EntityWorkUnit, id); err != nil {
			slog.Warn("open focus interval on claim", "session", key.SessionID, "agent", key.AgentName, "work_unit_id", id, "error", err)
		}
	}()
}
