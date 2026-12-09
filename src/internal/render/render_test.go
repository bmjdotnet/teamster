package render

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/display"
)

const (
	rootID = "11111111-aaaa-4bbb-8ccc-000000000001"
	ownID  = "22222222-aaaa-4bbb-8ccc-000000000002"
)

func noTeam(string) string { return "" }

func TestRecordRootSession_DegradationChain(t *testing.T) {
	cases := []struct {
		name string
		r    Record
		want string
	}{
		{"root stamped", Record{Session: ownID[:12], SessionFull: ownID, SessionRoot: rootID}, rootID},
		{"root absent, full present", Record{Session: ownID[:12], SessionFull: ownID}, ownID},
		{"only 12-char session", Record{Session: ownID[:12]}, ownID[:12]},
		{"nothing", Record{}, ""},
	}
	for _, c := range cases {
		if got := c.r.RootSession(); got != c.want {
			t.Errorf("%s: RootSession() = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestSessionLabel_TeamResolutionAndColour(t *testing.T) {
	teamBy := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		name      string
		r         Record
		teamFor   func(string) string
		wantLabel string
	}{
		{"stamped team wins", Record{Session: ownID[:12], SessionRoot: rootID, Team: "crew"}, teamBy(map[string]string{rootID: "other"}), "#crew"},
		{"teamFor by root", Record{Session: ownID[:12], SessionRoot: rootID}, teamBy(map[string]string{rootID: "crew"}), "#crew"},
		{"teamFor by 12-char session (feed's map)", Record{Session: ownID[:12], SessionFull: ownID}, teamBy(map[string]string{ownID[:12]: "crew"}), "#crew"},
		{"no team: root prefix8", Record{Session: ownID[:12], SessionRoot: rootID}, noTeam, rootID[:8]},
		{"no team, no root: full prefix8", Record{Session: ownID[:12], SessionFull: ownID}, noTeam, ownID[:8]},
		{"no team, only 12-char: prefix8", Record{Session: ownID[:12]}, noTeam, ownID[:8]},
	}
	for _, c := range cases {
		label, col := SessionLabel(c.r, c.teamFor)
		if label != c.wantLabel {
			t.Errorf("%s: label = %q, want %q", c.name, label, c.wantLabel)
		}
		colourSrc := c.wantLabel
		if strings.HasPrefix(colourSrc, "#") {
			colourSrc = strings.TrimPrefix(colourSrc, "#")
		}
		if want := display.EntityColor(colourSrc, ""); col != want {
			t.Errorf("%s: colour = %v, want %v", c.name, col, want)
		}
	}
}

// Step 2 of the degradation chain is the one that changes what today's users
// see: with session_full but no session_root and nothing to resolve against,
// the agent colour salts on the 36-char id, not the 12-char prefix.
func TestFormatLine_AgentColourSaltsOnRootSession(t *testing.T) {
	seq := func(name, salt string) string {
		c := display.EntityColor(name, salt)
		return display.RGB(c[0], c[1], c[2]) + name
	}
	cases := []struct {
		name string
		r    Record
		salt string
	}{
		{"root stamped", Record{Session: ownID[:12], SessionFull: ownID, SessionRoot: rootID}, rootID},
		{"full only", Record{Session: ownID[:12], SessionFull: ownID}, ownID},
		{"12-char only", Record{Session: ownID[:12]}, ownID[:12]},
	}
	for _, c := range cases {
		c.r.AgentName, c.r.Tag, c.r.Display = "@solo", "READ", "x"
		got := strings.Join(FormatLine(c.r, nil, 8, 8, noTeam), "\n")
		if !strings.Contains(got, seq("@solo", c.salt)) {
			t.Errorf("%s: agent not coloured with salt %q: %q", c.name, c.salt, got)
		}
	}
	if seq("@solo", ownID) == seq("@solo", ownID[:12]) {
		t.Fatal("fixture degenerate: 12-char and full-id colours coincide")
	}
}

func TestFormatLine_NoExecLineWhenDisplayEqualsCommand(t *testing.T) {
	base := Record{Session: ownID[:12], SessionFull: ownID, AgentName: "@solo"}
	count := func(r Record, exclude map[string]bool) (act, exec int) {
		for _, l := range FormatLine(r, exclude, 8, 8, noTeam) {
			act += strings.Count(l, "[ ACT]")
			exec += strings.Count(l, "[EXEC]")
		}
		return
	}

	same := base
	same.Tag, same.Display, same.BashCmd = " ACT", "ls -la", "ls -la"
	if act, exec := count(same, nil); act != 1 || exec != 0 {
		t.Errorf("identical display and command: ACT=%d EXEC=%d, want 1 and 0", act, exec)
	}
	if act, exec := count(same, map[string]bool{" ACT": true}); act != 0 || exec != 1 {
		t.Errorf("ACT excluded must keep the EXEC line: ACT=%d EXEC=%d", act, exec)
	}

	differ := base
	differ.Tag, differ.Display, differ.BashCmd = " ACT", "List files", "ls -la"
	if act, exec := count(differ, nil); act != 1 || exec != 1 {
		t.Errorf("description differs from command: ACT=%d EXEC=%d, want 1 and 1", act, exec)
	}
}

func TestFormatLine_BuiltinToolTagsRender(t *testing.T) {
	for _, c := range []struct{ tag, disp string }{
		{"TEAM", "Spawning @scanner <gpt-6>: scan the repo"},
		{"COMM", "@/root/scanner: hello"},
		{" ASK", "Asking: __Which one?__"},
	} {
		r := Record{Session: ownID[:12], SessionFull: ownID, AgentName: "@solo", Tag: c.tag, Display: c.disp}
		got := strings.Join(FormatLine(r, nil, 8, 8, noTeam), "\n")
		if !strings.Contains(got, "["+fmt.Sprintf("%-4s", c.tag)+"]") {
			t.Errorf("%q line missing tag label: %q", c.tag, got)
		}
		if strings.Contains(got, "[TOOL]") {
			t.Errorf("%q rendered as TOOL: %q", c.tag, got)
		}
	}
}
