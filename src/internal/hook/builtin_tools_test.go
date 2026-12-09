package hook

import (
	"strings"
	"testing"
)

func TestBuiltinToolTagsAndDisplays(t *testing.T) {
	q := []interface{}{map[string]interface{}{"header": "H", "question": "Which one?"}}
	cases := []struct {
		name, tool string
		in         map[string]interface{}
		tag, want  string
	}{
		{"codex v2 spawn", "collaborationspawn_agent", map[string]interface{}{"message": "scan the repo\nthen report", "task_name": "scanner", "model": "gpt-6"}, "TEAM", "Spawning @scanner <gpt-6>: scan the repo"},
		{"codex v1 spawn", "spawn_agent", map[string]interface{}{"message": "do it", "agent_type": "worker"}, "TEAM", "Spawning @worker: do it"},
		{"codex send_message", "collaborationsend_message", map[string]interface{}{"target": "/root/scanner", "message": "hello\nworld"}, "COMM", "@/root/scanner: hello"},
		{"codex followup_task", "collaborationfollowup_task", map[string]interface{}{"target": "/root/scanner", "message": "more"}, "COMM", "@/root/scanner: more"},
		{"codex wait_agent", "collaborationwait_agent", map[string]interface{}{}, "TEAM", "Waiting for agents"},
		{"codex list_agents", "collaborationlist_agents", map[string]interface{}{}, "TEAM", "Listing agents"},
		{"codex interrupt_agent", "collaborationinterrupt_agent", map[string]interface{}{"target": "/root/scanner"}, "TEAM", "Interrupting @/root/scanner"},
		{"codex ask", "request_user_input_async", map[string]interface{}{"questions": q}, " ASK", "Asking: __Which one?__"},
		{"codex view_image", "view_image", map[string]interface{}{"path": `C:\shots\a.png`}, "READ", "Reading __a.png__"},
		{"codex update_plan explanation", "update_plan", map[string]interface{}{"explanation": "re-scoped", "plan": []interface{}{}}, "TASK", "Updating plan: re-scoped"},
		{"codex update_plan steps", "update_plan", map[string]interface{}{"plan": []interface{}{1, 2, 3}}, "TASK", "Updating plan (3 steps)"},
		{"codex write_stdin number", "write_stdin", map[string]interface{}{"session_id": float64(7), "chars": "secret\n"}, "EXEC", "Writing to session 7"},
		{"codex write_stdin string", "write_stdin", map[string]interface{}{"session_id": "abc", "chars": "x"}, "EXEC", "Writing to session abc"},
		{"codex send_message_to_user_async", "send_message_to_user_async", map[string]interface{}{"message": "done\nsee file"}, "COMM", "To user: done"},
		{"codex send_message_to_user_async empty", "send_message_to_user_async", map[string]interface{}{}, "COMM", "Messaging user"},
		{"codex clockcurr_time", "clockcurr_time", map[string]interface{}{}, "READ", "Checking the time"},
		{"codex webrun", "webrun", map[string]interface{}{"search_query": []interface{}{}}, " WEB", "Browsing the web"},
		{"claude Skill", "Skill", map[string]interface{}{"skill": "teamster:start", "args": "x"}, " ACT", "Invoking skill __teamster:start__"},
		{"claude TaskStop", "TaskStop", map[string]interface{}{"task_id": "b12"}, "TASK", "Stopping task b12"},
		{"claude SubagentHandback", "SubagentHandback", map[string]interface{}{"message": "audit done\nsee file"}, "TEAM", "Handing back: audit done"},
	}
	for _, c := range cases {
		d := mkEvent("PreToolUse", c.tool, c.in)
		EnrichRecord(d, nil)
		if d["_tool_tag"] != c.tag || d["_tool_display"] != c.want {
			t.Errorf("%s: tag=%v display=%v, want %q %q", c.name, d["_tool_tag"], d["_tool_display"], c.tag, c.want)
		}
		if strings.Contains(c.name, "write_stdin") && strings.Contains(d["_tool_display"].(string), "secret") {
			t.Errorf("write_stdin must not display chars")
		}
	}
}

func TestSendMessageToUserDisplayRedactsSecrets(t *testing.T) {
	d := mkEvent("PreToolUse", "send_message_to_user_async",
		map[string]interface{}{"message": "set GITHUB_TOKEN=ghp"+"_deadbeef gh pr list"})
	EnrichRecord(d, nil)
	got, _ := d["_tool_display"].(string)
	if strings.Contains(got, "ghp"+"_deadbeef") || !strings.HasPrefix(got, "To user: ") {
		t.Fatalf("display = %q, want secret redacted", got)
	}
}

func TestBuiltinToolsWithMissingFieldsStayTagged(t *testing.T) {
	for tool, tag := range map[string]string{
		"collaborationspawn_agent": "TEAM", "collaborationsend_message": "COMM", "request_user_input_async": " ASK",
		"send_message_to_user_async": "COMM", "clockcurr_time": "READ", "webrun": " WEB",
		"view_image": "READ", "update_plan": "TASK", "write_stdin": "EXEC", "Skill": " ACT", "TaskStop": "TASK",
	} {
		d := mkEvent("PreToolUse", tool, map[string]interface{}{})
		EnrichRecord(d, nil)
		if d["_tool_tag"] != tag {
			t.Errorf("%s with empty input: tag=%v, want %q", tool, d["_tool_tag"], tag)
		}
	}
}

func TestViewImageWithoutPath(t *testing.T) {
	d := mkEvent("PreToolUse", "view_image", map[string]interface{}{})
	EnrichRecord(d, nil)
	if d["_tool_display"] != "Reading image" {
		t.Errorf("display = %v", d["_tool_display"])
	}
}

func TestProcessEventNamelessToolEmitsNothing(t *testing.T) {
	input := map[string]interface{}{"command": "x"}
	ev := HookEvent{HookEventName: "PreToolUse", SessionID: "s-nameless", ToolName: "", ToolInput: input}
	raw := mkEvent("PreToolUse", "", input)
	ProcessEvent(ev, raw, "http://127.0.0.1:9/dead", t.TempDir(), true)
	if _, has := raw["_tool_tag"]; has {
		t.Errorf("nameless tool tagged %v", raw["_tool_tag"])
	}
}

func TestPlumbingAndNamelessToolsEmitNothing(t *testing.T) {
	for _, tool := range []string{"ToolSearch", "tool_search", ""} {
		d := mkEvent("PreToolUse", tool, map[string]interface{}{"query": "x"})
		EnrichRecord(d, nil)
		if _, has := d["_tool_tag"]; has {
			t.Errorf("%q must not be tagged, got %v", tool, d["_tool_tag"])
		}
	}
}
