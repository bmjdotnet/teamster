package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeClaude installs a `claude` on PATH that applies `mcp remove --scope user`
// and `mcp add-json --scope user` to $HOME/.claude.json and logs each call.
func fakeClaude(t *testing.T, home string) (logPath string) {
	t.Helper()
	bin := t.TempDir()
	logPath = filepath.Join(t.TempDir(), "claude.log")
	script := `#!/usr/bin/env python3
import json, os, sys
log = open(` + "\"" + logPath + "\"" + `, "a"); log.write(" ".join(sys.argv[1:]) + "\n"); log.close()
p = os.path.join(os.environ["HOME"], ".claude.json")
d = json.load(open(p)) if os.path.exists(p) else {}
servers = d.setdefault("mcpServers", {})
a = sys.argv[1:]
if a[:2] == ["mcp", "remove"]:
    servers.pop(a[-1], None)
elif a[:2] == ["mcp", "add-json"]:
    servers[a[-2]] = json.loads(a[-1])
json.dump(d, open(p, "w"))
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

// TestRegisterWMSHTTP_ReplacesStdioThenNoOp is the hub-side upgrade path: a
// host whose ~/.claude.json still runs wms as the stdio wms-mcp binary gets it
// replaced by hookd's HTTP endpoint, and a second install changes nothing.
func TestRegisterWMSHTTP_ReplacesStdioThenNoOp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".claude.json")
	stdio := `{"mcpServers":{"wms":{"type":"stdio","command":"/opt/teamster/bin/wms-mcp","args":[]}}}`
	if err := os.WriteFile(cfg, []byte(stdio), 0o644); err != nil {
		t.Fatal(err)
	}
	logPath := fakeClaude(t, home)

	registerMCPServerHTTP("wms", "http://127.0.0.1:9125/event")

	var d struct {
		MCPServers map[string]struct {
			Type    string `json:"type"`
			URL     string `json:"url"`
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	raw, _ := os.ReadFile(cfg)
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse %s: %v", cfg, err)
	}
	got := d.MCPServers["wms"]
	if got.Type != "http" || got.URL != "http://127.0.0.1:9125/mcp/wms" || got.Command != "" {
		t.Fatalf("wms entry = %+v, want http://127.0.0.1:9125/mcp/wms with no command", got)
	}

	before, _ := os.ReadFile(logPath)
	registerMCPServerHTTP("wms", "http://127.0.0.1:9125/event")
	after, _ := os.ReadFile(logPath)
	if string(after) != string(before) {
		t.Fatalf("second run invoked claude again: %q", strings.TrimPrefix(string(after), string(before)))
	}
}

// TestRegisterRosterHealthHTTP_ReplacesStdio: roster and health follow wms
// onto hookd; their old stdio entries are replaced.
func TestRegisterRosterHealthHTTP_ReplacesStdio(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".claude.json")
	stdio := `{"mcpServers":{"roster":{"type":"stdio","command":"/opt/teamster/bin/roster-mcp","args":[]},` +
		`"health":{"type":"stdio","command":"/opt/teamster/bin/health-mcp","args":[]}}}`
	if err := os.WriteFile(cfg, []byte(stdio), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeClaude(t, home)
	for _, name := range []string{"roster", "health"} {
		registerMCPServerHTTP(name, "http://127.0.0.1:9125/event")
	}
	var d struct {
		MCPServers map[string]struct {
			Type    string `json:"type"`
			URL     string `json:"url"`
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	raw, _ := os.ReadFile(cfg)
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"roster", "health"} {
		got := d.MCPServers[name]
		if got.Type != "http" || got.URL != "http://127.0.0.1:9125/mcp/"+name || got.Command != "" {
			t.Fatalf("%s entry = %+v, want http://127.0.0.1:9125/mcp/%s", name, got, name)
		}
	}
}
