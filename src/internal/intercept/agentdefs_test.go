package intercept

// This test lives in internal/intercept, not next to the agents, so it can
// cross-check allow-list entries against allTeamsterMCPTools; a separate
// package would need a second copy of that list, which would rot.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/toolgrants"
)

// requiredAgentTools are the names every shipped plugin agent type that
// carries an explicit tools: allow-list must keep. v0.3.0 shipped the
// claim/deliver doctrine while scout and reviewer only granted
// wms_setFocus; v0.4.0 repeated the gap for the mailbox. The set is declared
// once, in toolgrants.TeammateTools.
var requiredAgentTools = toolgrants.TeammateTools

// agentToolList returns the frontmatter entries of the named list field
// (tools or disallowedTools) of an agent definition, and whether the file
// has that field at all. No tools: means the agent inherits every tool.
func agentToolList(t *testing.T, path, field string) ([]string, bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		t.Fatalf("%s: no frontmatter", path)
	}
	var tools []string
	has, in := false, false
	for _, l := range lines[1:] {
		if strings.TrimSpace(l) == "---" {
			break
		}
		switch {
		case strings.HasPrefix(l, field+":"):
			has, in = true, true
			for _, n := range strings.Split(strings.TrimSpace(strings.TrimPrefix(l, field+":")), ",") {
				if n = strings.TrimSpace(n); n != "" {
					tools = append(tools, n)
				}
			}
		case in && strings.HasPrefix(strings.TrimSpace(l), "- "):
			tools = append(tools, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "- ")))
		case in && strings.TrimSpace(l) != "":
			in = false
		}
	}
	return tools, has
}

// agentDefProblems checks one agent definition: no allow-list inherits every
// tool and passes; an allow-list must keep requiredAgentTools; no agent may
// deny a required tool; a read-only agent must deny the edit tools.
func agentDefProblems(t *testing.T, path string) []string {
	t.Helper()
	known := map[string]bool{}
	for _, n := range allTeamsterMCPTools {
		known[n] = true
	}
	base := filepath.Base(path)
	var probs []string
	tools, hasTools := agentToolList(t, path, "tools")
	denied, _ := agentToolList(t, path, "disallowedTools")
	deny := map[string]bool{}
	for _, n := range denied {
		deny[n] = true
	}
	for _, need := range requiredAgentTools {
		if deny[need] {
			probs = append(probs, base+": disallowedTools denies "+need+", required by teammate-guide.md / the CLAUDE.md protocol block")
		}
	}
	if hasTools {
		have := map[string]bool{}
		for _, n := range tools {
			have[n] = true
			if strings.HasPrefix(n, "mcp__") && !known[n] {
				probs = append(probs, base+": allow-list names unknown MCP tool "+n)
			}
		}
		for _, need := range requiredAgentTools {
			if !have[need] {
				probs = append(probs, base+": tools: allow-list is missing "+need+", required by teammate-guide.md / the CLAUDE.md protocol block")
			}
		}
	}
	if slices.Contains(toolgrants.ReadOnlyAgents, strings.TrimSuffix(base, ".md")) {
		for _, e := range toolgrants.EditTools {
			if !deny[e] {
				probs = append(probs, base+": read-only agent must list "+e+" under disallowedTools")
			}
		}
	}
	return probs
}

func TestPluginAgentToolGrants(t *testing.T) {
	paths, err := filepath.Glob("../../../skel/lib/plugin/agents/*.md")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no agent definitions found (err=%v)", err)
	}
	seen := map[string]bool{}
	for _, p := range paths {
		seen[strings.TrimSuffix(filepath.Base(p), ".md")] = true
		for _, prob := range agentDefProblems(t, p) {
			t.Error(prob)
		}
	}
	for _, a := range toolgrants.ReadOnlyAgents {
		if !seen[a] {
			t.Errorf("toolgrants.ReadOnlyAgents names %s, but skel/lib/plugin/agents/%s.md does not exist", a, a)
		}
	}
}

// TestPluginAgentToolGrantsCatchesGaps proves each rule fires on a fixture.
func TestPluginAgentToolGrantsCatchesGaps(t *testing.T) {
	dir := t.TempDir()
	write := func(name, front string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("---\n"+front+"---\nbody\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	full := "tools:\n"
	for _, n := range requiredAgentTools {
		full += "  - " + n + "\n"
	}
	for _, tc := range []struct {
		name, file, front string
		want              int
	}{
		{"no allow-list inherits", "implementer.md", "model: sonnet\n", 0},
		{"full allow-list", "custom.md", full, 0},
		{"allow-list missing teammate tools", "custom.md", "tools: Read, Bash\n", len(requiredAgentTools)},
		{"deny a required tool", "custom.md", "disallowedTools:\n  - SendMessage\n", 1},
		{"read-only without deny", "reviewer.md", "model: opus\n", len(toolgrants.EditTools)},
		{"read-only with deny", "reviewer.md", "disallowedTools: Edit, Write, NotebookEdit\n", 0},
	} {
		got := agentDefProblems(t, write(tc.file, tc.front))
		if len(got) != tc.want {
			t.Errorf("%s: %d problems %v, want %d", tc.name, len(got), got, tc.want)
		}
	}
}
