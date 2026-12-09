package main

import (
	"encoding/json"
	"time"

	"github.com/muesli/termenv"

	"github.com/bmjdotnet/teamster/internal/display"
)

var fixtureNow = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

func fixtureCtx(p termenv.Profile) detailCtx {
	return detailCtx{now: fixtureNow, profile: p, nick: [3]int{120, 200, 140}, hasNick: true}
}

const leadEngineJSON = `{"source":"engine","measured_at":"2026-11-23T11:59:56Z","window":1000000,"total_tokens":60530,
"categories":[
{"name":"messages","tokens":27391,"kind":"used","children_source":"transcript","children_measured_at":"2026-11-23T11:59:50Z","children":[
 {"name":"tool_results","tokens":18445,"kind":"used"},{"name":"memory_reminders","tokens":3224,"kind":"used"},
 {"name":"user_input","tokens":2427,"kind":"used"},{"name":"tool_calls","tokens":1010,"kind":"used"},
 {"name":"thinking","tokens":816,"kind":"used"},{"name":"assistant_text","tokens":781,"kind":"used"},
 {"name":"tool_additions","tokens":688,"kind":"used"}]},
{"name":"system_tools","tokens":20431,"kind":"used"},{"name":"skills","tokens":6097,"kind":"used"},
{"name":"system_prompt","tokens":3068,"kind":"used"},{"name":"memory_files","tokens":2626,"kind":"used"},
{"name":"mcp_server_instructions","tokens":658,"kind":"used"},{"name":"mcp_tools","tokens":214,"kind":"used"},
{"name":"custom_agents","tokens":45,"kind":"used"},
{"name":"autocompact_buffer","tokens":33000,"kind":"buffer"},
{"name":"free","tokens":906470,"kind":"free"},
{"name":"system_tools_deferred","tokens":29796,"kind":"deferred"},
{"name":"mcp_tools_deferred","tokens":28749,"kind":"deferred"}]}`

const teammateTranscriptJSON = `{"source":"transcript","method":"transcript-v1","measured_at":"2026-11-23T11:59:30Z","window":200000,
"total_tokens":60400,"total_basis":"mod","chars_per_token":2.61,"accuracy_pct":0.7,"cc_version":"2.1.330",
"categories":[{"name":"tool_results","tokens":21004,"kind":"used"},{"name":"system_prompt","tokens":9120,"kind":"used"},
{"name":"builtin_tools","tokens":8800,"kind":"used"},{"name":"assistant_text","tokens":6400,"kind":"used"},
{"name":"user_input","tokens":5200,"kind":"used"},{"name":"thinking","tokens":4100,"kind":"used"},
{"name":"tool_calls","tokens":3900,"kind":"used"},{"name":"memory_reminders","tokens":1876,"kind":"used"},
{"name":"free","tokens":139600,"kind":"free"}]}`

const manyToolsJSON = `{"mcp__activity__reportActivity":41,"Read":33,"Bash":27,"Edit":12,"mcp__wms__wms_claimWorkUnit":4,
"Agent":3,"Grep":9,"Write":7,"mcp__claude_ai_Google_Drive__search_files":2,"mcp__plugin_teamster_wms__wms_setFocus":5,
"Glob":6,"WebFetch":1,"mcp__mailbox__mailbox_checkin":8,"mcp__mailbox__mailbox_queue":8}`

func strp(s string) *string { return &s }

func leadSnapshot() *Snapshot {
	rid := "6357d80b-e636-4f2a-9b1c-0a1b2c3d4e5f"
	ts := "2026-11-23T11:59:56Z"
	parent := "06a8f6be-8a46-4b3d-8e11-aabbccddeeff"
	s := &Snapshot{
		Agent: Agent{
			RosterID: &rid, Host: "chunk", SessionID: "70ed6005-306b-4c11-9d22-112233445566", AgentName: "",
			Runtime: "claude_code", Model: "claude-fable-5-2", TeamName: "transcriber", Relationship: "lead",
			ParentRef: &parent, Liveness: "live", SessionCostUSD: 0.06, SessionTotalCostUSD: 12.4,
			PressureLevel: "ok", CollectorStatus: "fresh", TokensInTotal: 6, TokensOutTotal: 973, ToolCallsTotal: 130,
			CurrentFocus: "Phase 2 transcript breakdown", ContextFillPct: 0.0605, ContextSource: "mod", ContextReportedAt: &ts,
		},
		ContextWindowTokens: 1_000_000, ContextTokensUsed: 60_530, ContextTokensFree: 906_470,
		LongContextActive:  true,
		CompositionJSON:    strp(`{"text_pct":0.13,"tool_use_pct":0.24,"thinking_pct":0.54,"reading_pct":0.09}`),
		ToolCallCountsJSON: strp(manyToolsJSON), ToolCountsScope: "agent",
		StatuslineJSON:   strp(`{"input_tokens":6,"cache_read_input_tokens":60400,"cache_creation_input_tokens":86,"output_tokens":302,"zero":0,"nested":{"a":1}}`),
		ContextBreakdown: json.RawMessage(leadEngineJSON),
	}
	return s
}

func teammateSnapshot() *Snapshot {
	rid := "tx2-roster-id-0000-1111-2222"
	ts := "2026-11-23T11:59:57Z"
	parent := "06a8f6be-8a46-4b3d-8e11-aabbccddeeff"
	return &Snapshot{
		Agent: Agent{
			RosterID: &rid, Host: "chunk", SessionID: "70ed6005-306b-4c11-9d22-112233445566", AgentName: "@tx2",
			Runtime: "claude_code", Model: "claude-haiku-5-5", TeamName: "transcriber", Relationship: "teammate",
			ParentRef: &parent, Liveness: "idle", SessionCostUSD: 0.06, PressureLevel: "ok", CollectorStatus: "fresh",
			TokensInTotal: 6, TokensOutTotal: 973, ToolCallsTotal: 2, ContextFillPct: 0.302, ContextSource: "mod", ContextReportedAt: &ts,
		},
		ContextWindowTokens: 200_000, ContextTokensUsed: 60_400, ContextTokensFree: 139_600,
		ToolCallCountsJSON: strp(`{"Read":1,"Bash":1}`), ToolCountsScope: "host",
		StatuslineJSON:   strp(`{"status":"working"}`),
		ContextBreakdown: json.RawMessage(teammateTranscriptJSON),
	}
}

func inputFor(s *Snapshot) detailInput {
	row := s.Agent
	rid := ""
	if row.RosterID != nil {
		rid = *row.RosterID
	}
	return detailInput{row: &row, rosterID: rid, snap: s}
}

func plain(lines []string) string {
	out := ""
	for _, l := range lines {
		out += stripANSIForTest(l) + "\n"
	}
	return out
}

func stripANSIForTest(s string) string { return display.StripANSI(s) }
