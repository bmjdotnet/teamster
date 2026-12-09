package wms

import (
	"encoding/json"
	"testing"
)

func TestReadOnlyTools_AreRealTools(t *testing.T) {
	for name := range readOnlyTools {
		if toolDef(name) == nil {
			t.Errorf("readOnlyTools lists %q, which is not in ToolDefs", name)
		}
	}
	mutating := 0
	for _, d := range ToolDefs {
		if RequiresIdentity(d["name"].(string)) {
			mutating++
		}
	}
	if mutating == 0 {
		t.Fatal("no tool requires identity; the gate would guard nothing")
	}
	for _, n := range []string{"wms_claimWorkUnit", "wms.claimWorkUnit", "wms_setFocus", "wms_createWorkUnit", "wms_updateWorkUnitStatus", "wms_deliverResult", "wms_tagEntity"} {
		if !RequiresIdentity(n) {
			t.Errorf("RequiresIdentity(%q) = false, want true", n)
		}
	}
	if RequiresIdentity("wms_listWorkUnits") || RequiresIdentity("no_such_tool") {
		t.Error("read-only and unknown tools must not require identity")
	}
}

func stdioParams(t *testing.T, name string, meta map[string]interface{}) json.RawMessage {
	t.Helper()
	m := map[string]interface{}{"name": name, "arguments": map[string]interface{}{"id": "wu-1"}}
	if meta != nil {
		m["_meta"] = meta
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCheckStdioIdentity(t *testing.T) {
	resetConnectionState(t)
	toolUse := map[string]interface{}{"claudecode/toolUseId": "toolu_1"}
	codexTurn := map[string]interface{}{"x-codex-turn-metadata": map[string]interface{}{"session_id": "019f-codex"}}
	cases := []struct {
		name    string
		client  string
		runtime string
		tool    string
		meta    map[string]interface{}
		refused bool
	}{
		{"claude code mutating, toolUseId only", claudeCodeClientName, "", "wms_claimWorkUnit", toolUse, true},
		{"legacy no-clientInfo mutating", "", "", "wms_setFocus", nil, true},
		{"third-party client mutating", "mcp-inspector", "", "wms_createWorkUnit", nil, true},
		{"claude code read-only", claudeCodeClientName, "", "wms_listWorkUnits", toolUse, false},
		{"explicit session id", claudeCodeClientName, "", "wms_claimWorkUnit", map[string]interface{}{"session_id": "s-1"}, false},
		{"codex turn metadata", codexClientName, "", "wms_claimWorkUnit", codexTurn, false},
		{"codex without turn metadata", codexClientName, "", "wms_claimWorkUnit", nil, false},
		{"TEAMSTER_RUNTIME=codex", claudeCodeClientName, "codex", "wms_claimWorkUnit", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ConnectionClientName = tc.client
			t.Setenv("TEAMSTER_RUNTIME", tc.runtime)
			ce := CheckStdioIdentity(stdioParams(t, tc.tool, tc.meta))
			if (ce != nil) != tc.refused {
				t.Fatalf("refused = %v (%v), want %v", ce != nil, ce, tc.refused)
			}
			if ce != nil && ce.Code != -32001 {
				t.Fatalf("code = %d, want -32001", ce.Code)
			}
		})
	}
}
