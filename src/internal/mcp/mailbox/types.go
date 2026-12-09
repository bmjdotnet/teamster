package mailbox

import (
	"os"
	"strings"
)

// callParams holds the parsed tools/call params.
type callParams struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
	Meta      meta                   `json:"_meta"`
}

// meta carries request identity from params._meta. Duplicated per MCP package
// to keep each package transport-agnostic and decoupled.
type meta struct {
	SessionID   string         `json:"session_id"`
	SessionRoot string         `json:"session_root"`
	AgentType   string         `json:"agent_type"`
	AgentName   string         `json:"agent_name"`
	AgentID     string         `json:"agent_id"`
	// IdentityVerified is set by hookd, and only when it resolved the caller from
	// a PreToolUse it saw. Absent means the identity was claimed by the client
	// (explicit session_id, Codex turn metadata): the caller is then the
	// UnverifiedName sender, whatever it says about itself.
	IdentityVerified bool `json:"identity_verified"`
	CodexTurn   *codexTurnMeta `json:"x-codex-turn-metadata"`
}

// codexTurnMeta is the subset of Codex's per-turn MCP metadata this package uses.
type codexTurnMeta struct {
	SessionID string `json:"session_id"`
}

// resolveSessionID fills in m.SessionID: Codex turn metadata, then an explicit
// (hookd-injected) _meta.session_id. Never ~/.claude/current-session-id: every
// Claude process on the host rewrites it, so it names whichever session wrote
// last. A caller with neither is refused downstream for want of a session.
func resolveSessionID(m *meta) {
	if m.CodexTurn != nil && m.CodexTurn.SessionID != "" {
		m.SessionID = m.CodexTurn.SessionID
		return
	}
	if m.SessionID == "" && strings.EqualFold(strings.TrimSpace(os.Getenv("TEAMSTER_RUNTIME")), "codex") {
		m.SessionID = "unknown-codex"
	}
}
