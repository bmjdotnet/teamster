package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sub(cmd string) map[string]interface{} {
	return map[string]interface{}{"type": "command", "command": cmd, "refreshInterval": float64(10)}
}

func TestApplySubagentStatusLine_ModUnavailable_Wires(t *testing.T) {
	settings := map[string]interface{}{}
	env := map[string]interface{}{}
	applySubagentStatusLine(settings, env, testStatuslineBin, false)
	if got := settings["subagentStatusLine"].(map[string]interface{})["command"]; got != testStatuslineBin {
		t.Fatalf("command = %v, want %s", got, testStatuslineBin)
	}
	if _, ok := env[subagentChainVar]; ok {
		t.Fatal("no prior command: chain var must stay unset")
	}
}

func TestApplySubagentStatusLine_ModUnavailable_ChainsForeign(t *testing.T) {
	settings := map[string]interface{}{"subagentStatusLine": sub("/opt/op/sub.sh")}
	env := map[string]interface{}{}
	applySubagentStatusLine(settings, env, testStatuslineBin, false)
	if env[subagentChainVar] != "/opt/op/sub.sh" {
		t.Fatalf("chain = %v", env[subagentChainVar])
	}
}

func TestApplySubagentStatusLine_ModAvailable_HealsOursAndRestoresChain(t *testing.T) {
	for _, ours := range []string{testStatuslineBin, "/old/base/lib/scripts/teamster-statusline.sh", "/old/base/lib/scripts/teamster-statusline.py"} {
		settings := map[string]interface{}{"subagentStatusLine": sub(ours)}
		env := map[string]interface{}{subagentChainVar: "/opt/op/sub.sh"}
		applySubagentStatusLine(settings, env, testStatuslineBin, true)
		got, _ := settings["subagentStatusLine"].(map[string]interface{})
		if got["command"] != "/opt/op/sub.sh" || got["type"] != "command" {
			t.Fatalf("%s: restored = %v", ours, got)
		}
		if _, ok := env[subagentChainVar]; ok {
			t.Fatalf("%s: chain var must be deleted after restore", ours)
		}
	}
}

func TestApplySubagentStatusLine_ModAvailable_HealsOursNoChain(t *testing.T) {
	settings := map[string]interface{}{"subagentStatusLine": sub(testStatuslineBin)}
	env := map[string]interface{}{}
	applySubagentStatusLine(settings, env, testStatuslineBin, true)
	if _, ok := settings["subagentStatusLine"]; ok {
		t.Fatal("our entry must be removed")
	}
}

func TestApplySubagentStatusLine_ModAvailable_NeverTouchesForeign(t *testing.T) {
	settings := map[string]interface{}{"subagentStatusLine": sub("/opt/op/own.sh")}
	env := map[string]interface{}{subagentChainVar: "/opt/op/stale.sh"}
	applySubagentStatusLine(settings, env, testStatuslineBin, true)
	if got := settings["subagentStatusLine"].(map[string]interface{})["command"]; got != "/opt/op/own.sh" {
		t.Fatalf("foreign command changed to %v", got)
	}
	if env[subagentChainVar] != "/opt/op/stale.sh" {
		t.Fatal("chain var must be untouched when a foreign command is present")
	}
}

func TestApplySubagentStatusLine_ModAvailable_NothingToDo(t *testing.T) {
	settings := map[string]interface{}{}
	env := map[string]interface{}{}
	applySubagentStatusLine(settings, env, testStatuslineBin, true)
	if len(settings) != 0 || len(env) != 0 {
		t.Fatalf("expected no-op, got %v %v", settings, env)
	}
}

func TestModAvailable(t *testing.T) {
	cases := map[string]bool{
		`{"mod":"shipped"}`:     true,
		`{"mod":"withheld"}`:    false,
		`{"mod":"not-shipped"}`: false,
		`not json`:              false,
		`{}`:                    false,
	}
	for body, want := range cases {
		dir := t.TempDir()
		os.MkdirAll(filepath.Join(dir, "lib"), 0o755)
		os.WriteFile(filepath.Join(dir, modStatusRel), []byte(body), 0o644)
		if got := modAvailable(dir); got != want {
			t.Errorf("%s: got %v want %v", body, got, want)
		}
	}
	if modAvailable(t.TempDir()) {
		t.Error("missing marker must read as unavailable")
	}
}

func TestApplyHostName(t *testing.T) {
	env := map[string]interface{}{}
	applyHostName(env)
	want, _ := os.Hostname()
	if v, _ := env["TEAMSTER_HOST"].(string); v != shortHost(want) {
		t.Fatalf("TEAMSTER_HOST = %v, want %q", env["TEAMSTER_HOST"], shortHost(want))
	}
	env = map[string]interface{}{"TEAMSTER_HOST": "custom"}
	applyHostName(env)
	if env["TEAMSTER_HOST"] != "custom" {
		t.Fatal("existing value must be preserved")
	}
	if shortHost("a.b.c") != "a" || shortHost("plain") != "plain" {
		t.Fatal("shortHost")
	}
}

func TestMergeSettings_HealsAndBacksUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	os.WriteFile(path, []byte(`{"subagentStatusLine":{"type":"command","command":"`+testStatuslineBin+`"},"env":{"TEAMSTER_SUBAGENT_STATUSLINE_CHAIN":"/opt/op/sub.sh"}}`), 0o600)
	if err := mergeSettings(path, "/opt/teamster/bin/teamster", testStatuslineBin, "http://localhost:9125/event", dir+"/var", 9125, nil, domainConfig{}, modeConfig{}, portConfig{}, true); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	s := string(data)
	if !strings.Contains(s, `"/opt/op/sub.sh"`) || strings.Contains(s, "TEAMSTER_SUBAGENT_STATUSLINE_CHAIN") || !strings.Contains(s, "TEAMSTER_HOST") {
		t.Fatalf("unexpected settings: %s", s)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "settings.json*"))
	if len(matches) < 2 {
		t.Fatalf("expected a backup next to settings.json, got %v", matches)
	}
}
