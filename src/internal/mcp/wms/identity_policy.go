package wms

import "encoding/json"

// readOnlyTools are the WMS tools that change nothing, so they run whether or
// not the caller could be identified. Every other tool, including any tool
// added later without a decision here, writes state attributed to a session
// and agent and must come from an identified caller.
var readOnlyTools = map[string]bool{
	"wms_getEntityTags":     true,
	"wms_getFocus":          true,
	"wms_getHistory":        true,
	"wms_getOutcome":        true,
	"wms_getTimeline":       true,
	"wms_getWorkUnit":       true,
	"wms_listBlockers":      true,
	"wms_listDeliverables":  true,
	"wms_listDependents":    true,
	"wms_listOutcomes":      true,
	"wms_listRelated":       true,
	"wms_listRelationKinds": true,
	"wms_listRelations":     true,
	"wms_listTags":          true,
	"wms_listWorkUnits":     true,
	"wms_search":            true,
}

// RequiresIdentity reports whether a call to the named tool must come from an
// identified caller. Unknown tool names answer false and are left to the
// dispatcher's own default case.
func RequiresIdentity(name string) bool {
	name = canonicalToolName(name)
	return toolDef(name) != nil && !readOnlyTools[name]
}

// ErrIdentityRequired is the loud answer to a mutating call whose caller could
// not be identified. It replaces a guess from ~/.claude/current-session-id,
// which every Claude process on the host rewrites, so under concurrent
// sessions the guess named whichever session wrote last.
func ErrIdentityRequired(name string) *CallError {
	return &CallError{Code: -32001, Message: canonicalToolName(name) +
		": cannot identify the calling session. WMS is now served over HTTP by hookd; " +
		"re-run teamster-install so the wms MCP server is registered as http://<hub>/mcp/wms instead of the stdio wms-mcp binary, " +
		"then restart this Claude Code session (MCP servers are loaded at session start)"}
}

// CheckStdioIdentity gates a tools/call arriving on the stdio wms-mcp binary.
// Codex identifies itself per call (turn metadata) and an explicit
// _meta.session_id is trusted, so both pass; so does a read-only tool. A
// mutating call from Claude Code or an unrecognised client has no per-call
// identity on this transport and is refused.
func CheckStdioIdentity(rawParams json.RawMessage) *CallError {
	var p struct {
		Name string `json:"name"`
		Meta Meta   `json:"_meta"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil || !RequiresIdentity(p.Name) {
		return nil
	}
	if p.Meta.SessionID != "" || (p.Meta.CodexTurn != nil && p.Meta.CodexTurn.SessionID != "") {
		return nil
	}
	if runtimeTag(&p.Meta) == "codex" {
		return nil
	}
	return ErrIdentityRequired(p.Name)
}
