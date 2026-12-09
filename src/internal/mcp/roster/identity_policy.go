package roster

import (
	"encoding/json"
	"os"
	"strings"
)

// RequiresIdentity reports whether a roster call binds or scopes by the
// caller's own session in a way that must not be guessed. Only registerPeer
// does, and only when it is not handed an explicit session_id: it then binds
// the caller's session. The other tools are reads, or take the session as an
// explicit argument (roster_bindSession).
func RequiresIdentity(name string, args map[string]interface{}) bool {
	if name != MCPToolRegisterPeer {
		return false
	}
	v, _ := args["session_id"].(string)
	return strings.TrimSpace(v) == ""
}

// ErrIdentityRequired is the loud answer to an unattributable registerPeer.
func ErrIdentityRequired(name string) *CallError {
	return &CallError{Code: -32001, Message: name +
		": cannot identify the calling session. Roster is now served over HTTP by hookd; re-run teamster-install " +
		"so the roster MCP server is registered as http://<hub>/mcp/roster, then restart this Claude Code session " +
		"(MCP servers are loaded at session start). Or pass session_id explicitly."}
}

// CheckStdioIdentity gates a tools/call on the stdio roster-mcp. Codex names
// itself per call; an explicit _meta.session_id is trusted; anything else
// that RequiresIdentity is refused.
func CheckStdioIdentity(rawParams json.RawMessage) *CallError {
	var p callParams
	if err := json.Unmarshal(rawParams, &p); err != nil || !RequiresIdentity(p.Name, p.Arguments) {
		return nil
	}
	if p.Meta.SessionID != "" || (p.Meta.CodexTurn != nil && p.Meta.CodexTurn.SessionID != "") {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TEAMSTER_RUNTIME")), "codex") {
		return nil
	}
	return ErrIdentityRequired(p.Name)
}
