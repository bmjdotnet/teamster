package hook

import (
	"strings"
	"testing"
)

func TestPowerShellMapsLikeBash(t *testing.T) {
	if TOOL_TAGS["PowerShell"] != TOOL_TAGS["Bash"] || TOOL_TAGS["PowerShell"] != " ACT" {
		t.Fatalf("PowerShell tag = %q, Bash tag = %q", TOOL_TAGS["PowerShell"], TOOL_TAGS["Bash"])
	}
	for _, tool := range []string{"Bash", "PowerShell"} {
		withDesc := mkEvent("PreToolUse", tool, map[string]interface{}{
			"command":     "Get-ChildItem C:\\Users",
			"description": "List users",
		})
		EnrichRecord(withDesc, nil)
		if withDesc["_tool_tag"] != " ACT" || withDesc["_tool_display"] != "List users" ||
			withDesc["_bash_cmd"] != "Get-ChildItem C:\\Users" {
			t.Errorf("%s with description: tag=%v display=%v cmd=%v", tool,
				withDesc["_tool_tag"], withDesc["_tool_display"], withDesc["_bash_cmd"])
		}
		bare := mkEvent("PreToolUse", tool, map[string]interface{}{"command": "$cs=Get-CimInstance Win32_ComputerSystem"})
		EnrichRecord(bare, nil)
		if _, has := bare["_tool_tag"]; has || bare["_bash_cmd"] != "$cs=Get-CimInstance Win32_ComputerSystem" {
			t.Errorf("%s without description: tag=%v cmd=%v", tool, bare["_tool_tag"], bare["_bash_cmd"])
		}
	}
}

func TestIsShellTool(t *testing.T) {
	for name, want := range map[string]bool{"Bash": true, "PowerShell": true, "Monitor": false, "powershell": false, "": false} {
		if got := isShellTool(name); got != want {
			t.Errorf("isShellTool(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestBasenameHandlesWindowsPaths(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\alice\x.go`: "x.go",
		`C:\Users\alice\`:     "alice",
		"/tmp/foo.go":       "foo.go",
		"plain.go":          "plain.go",
		`C:/mixed\path.go`:  "path.go",
	} {
		if got := basename(in); got != want {
			t.Errorf("basename(%q) = %q, want %q", in, got, want)
		}
	}
	data := mkEvent("PreToolUse", "Read", map[string]interface{}{"file_path": `C:\Users\alice\notes.txt`})
	EnrichRecord(data, nil)
	if data["_tool_display"] != "Reading __notes.txt__" {
		t.Errorf("Read display = %v", data["_tool_display"])
	}
}

func TestCodexApplyPatch(t *testing.T) {
	one := "*** Begin Patch\n*** Update File: C:\\repo\\src\\a.go\n@@\n-x\n+y\n*** End Patch"
	two := "*** Begin Patch\n*** Add File: b.txt\n+hi\n*** Delete File: c.txt\n*** End Patch"
	for _, tc := range []struct{ patch, want string }{
		{one, "Editing __a.go__"},
		{two, "Editing __b.txt__ and 1 more"},
		{"garbage", "Patching files"},
	} {
		data := mkEvent("PreToolUse", "apply_patch", map[string]interface{}{"command": tc.patch})
		EnrichRecord(data, nil)
		if data["_tool_tag"] != "EDIT" || data["_tool_display"] != tc.want {
			t.Errorf("apply_patch %q: tag=%v display=%v, want EDIT %q", tc.patch, data["_tool_tag"], data["_tool_display"], tc.want)
		}
	}
}

func TestProcessEventPostToolUseSuppressedForShellTools(t *testing.T) {
	for _, tool := range []string{"Bash", "PowerShell"} {
		input := map[string]interface{}{"command": "echo hi", "description": "Say hi"}
		ev := HookEvent{HookEventName: "PostToolUse", SessionID: "s-" + tool, ToolName: tool, ToolInput: input}
		raw := mkEvent("PostToolUse", tool, input)
		ProcessEvent(ev, raw, "http://127.0.0.1:9/dead", t.TempDir(), true)
		if _, has := raw["_tool_tag"]; has {
			t.Errorf("%s PostToolUse set _tool_tag %v", tool, raw["_tool_tag"])
		}
		if _, has := raw["_bash_cmd"]; has {
			t.Errorf("%s PostToolUse set _bash_cmd", tool)
		}
	}
}

func TestCodexShellWithoutDescriptionGetsActTag(t *testing.T) {
	cmd := "hostname\nGet-CimInstance Win32_ComputerSystem"
	codex := mkEvent("PreToolUse", "Bash", map[string]interface{}{"command": cmd})
	codex["_runtime"] = "codex"
	EnrichRecord(codex, nil)
	if codex["_tool_tag"] != " ACT" || codex["_tool_display"] != "hostname" || codex["_bash_cmd"] != cmd {
		t.Errorf("codex: tag=%v display=%v cmd=%v", codex["_tool_tag"], codex["_tool_display"], codex["_bash_cmd"])
	}

	long := mkEvent("PreToolUse", "Bash", map[string]interface{}{"command": "\n\n  " + strings.Repeat("x", 300)})
	long["_runtime"] = "codex"
	EnrichRecord(long, nil)
	if d, _ := long["_tool_display"].(string); d != strings.Repeat("x", 120)+"..." {
		t.Errorf("long display = %q", d)
	}

	claude := mkEvent("PreToolUse", "Bash", map[string]interface{}{"command": cmd})
	EnrichRecord(claude, nil)
	if _, has := claude["_tool_tag"]; has {
		t.Errorf("claude descriptionless Bash must stay untagged, got %v", claude["_tool_tag"])
	}

	withDesc := mkEvent("PreToolUse", "Bash", map[string]interface{}{"command": cmd, "description": "Show host"})
	withDesc["_runtime"] = "codex"
	EnrichRecord(withDesc, nil)
	if withDesc["_tool_display"] != "Show host" {
		t.Errorf("description must win, got %v", withDesc["_tool_display"])
	}
}
