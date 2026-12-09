package hook

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Agent tool spawn outcomes, from the PostToolUse tool_response. Claude Code
// 2.1.319 returns {"status":"teammate_spawned","name":...} for an Agent-Teams
// teammate and {"status":"async_launched","agentId":...} for a subagent it
// starts asynchronously (whose SubagentStart can arrive after this PostToolUse).
const (
	AgentSpawnTeammate = "teammate_spawned"
	AgentSpawnAsync    = "async_launched"
)

var agentIDLine = regexp.MustCompile(`(?m)^agentId:\s*([A-Za-z0-9_-]{1,64})`)

// agentSpawnOutcome extracts the spawn status and, for an async subagent, its
// agent_id from an Agent PostToolUse tool_response. hookd strips
// tool_response, so the client forwards just these two small values; hookd
// uses them to retire or bind the spawn's name entry. Unknown shapes yield "".
func agentSpawnOutcome(resp interface{}) (status, agentID string) {
	switch r := resp.(type) {
	case map[string]interface{}:
		status, _ = r["status"].(string)
		if status == AgentSpawnAsync {
			agentID, _ = r["agentId"].(string)
			if agentID == "" {
				agentID, _ = r["agent_id"].(string)
			}
		}
	case string:
		var m map[string]interface{}
		if json.Unmarshal([]byte(r), &m) == nil {
			return agentSpawnOutcome(m)
		}
		switch {
		case strings.HasPrefix(r, "Spawned successfully."):
			status = AgentSpawnTeammate
		case strings.HasPrefix(r, "Async agent launched successfully."):
			status = AgentSpawnAsync
			if m := agentIDLine.FindStringSubmatch(r); m != nil {
				agentID = m[1]
			}
		}
	case []interface{}:
		for _, b := range r {
			if blk, ok := b.(map[string]interface{}); ok {
				if t, _ := blk["text"].(string); t != "" {
					if s, id := agentSpawnOutcome(t); s != "" {
						return s, id
					}
				}
			}
		}
	}
	if status != AgentSpawnTeammate && status != AgentSpawnAsync {
		return "", ""
	}
	if len(agentID) > 64 || strings.ContainsAny(agentID, "/\\ ") {
		agentID = ""
	}
	return status, agentID
}
