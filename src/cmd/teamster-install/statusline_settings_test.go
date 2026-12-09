package main

import "testing"

const testStatuslineBin = "/opt/teamster/lib/scripts/teamster-statusline.py"

func TestApplyStatusLine_NoExisting_WritesTeamsterScript(t *testing.T) {
	settings := map[string]interface{}{}
	env := map[string]interface{}{}

	applyStatusLine(settings, env, "statusLine", testStatuslineBin, "TEAMSTER_STATUSLINE_CHAIN")

	sl, _ := settings["statusLine"].(map[string]interface{})
	if sl["command"] != testStatuslineBin {
		t.Fatalf("command = %v, want %s", sl["command"], testStatuslineBin)
	}
	if _, chained := env["TEAMSTER_STATUSLINE_CHAIN"]; chained {
		t.Fatal("no prior command existed — chain var should not be set")
	}
}

func TestApplyStatusLine_ExistingForeignCommand_ChainsIt(t *testing.T) {
	settings := map[string]interface{}{
		"statusLine": map[string]interface{}{
			"type":            "command",
			"command":         "/opt/other-tool/statusline.sh",
			"refreshInterval": float64(10),
		},
	}
	env := map[string]interface{}{}

	applyStatusLine(settings, env, "statusLine", testStatuslineBin, "TEAMSTER_STATUSLINE_CHAIN")

	if env["TEAMSTER_STATUSLINE_CHAIN"] != "/opt/other-tool/statusline.sh" {
		t.Fatalf("chain var = %v, want the operator's original command", env["TEAMSTER_STATUSLINE_CHAIN"])
	}
	sl, _ := settings["statusLine"].(map[string]interface{})
	if sl["command"] != testStatuslineBin {
		t.Fatalf("command = %v, want %s (must be replaced, not left as the original)", sl["command"], testStatuslineBin)
	}
}

func TestApplyStatusLine_AlreadyTeamsterScript_Idempotent(t *testing.T) {
	settings := map[string]interface{}{
		"statusLine": map[string]interface{}{
			"type":            "command",
			"command":         testStatuslineBin,
			"refreshInterval": float64(10),
		},
	}
	env := map[string]interface{}{}

	applyStatusLine(settings, env, "statusLine", testStatuslineBin, "TEAMSTER_STATUSLINE_CHAIN")

	if _, chained := env["TEAMSTER_STATUSLINE_CHAIN"]; chained {
		t.Fatal("re-running over our own script must not manufacture a chain var pointing at itself")
	}
	sl, _ := settings["statusLine"].(map[string]interface{})
	if sl["command"] != testStatuslineBin {
		t.Fatalf("command = %v, want %s", sl["command"], testStatuslineBin)
	}
}

func TestIsTeamsterStatusline(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{testStatuslineBin, true},
		{"/some/other/basedir/lib/scripts/teamster-statusline.sh", true},
		{"/some/other/basedir/lib/scripts/teamster-statusline.py", true},
		{"/opt/other-tool/statusline.sh", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isTeamsterStatusline(tc.cmd, testStatuslineBin); got != tc.want {
			t.Errorf("isTeamsterStatusline(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

// An install made before the Python port has the .sh wired. Re-running the
// installer must read that as ours: rewire to the .py and leave the chain
// variable alone. If it read as the operator's command it would be saved into
// the chain variable and the new script would chain to the old shell script.
func TestApplyStatusLine_PreviousInstallsShellScriptIsOursNotAChain(t *testing.T) {
	old := "/opt/teamster/lib/scripts/teamster-statusline.sh"
	settings := map[string]interface{}{
		"statusLine": map[string]interface{}{"type": "command", "command": old},
	}
	env := map[string]interface{}{"TEAMSTER_STATUSLINE_CHAIN": "/opt/other-tool/statusline.sh"}
	applyStatusLine(settings, env, "statusLine", testStatuslineBin, "TEAMSTER_STATUSLINE_CHAIN")
	if got := settings["statusLine"].(map[string]interface{})["command"]; got != testStatuslineBin {
		t.Fatalf("command = %v, want the .py %s", got, testStatuslineBin)
	}
	if env["TEAMSTER_STATUSLINE_CHAIN"] != "/opt/other-tool/statusline.sh" {
		t.Fatalf("chain var changed to %v; the old .sh was mistaken for the operator's command", env["TEAMSTER_STATUSLINE_CHAIN"])
	}
}
