package server

import (
	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/store"
)

const (
	BackendLead      = store.BackendLead
	BackendInProcess = store.BackendInProcess
	BackendPane      = store.BackendPane
	BackendSubagent  = store.BackendSubagent
	BackendUnknown   = store.BackendUnknown
)

type AgentIdentity struct {
	AgentName    string
	Relationship string
	Backend      string
	ParentAgent  string
	Source       string
}

func resolveIdentity(event hook.HookEvent, data map[string]interface{}) AgentIdentity {
	agentType := event.AgentType
	spawnerType, _ := data["_spawner_type"].(string)
	parentSID, _ := data["_parent_session_id"].(string)

	if spawnerType != "" {
		return AgentIdentity{
			AgentName:    resolvedAgentName(data, agentType),
			Relationship: "subagent",
			Backend:      BackendSubagent,
			ParentAgent:  agentNameFor(spawnerType),
			Source:       "heuristic",
		}
	}
	if src, _ := data["_agent_name_src"].(string); src == "argv" && parentSID != "" && parentSID != event.SessionID {
		// A pane teammate's main thread, vouched by the hook client's argv
		// walk. Checked before the lead rule because Stop/TeammateIdle
		// payloads need not carry agent_type.
		return AgentIdentity{
			AgentName:    resolvedAgentName(data, agentType),
			Relationship: "teammate",
			Backend:      BackendPane,
			Source:       "argv",
		}
	}
	if agentType == "" {
		return AgentIdentity{
			Relationship: "lead",
			Backend:      BackendLead,
			Source:       "heuristic",
		}
	}
	if parentSID != "" && parentSID != event.SessionID {
		return AgentIdentity{
			AgentName:    resolvedAgentName(data, agentType),
			Relationship: "teammate",
			Backend:      BackendPane,
			Source:       "argv",
		}
	}
	return AgentIdentity{
		AgentName:    resolvedAgentName(data, agentType),
		Relationship: "teammate",
		Backend:      BackendInProcess,
		Source:       "heuristic",
	}
}
