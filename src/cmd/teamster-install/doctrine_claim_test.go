package main

import (
	"os"
	"strings"
	"testing"
)

// claimDoctrineSurfaces lists every shipped file that instructs an agent to
// open its own cost-bearing focus (tells the reader to claim a WorkUnit or
// call wms_setFocus for itself). Each must name wms_claimWorkUnit, not
// wms_setFocus alone: v0.3.0 shipped a claim system whose doctrine still
// pointed agents at setFocus only.
//
// Rule for a new doctrine file: if it tells the reader to set focus for its
// own work, add it here. Out by design:
//   - files that only relay a claim instruction to other agents
//     (skills/bootstrap/SKILL.md) or teach the lead a lesson about it
//     (dispatch-pack/field-guide.md);
//   - files that describe setFocus for work with no WorkUnit of its own (the
//     two tags skills, docs/terminology.md);
//   - specs and repo guidance that describe the call without instructing the
//     reader (doc/specs/*, docs/specs/CODEX-INSTALL.md, README.md, the repo
//     root CLAUDE.md).
//
// Every agent definition is listed. This test owns the content half (what the
// file tells the agent to do), so a tools: allow-list entry does not count and
// only prose mentions satisfy it. TestPluginAgentAllowListsKeepWMSDoctrineTools
// in internal/intercept owns the structural half (which tools may be called).
//
// A missing path fails loudly so a rename cannot silently shrink coverage.
// This pins content only: it cannot tell whether an edit reaches an existing
// host (mergeClaudeMD is append-if-absent, so it does not).
var claimDoctrineSurfaces = []string{
	"../../../skel/CLAUDE.md",
	"../../../skel/lib/codex-plugin/agents-protocol.md",
	"../../../skel/lib/codex-plugin/skills/teamster-solo/SKILL.md",
	"../../../skel/lib/plugin/agents/implementer.md",
	"../../../skel/lib/plugin/agents/reviewer.md",
	"../../../skel/lib/plugin/agents/scout.md",
	"../../../skel/lib/plugin/skills/bootstrap/references/dispatch-pack/execution-loop.md",
	"../../../skel/lib/plugin/skills/bootstrap/references/implementation-pack/teammate-guide.md",
	"../../../skel/lib/plugin/skills/plan/SKILL.md",
	"../../../skel/lib/plugin/skills/shared/session-protocol.md",
	"../../../skel/lib/plugin/skills/solo/SKILL.md",
}

func TestDoctrineSurfacesNameClaimWorkUnit(t *testing.T) {
	for _, p := range claimDoctrineSurfaces {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("doctrine surface %s unreadable (renamed or removed? update claimDoctrineSurfaces): %v", p, err)
			continue
		}
		if !namesClaimInProse(string(data)) {
			t.Errorf("%s does not mention wms_claimWorkUnit", p)
		}
	}
	if !strings.Contains(activityProtocol, "wms_claimWorkUnit") {
		t.Error("activityProtocol (installer-written global CLAUDE.md text) does not mention wms_claimWorkUnit")
	}
}

// namesClaimInProse reports whether text mentions wms_claimWorkUnit anywhere
// other than a frontmatter tools: list entry ("  - mcp__wms__...").
func namesClaimInProse(text string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "- mcp__") {
			continue
		}
		if strings.Contains(l, "wms_claimWorkUnit") {
			return true
		}
	}
	return false
}
