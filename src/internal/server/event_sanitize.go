package server

import (
	"strings"

	"github.com/bmjdotnet/teamster/internal/agenthealth/sanitize"
	"github.com/bmjdotnet/teamster/internal/hook"
)

// Caps for identity-bearing strings: agent_roster.agent_name/gauge agent_name are
// VARCHAR(64), session ids 64, host 128; tag labels are a few characters.
const (
	maxEventNameLen = 64
	maxEventHostLen = 128
	maxEventTagLen  = 16
)

// eventIdentityFields are the top-level payload fields that name an agent,
// session, host or model, or label a record, with the byte cap each gets.
var eventIdentityFields = map[string]int{
	"_agent_name": maxEventNameLen, "agent_name": maxEventNameLen, "agent_type": maxEventNameLen, "teammate_name": maxEventNameLen,
	"team_name": maxEventNameLen, "_team": maxEventNameLen, "team": maxEventNameLen, "_spawner_type": maxEventNameLen, "_agent_name_src": maxEventNameLen,
	"agent_id": maxEventNameLen, "_agent_id": maxEventNameLen,
	"session_id": maxEventNameLen, "_parent_session_id": maxEventNameLen, "_session_root": maxEventNameLen, "session_root": maxEventNameLen,
	"_host": maxEventHostLen, "host": maxEventHostLen,
	"_model": maxEventHostLen, "model": maxEventHostLen,
	"hook_event_name": maxEventNameLen, "tool_name": 128,
	"_tool_tag": maxEventTagLen, "tag": maxEventTagLen,
}

// eventDisplayFields are free text shown in the feed and dashboard: control
// characters and invalid UTF-8 are removed, length is left to the existing rules.
var eventDisplayFields = []string{"_tool_display", "display", "_focus", "focus", "_thought", "_done", "_warn_msg", "_bash_cmd", "bash_cmd", "_file", "file", "warn_msg"}

// sanitizeEvent removes terminal control characters (ESC/BEL/OSC carriers, C0, DEL,
// C1) and invalid UTF-8 from every free-text field of an /event payload, and caps
// the identity-bearing ones, BEFORE anything is registered in the roster or
// written to events.jsonl: a forged `_agent_name` such as "@esc<ESC>]0;x" must
// never become a roster row or a record. It does not change who is trusted: hook
// clients stay trusted by design, this only makes what they send inert.
func sanitizeEvent(event *hook.HookEvent, data map[string]interface{}) {
	for _, f := range []*string{&event.HookEventName, &event.SessionID, &event.ToolName, &event.AgentID, &event.AgentType, &event.TeammateName, &event.TeamName} {
		*f = sanitize.Clip(sanitize.Text(*f), maxEventNameLen)
	}
	for k, max := range eventIdentityFields {
		if v, ok := data[k].(string); ok {
			data[k] = sanitize.Clip(sanitize.Text(v), max)
		}
	}
	for _, k := range eventDisplayFields {
		if v, ok := data[k].(string); ok {
			data[k] = cleanDisplay(v)
		}
	}
}

// displayBreaks turns line breaks and tabs into spaces so a multi-line command or
// thought stays readable ("go test ./... && go vet" stays two words, not glued).
var displayBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

// cleanDisplay is sanitize.Text for display text: \n, \r and \t become spaces
// (like render.CleanLine); every other control character is removed.
func cleanDisplay(s string) string { return sanitize.Text(displayBreaks.Replace(s)) }
