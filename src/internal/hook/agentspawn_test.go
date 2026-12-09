package hook

import "testing"

func TestAgentSpawnOutcome(t *testing.T) {
	cases := []struct {
		name       string
		resp       interface{}
		wantStatus string
		wantID     string
	}{
		{"structured async", map[string]interface{}{"status": "async_launched", "agentId": "a91051db4fbb04b8e"}, AgentSpawnAsync, "a91051db4fbb04b8e"},
		{"structured teammate", map[string]interface{}{"status": "teammate_spawned", "agentId": "store@session-177c506e", "name": "store"}, AgentSpawnTeammate, ""},
		{"json string", `{"status":"async_launched","agentId":"aX1"}`, AgentSpawnAsync, "aX1"},
		{"text async", "Async agent launched successfully. (internal)\nagentId: a92e71539a578909c (internal ID)", AgentSpawnAsync, "a92e71539a578909c"},
		{"text teammate", "Spawned successfully. (internal)\nagent_id: store@session-177c506e\nname: store", AgentSpawnTeammate, ""},
		{"content blocks", []interface{}{map[string]interface{}{"type": "text", "text": "Async agent launched successfully.\nagentId: aB2"}}, AgentSpawnAsync, "aB2"},
		{"sync result", map[string]interface{}{"status": "completed", "content": "done"}, "", ""},
		{"unknown", 42, "", ""},
	}
	for _, c := range cases {
		st, id := agentSpawnOutcome(c.resp)
		if st != c.wantStatus || id != c.wantID {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, st, id, c.wantStatus, c.wantID)
		}
	}
}
