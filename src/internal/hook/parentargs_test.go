package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	leadSession     = "997584b0-6d81-4edd-8949-ab0039338f13"
	teammateSession = "9dd30586-0000-4000-8000-000000000001"
)

// fakeProc models a process table: pid -> (argv, ppid).
type fakeProc map[int]struct {
	argv []string
	ppid int
}

func (f fakeProc) reader() procReader {
	return procReader{
		cmdline: func(pid int) ([]string, error) {
			p, ok := f[pid]
			if !ok {
				return nil, fmt.Errorf("no pid %d", pid)
			}
			return p.argv, nil
		},
		ppid: func(pid int) (int, error) {
			p, ok := f[pid]
			if !ok {
				return 0, fmt.Errorf("no pid %d", pid)
			}
			return p.ppid, nil
		},
	}
}

func proc(argv string, ppid int) struct {
	argv []string
	ppid int
} {
	var a []string
	cur := ""
	for _, r := range argv {
		if r == ' ' {
			a = append(a, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	a = append(a, cur)
	return struct {
		argv []string
		ppid int
	}{a, ppid}
}

const teammateArgv = "/home/user/.local/share/claude/versions/2.1.317 --agent-id installer@session-997584b0 --agent-name installer --team-name session-997584b0 --parent-session-id " + leadSession + " --agent-type claude --model sonnet"

func TestWalkParentArgs(t *testing.T) {
	cases := []struct {
		name   string
		table  fakeProc
		start  int
		want   bool
		wantNm string
	}{
		{"hook -> sh -> tmux teammate claude (the measured shape)", fakeProc{
			20: proc("/bin/sh -c /home/user/teamster/bin/teamster", 10),
			10: proc(teammateArgv, 5),
		}, 20, true, "installer"},
		{"bash exec-optimises: claude is one hop", fakeProc{10: proc(teammateArgv, 5)}, 10, true, "installer"},
		{"unrecognised wrapper between sh and claude is climbed through", fakeProc{
			30: proc("/bin/sh -c teamster", 20),
			20: proc("/usr/bin/env FOO=1 teamster", 10),
			10: proc(teammateArgv, 5),
		}, 30, true, "installer"},
		{"a different /bin/sh name is still not claude", fakeProc{
			30: proc("/usr/local/bin/busybox-sh -c teamster", 10),
			10: proc(teammateArgv, 5),
		}, 30, true, "installer"},
		{"claude is the direct parent", fakeProc{10: proc(teammateArgv, 5)}, 10, true, "installer"},
		{"lead claude carries no identity flags", fakeProc{
			20: proc("/bin/sh -c teamster", 10),
			10: proc("/home/user/.local/bin/claude --model opus", 5),
		}, 20, false, ""},
		{"hourly sweep timer: flagless claude --print under bash -c, above it a teammate claude", fakeProc{
			50: proc("/bin/sh -c /home/user/teamster/bin/teamster", 40),
			40: proc("/home/user/.local/bin/claude --print --model sonnet -p /teamster:sweep", 30),
			30: proc("/bin/bash -c claude --print", 10),
			10: proc(teammateArgv, 5),
		}, 50, false, ""},
		{"nested claude with no flags under a teammate stops at the nearest owner", fakeProc{
			40: proc("/bin/sh -c probe.sh", 30),
			30: proc("/home/user/.local/bin/claude -p hi", 10),
			10: proc(teammateArgv, 5),
		}, 40, false, ""},
		{"hop cap: a deep shell tower never reaches the owner", fakeProc{
			60: proc("/bin/sh -c a", 50), 50: proc("/bin/sh -c b", 40), 40: proc("/bin/sh -c c", 30),
			30: proc("/bin/sh -c d", 20), 20: proc("/bin/sh -c e", 10), 10: proc(teammateArgv, 5),
		}, 60, false, ""},
		{"--flag=value form", fakeProc{10: proc("claude --agent-name=eq --parent-session-id="+leadSession, 5)}, 10, true, "eq"},
		{"only --agent-name is not enough", fakeProc{10: proc("claude --agent-name x", 5)}, 10, false, ""},
		{"unreadable pid", fakeProc{}, 99, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, ok := walkParentArgs(c.table.reader(), c.start)
			if ok != c.want || a.AgentName != c.wantNm {
				t.Fatalf("got (%+v, %v), want ok=%v name=%q", a, ok, c.want, c.wantNm)
			}
			if ok && a.ParentSessionID != leadSession && c.name != "--flag=value form" {
				t.Fatalf("parent session %q", a.ParentSessionID)
			}
		})
	}
}

func TestParseProcStat(t *testing.T) {
	// comm with spaces and parens must not derail the ppid parse.
	pid, err := parseStatPPID("1200270 (2.1.317 (x) y) S 253446 1 2")
	if err != nil || pid != 253446 {
		t.Fatalf("got %d, %v", pid, err)
	}
}

func withIdentity(t *testing.T, a parentArgs, ok bool) {
	t.Helper()
	old := parentIdentity
	parentIdentity = func() (parentArgs, bool) { return a, ok }
	t.Cleanup(func() { parentIdentity = old })
}

var tmuxTeammateIdentity = parentArgs{AgentName: "installer", ParentSessionID: leadSession, AgentID: "installer@session-997584b0"}

func run(t *testing.T, ev HookEvent) map[string]interface{} {
	t.Helper()
	return runIn(t, ev, t.TempDir())
}

func runIn(t *testing.T, ev HookEvent, dedupDir string) map[string]interface{} {
	t.Helper()
	raw := map[string]interface{}{}
	ProcessEvent(ev, raw, "http://127.0.0.1:1/event", dedupDir, true)
	return raw
}

// TestApplyParentIdentity_Matrix asserts lead, teammate AND teammate-spawned
// subagent in each mode. The third row of the tmux mode is the one that
// matters: a subagent's hook client is forked by the same claude process as
// its teammate, so without the agent_id guard it is renamed to the teammate.
func TestApplyParentIdentity_Matrix(t *testing.T) {
	type want struct {
		name, parent string
	}
	cases := []struct {
		name string
		id   parentArgs
		ok   bool
		ev   HookEvent
		want want
	}{
		{"tmux lead: claude has no flags", parentArgs{}, false,
			HookEvent{SessionID: leadSession, HookEventName: "PreToolUse"}, want{"", ""}},
		{"tmux teammate main thread", tmuxTeammateIdentity, true,
			HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "claude"}, want{"@installer", leadSession}},
		{"tmux teammate-spawned subagent keeps its own name", tmuxTeammateIdentity, true,
			HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "general-purpose", AgentID: "a3120074ce0e76e32"}, want{"@general-purpose", ""}},
		{"tmux teammate main thread stamped with its OWN agent_id (alternate payload shape)", tmuxTeammateIdentity, true,
			HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "claude", AgentID: "installer@session-997584b0"}, want{"@installer", leadSession}},
		{"in-process lead", parentArgs{}, false,
			HookEvent{SessionID: leadSession, HookEventName: "PreToolUse"}, want{"", ""}},
		{"in-process teammate: agent_type IS the nickname", parentArgs{}, false,
			HookEvent{SessionID: leadSession, HookEventName: "PreToolUse", AgentType: "gate", AgentID: "agate-5d454a0781cd3fa3"}, want{"@gate", ""}},
		{"in-process teammate even if an ancestor carried flags", tmuxTeammateIdentity, true,
			HookEvent{SessionID: leadSession, HookEventName: "PreToolUse", AgentType: "gate", AgentID: "agate-5d454a0781cd3fa3"}, want{"@gate", ""}},
		{"hint equal to own session is dropped", parentArgs{AgentName: "x", ParentSessionID: teammateSession}, true,
			HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "claude"}, want{"@claude", ""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withIdentity(t, c.id, c.ok)
			raw := run(t, c.ev)
			gotName, _ := raw["_agent_name"].(string)
			gotParent, _ := raw["_parent_session_id"].(string)
			if gotName != c.want.name || gotParent != c.want.parent {
				t.Fatalf("name=%q parent=%q, want name=%q parent=%q", gotName, gotParent, c.want.name, c.want.parent)
			}
		})
	}
}

// If the harness stamps some OTHER agent_id on a teammate's main-thread
// payload, the guard skips it and the fix would silently do nothing. That must
// leave a trace; a subagent of a teammate produces the same trace by design.
func TestArgvSkipLeavesTrace(t *testing.T) {
	withIdentity(t, tmuxTeammateIdentity, true)
	dir := t.TempDir()
	ev := HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "general-purpose", AgentID: "a3120074ce0e76e32"}
	runIn(t, ev, dir)
	runIn(t, ev, dir) // second event must not append a duplicate line
	b, err := os.ReadFile(filepath.Join(dir, teammateSession[:12]+".argvskip"))
	if err != nil {
		t.Fatalf("no trace written: %v", err)
	}
	if got := strings.Count(string(b), "\n"); got != 1 || !strings.Contains(string(b), "event_agent_id=a3120074ce0e76e32 ") {
		t.Fatalf("trace = %q, want exactly one line naming the event agent_id", b)
	}

	dir2 := t.TempDir()
	runIn(t, HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "claude"}, dir2)
	if _, err := os.Stat(filepath.Join(dir2, teammateSession[:12]+".argvskip")); err == nil {
		t.Fatal("main-thread event wrote a skip trace")
	}
}

func TestArgvNameCarriesSourceMarker(t *testing.T) {
	withIdentity(t, tmuxTeammateIdentity, true)
	raw := run(t, HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "general-purpose"})
	if raw["_agent_name_src"] != "argv" {
		t.Fatalf("_agent_name_src = %v, want argv", raw["_agent_name_src"])
	}
}

// The measured shell on hubhost answers to three names: comm "sh", cmdline[0]
// "/bin/sh", exe "/usr/bin/dash". The walk reads cmdline[0] only, and never
// needs to recognise a shell — it climbs past everything that is not claude.
// What it must recognise is claude, whose comm is the bare version ("2.1.317"),
// so comm cannot be the source for either decision.
func TestRealProcessNamesAreClassifiedFromCmdline(t *testing.T) {
	notClaude := []string{"/bin/sh", "/usr/bin/dash", "/bin/bash", "sh", "/home/user/teamster/bin/teamster", "/usr/bin/env", "tmux", "bfs"}
	for _, a := range notClaude {
		if isClaudeProcess(a) {
			t.Errorf("isClaudeProcess(%q) = true, want false", a)
		}
	}
	claude := []string{"/home/user/.local/bin/claude", "/home/user/.local/share/claude/versions/2.1.317", "claude"}
	for _, a := range claude {
		if !isClaudeProcess(a) {
			t.Errorf("isClaudeProcess(%q) = false, want true", a)
		}
	}
}

// A flagless intervening shell with the real cmdline must be climbed through
// to the flag-bearing teammate claude; if the walk ever treated that shell as
// the owner it would stop there and return nothing.
func TestFlaglessRealShellIsClimbedThrough(t *testing.T) {
	table := fakeProc{
		30: proc("/bin/sh -c /home/user/teamster/bin/teamster", 20),
		20: proc(teammateArgv, 5),
	}
	if a, ok := walkParentArgs(table.reader(), 30); !ok || a.AgentName != "installer" {
		t.Fatalf("got (%+v, %v), want installer", a, ok)
	}
}

// Documents (does not endorse) the limit named on isClaudeProcess: a flagless
// nested claude whose argv[0] is not recognisable is climbed past, so the
// teammate's identity above it is returned. If the predicate is ever widened
// this test should change with it.
func TestKnownLimit_UnrecognisedNestedClaudeIsClimbedPast(t *testing.T) {
	table := fakeProc{
		40: proc("/bin/sh -c probe.sh", 30),
		30: proc("node /opt/npm/lib/cli.js -p hi", 10),
		10: proc(teammateArgv, 5),
	}
	if a, ok := walkParentArgs(table.reader(), 40); !ok || a.AgentName != "installer" {
		t.Fatalf("limit changed: got (%+v, %v); update isClaudeProcess's comment and this test together", a, ok)
	}
}

func TestAgentNameLengthBoundMatchesRosterColumn(t *testing.T) {
	long := strings.Repeat("n", 64)
	withIdentity(t, parentArgs{AgentName: long, ParentSessionID: leadSession}, true)
	if raw := run(t, HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "claude"}); raw["_agent_name"] != "@claude" {
		t.Fatalf("64-char name accepted (would be 65 with the @ prefix): %v", raw["_agent_name"])
	}
	ok63 := strings.Repeat("n", 63)
	withIdentity(t, parentArgs{AgentName: ok63, ParentSessionID: leadSession}, true)
	if raw := run(t, HookEvent{SessionID: teammateSession, HookEventName: "PreToolUse", AgentType: "claude"}); raw["_agent_name"] != "@"+ok63 {
		t.Fatalf("63-char name rejected: %v", raw["_agent_name"])
	}
}
