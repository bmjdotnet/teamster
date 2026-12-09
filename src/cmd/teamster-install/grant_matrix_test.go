package main

// Grant matrix: every Teamster MCP tool a protocol doc tells a role to call
// must be registered, permission-allowed, and (for allow-listed agents)
// granted in every runtime and install mode the installer sets up. The
// required set is declared once in internal/toolgrants; this file checks
// each shipped surface against it. Plugin agents (inherit-all, any
// allow-list, and the read-only agents' disallowedTools) are checked in
// internal/intercept/agentdefs_test.go against the same declaration.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/codexconfig"
	"github.com/bmjdotnet/teamster/internal/toolgrants"
)

const skelRoot = "../../../skel"

// docToolRe matches bare Teamster tool names as the protocol docs write them.
var docToolRe = regexp.MustCompile(`\b(wms_[A-Za-z]+|mailbox_[A-Za-z]+|roster_[A-Za-z]+|health_[A-Za-z]+|registerPeer|verifyToken|getRosterEntry|reportActivity|completeActivity|setOverallIntent|setMode)\b`)

// notTools are doc tokens docToolRe matches that are field names, not tools.
var notTools = map[string]bool{"roster_id": true}

// docTools returns the wire names of every Teamster tool named in text,
// failing on a token that looks like a tool but resolves to none (a rename
// the docs missed).
func docTools(t *testing.T, where, text string) []string {
	t.Helper()
	var out []string
	for _, bare := range docToolRe.FindAllString(text, -1) {
		if notTools[bare] {
			continue
		}
		w := toolgrants.WireName(bare)
		if w == "" {
			t.Errorf("%s names %s, which is not a Teamster MCP tool", where, bare)
			continue
		}
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

func mdFiles(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".md") {
			paths = append(paths, p)
		}
		return err
	})
	if err != nil || len(paths) == 0 {
		t.Fatalf("no docs under %s (err=%v)", root, err)
	}
	return paths
}

func readText(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func allowStrings(t *testing.T, settingsJSON []byte) []string {
	t.Helper()
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(settingsJSON, &doc); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	return doc.Permissions.Allow
}

// Claude Code, every role: every tool the Claude-side docs (plugin skills,
// agents, references, the installed CLAUDE.md block) name lives on a server
// both install modes register and permission-allow.
func TestGrantMatrixClaudeDocsToolsAreServed(t *testing.T) {
	sources := map[string]string{"managed CLAUDE.md block": managedClaudeMDBlock()}
	for _, p := range mdFiles(t, filepath.Join(skelRoot, "lib", "plugin")) {
		sources[p] = readText(t, p)
	}
	for where, text := range sources {
		for _, tool := range docTools(t, where, text) {
			if !slices.Contains(toolgrants.ClaudeServers, toolgrants.Server(tool)) {
				t.Errorf("%s requires %s, but server %q is not in toolgrants.ClaudeServers", where, tool, toolgrants.Server(tool))
			}
		}
	}

	// TeammateTools must stay derived from the docs teammates read.
	guide := readText(t, filepath.Join(skelRoot, "lib", "plugin", "skills", "bootstrap", "references", "implementation-pack", "teammate-guide.md")) + managedClaudeMDBlock()
	named := docTools(t, "teammate docs", guide)
	for _, tool := range toolgrants.TeammateTools {
		if toolgrants.Server(tool) != "" && !slices.Contains(named, tool) {
			t.Errorf("toolgrants.TeammateTools lists %s, but neither teammate-guide.md nor the CLAUDE.md block tells teammates to call it", tool)
		}
	}
}

// Claude Code hub mode: settings.json and the stage-only fragment allow
// every registered server, and the hub registers every server.
func TestGrantMatrixHubPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := mergeSettings(path, "/opt/teamster/bin/teamster", "/opt/teamster/lib/scripts/teamster-statusline.sh",
		"http://localhost:9125/event", dir+"/var", 9125, nil, domainConfig{}, modeConfig{}, portConfig{}, false); err != nil {
		t.Fatalf("mergeSettings: %v", err)
	}
	frag := filepath.Join(dir, "settings.fragment.json")
	if err := writeSettingsFragment(frag, "/opt/teamster/bin/teamster", "http://localhost:9125/event", dir+"/var", 9125); err != nil {
		t.Fatalf("writeSettingsFragment: %v", err)
	}
	for name, p := range map[string]string{"settings.json": path, "settings.fragment.json": frag} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		allow := allowStrings(t, b)
		for _, pat := range toolgrants.ClaudePermissionPatterns() {
			if !slices.Contains(allow, pat) {
				t.Errorf("hub %s permissions.allow is missing %s: every call to that server prompts", name, pat)
			}
		}
	}

	registered := append([]string{"activity"}, toolgrants.HubHTTPServers...)
	for _, s := range toolgrants.ClaudeServers {
		if !slices.Contains(registered, s) {
			t.Errorf("hub install does not register MCP server %s", s)
		}
	}
}

// Claude Code client mode (installrunner.sh --hookd-mode=external and
// install-remote.sh both run remote-setup.sh): every server registered over
// HTTP and permission-allowed.
func TestGrantMatrixRemoteSetup(t *testing.T) {
	text := readText(t, filepath.Join(skelRoot, "lib", "scripts", "remote-setup.sh"))
	m := regexp.MustCompile(`for pat in \(([^)]*)\):`).FindStringSubmatch(text)
	if m == nil {
		t.Fatal("remote-setup.sh: permissions loop not found")
	}
	for _, s := range toolgrants.ClaudeServers {
		if !strings.Contains(m[1], `"mcp__`+s+`__*"`) {
			t.Errorf("remote-setup.sh permissions.allow is missing mcp__%s__*", s)
		}
		add := `claude mcp add --transport http --scope user ` + s + ` "http://$SERVER/mcp/` + s + `"`
		if !strings.Contains(text, add) {
			t.Errorf("remote-setup.sh does not register MCP server %s (want %q)", s, add)
		}
	}
}

// Headless sweep (teamster-sweep.service runs claude --print, which cannot
// answer a permission prompt): --allowedTools covers every server the sweep
// skill calls.
func TestGrantMatrixSweepAllowedTools(t *testing.T) {
	unit := readText(t, filepath.Join(skelRoot, "etc", "teamster-sweep.service.tmpl"))
	m := regexp.MustCompile(`--allowedTools "([^"]*)"`).FindStringSubmatch(unit)
	if m == nil {
		t.Fatal("teamster-sweep.service.tmpl: --allowedTools not found")
	}
	allowed := strings.Split(m[1], ",")
	skill := filepath.Join(skelRoot, "lib", "plugin", "skills", "sweep", "SKILL.md")
	for _, tool := range docTools(t, skill, readText(t, skill)) {
		if !slices.Contains(allowed, "mcp__"+toolgrants.Server(tool)+"__*") && !slices.Contains(allowed, tool) {
			t.Errorf("sweep SKILL.md calls %s, but teamster-sweep.service --allowedTools does not allow it", tool)
		}
	}
}

// Codex, hub and client mode: every tool the Codex docs and skills name is
// on a server both modes register with approval mode "approve" (no prompt),
// and each skill declares the servers it uses.
func TestGrantMatrixCodex(t *testing.T) {
	codexRoot := filepath.Join(skelRoot, "lib", "codex-plugin")
	for _, p := range mdFiles(t, codexRoot) {
		for _, tool := range docTools(t, p, readText(t, p)) {
			if !slices.Contains(toolgrants.CodexServers, toolgrants.Server(tool)) {
				t.Errorf("%s requires %s, but server %q is not in toolgrants.CodexServers", p, tool, toolgrants.Server(tool))
			}
		}
	}

	skills, _ := filepath.Glob(filepath.Join(codexRoot, "skills", "*", "SKILL.md"))
	for _, p := range skills {
		yaml := readText(t, filepath.Join(filepath.Dir(p), "agents", "openai.yaml"))
		for _, tool := range docTools(t, p, readText(t, p)) {
			if !strings.Contains(yaml, `value: "`+toolgrants.Server(tool)+`"`) {
				t.Errorf("%s calls %s but its agents/openai.yaml does not declare the %s MCP dependency", p, tool, toolgrants.Server(tool))
			}
		}
	}

	hub := map[string]string{}
	for _, s := range codexconfig.TeamsterMCPServerSpecs("/opt/teamster", "", "http://localhost:9125/event", "") {
		hub[s.ID] = s.DefaultToolsApprovalMode
	}
	py := readText(t, filepath.Join(skelRoot, "lib", "scripts", "remote-codex-setup.py"))
	m := regexp.MustCompile(`(?m)^CODEX_SERVERS = \(([^)]*)\)`).FindStringSubmatch(py)
	if m == nil {
		t.Error("remote-codex-setup.py: CODEX_SERVERS not found")
		m = []string{"", ""}
	}
	if !strings.Contains(py, `default_tools_approval_mode = "approve"`) {
		t.Error("remote-codex-setup.py no longer writes default_tools_approval_mode = \"approve\"")
	}
	for _, s := range toolgrants.CodexServers {
		if mode, ok := hub[s]; !ok {
			t.Errorf("Codex hub install does not register MCP server %s", s)
		} else if mode != "approve" {
			t.Errorf("Codex hub [mcp_servers.%s] approval mode = %q, want approve", s, mode)
		}
		if !strings.Contains(m[1], `"`+s+`"`) || !strings.Contains(py, "for server_id in CODEX_SERVERS:") {
			t.Errorf("remote-codex-setup.py does not register MCP server %s", s)
		}
	}
}
