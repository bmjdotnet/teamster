// Package toolgrants is the single declared source for which Teamster MCP
// servers and tools exist, which of them each agent role must be able to
// call, and the Claude Code permission patterns that make them callable
// without a prompt. The installer writes its permission allow-list from it,
// and the grant-matrix tests check every shipped surface (plugin agent
// allow-lists, settings.json, remote-setup.sh, the sweep unit, Codex
// config) against it. Literals only, so importing it costs nothing.
package toolgrants

import "strings"

// ClaudeServers are the MCP servers a Claude Code install registers, in
// both hub and client mode. Every one gets an mcp__<server>__* allow entry.
var ClaudeServers = []string{"activity", "wms", "roster", "health", "mailbox"}

// HubHTTPServers are the ClaudeServers the hub installer registers over
// HTTP through hookd; activity stays stdio there.
var HubHTTPServers = []string{"mailbox", "wms", "roster", "health"}

// CodexServers are the MCP servers Codex registers, in hub and client mode:
// all of them, so a Codex session can use every Teamster tool.
var CodexServers = []string{"activity", "wms", "roster", "health", "mailbox"}

// AllMCPTools is the full mcp__<server>__<tool> wire-name list for
// Teamster's five native MCP servers. Cross-check against each server's
// tool switch (internal/mcp/{wms,activity,roster,health,mailbox}) when a
// tool is added, renamed, or removed.
var AllMCPTools = []string{
	// WMS (43)
	"mcp__wms__wms_addDependency",
	"mcp__wms__wms_addOutcomeParent",
	"mcp__wms__wms_addRelation",
	"mcp__wms__wms_assignWorkUnit",
	"mcp__wms__wms_claimWorkUnit",
	"mcp__wms__wms_classifyEntity",
	"mcp__wms__wms_createOutcome",
	"mcp__wms__wms_createWorkUnit",
	"mcp__wms__wms_defineTag",
	"mcp__wms__wms_deliverResult",
	"mcp__wms__wms_describeTag",
	"mcp__wms__wms_getEntityTags",
	"mcp__wms__wms_getFocus",
	"mcp__wms__wms_getHistory",
	"mcp__wms__wms_getOutcome",
	"mcp__wms__wms_getTimeline",
	"mcp__wms__wms_getWorkUnit",
	"mcp__wms__wms_listBlockers",
	"mcp__wms__wms_listDeliverables",
	"mcp__wms__wms_listDependents",
	"mcp__wms__wms_listOutcomes",
	"mcp__wms__wms_listRelated",
	"mcp__wms__wms_listRelationKinds",
	"mcp__wms__wms_listRelations",
	"mcp__wms__wms_listTags",
	"mcp__wms__wms_listWorkUnits",
	"mcp__wms__wms_removeDependency",
	"mcp__wms__wms_removeOutcomeParent",
	"mcp__wms__wms_removeRelation",
	"mcp__wms__wms_renameOutcome",
	"mcp__wms__wms_renameWorkUnit",
	"mcp__wms__wms_retireTag",
	"mcp__wms__wms_rollbackTags",
	"mcp__wms__wms_search",
	"mcp__wms__wms_setFocus",
	"mcp__wms__wms_setPhase",
	"mcp__wms__wms_snapshotEntityTags",
	"mcp__wms__wms_tagEntity",
	"mcp__wms__wms_untagEntity",
	"mcp__wms__wms_unretireTag",
	"mcp__wms__wms_updateOutcomeStatus",
	"mcp__wms__wms_updateStatus",
	"mcp__wms__wms_updateWorkUnitStatus",

	// Activity (4)
	"mcp__activity__reportActivity",
	"mcp__activity__setOverallIntent",
	"mcp__activity__completeActivity",
	"mcp__activity__setMode",

	// Roster (7)
	"mcp__roster__roster_listAgents",
	"mcp__roster__roster_getAgent",
	"mcp__roster__roster_resolveId",
	"mcp__roster__registerPeer",
	"mcp__roster__verifyToken",
	"mcp__roster__roster_bindSession",
	"mcp__roster__getRosterEntry",

	// Health (4)
	"mcp__health__health_listAgents",
	"mcp__health__health_getAgentSnapshot",
	"mcp__health__health_getTeamSummary",
	"mcp__health__health_getPressureAlerts",

	// Mailbox (5)
	"mcp__mailbox__mailbox_queue",
	"mcp__mailbox__mailbox_checkin",
	"mcp__mailbox__mailbox_depth",
	"mcp__mailbox__mailbox_inspect",
	"mcp__mailbox__mailbox_history",
}

// TeammateTools must appear in every plugin agent's tools: allow-list (an
// agent with no list inherits everything). Sources: teammate-guide.md
// (claim/deliver/focus, the mailbox loop incl. depth-before-queue and
// history for lost mail, SendMessage pokes) and the installed CLAUDE.md
// block (activity reporting every turn). ToolSearch is needed because MCP
// tools are deferred; without it a listed MCP tool still cannot be called.
var TeammateTools = []string{
	"SendMessage",
	"ToolSearch",
	"mcp__wms__wms_claimWorkUnit",
	"mcp__wms__wms_deliverResult",
	"mcp__wms__wms_setFocus",
	"mcp__mailbox__mailbox_queue",
	"mcp__mailbox__mailbox_checkin",
	"mcp__mailbox__mailbox_depth",
	"mcp__mailbox__mailbox_history",
	"mcp__activity__reportActivity",
	"mcp__activity__setOverallIntent",
	"mcp__activity__completeActivity",
}

// ReadOnlyAgents are the plugin agents (skel/lib/plugin/agents/<name>.md)
// that inherit every tool but must deny EditTools, so they stay read-only
// without an allow-list that can drift behind the protocol.
var ReadOnlyAgents = []string{"reviewer", "scout"}

// EditTools are the file-editing tools a read-only agent's disallowedTools
// must name.
var EditTools = []string{"Edit", "Write", "NotebookEdit"}

// ClaudePermissionPatterns are the permissions.allow MCP entries a Claude
// Code install writes: one wildcard per registered server.
func ClaudePermissionPatterns() []string {
	out := make([]string, 0, len(ClaudeServers))
	for _, s := range ClaudeServers {
		out = append(out, "mcp__"+s+"__*")
	}
	return out
}

// Server returns the server segment of an mcp__<server>__<tool> name, or
// "" for a non-MCP tool name.
func Server(tool string) string {
	rest, ok := strings.CutPrefix(tool, "mcp__")
	if !ok {
		return ""
	}
	s, _, _ := strings.Cut(rest, "__")
	return s
}

// WireName maps a bare tool name as the protocol docs write it
// (wms_claimWorkUnit, registerPeer, mailbox_checkin) to its wire name, or
// "" if no Teamster MCP tool has that name.
func WireName(bare string) string {
	for _, t := range AllMCPTools {
		if strings.HasSuffix(t, "__"+bare) {
			return t
		}
	}
	return ""
}
