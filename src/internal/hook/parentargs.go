package hook

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// parentArgs is the identity Claude Code puts on the command line of a
// tmux-launched Agent-Teams teammate process.
type parentArgs struct {
	AgentName       string
	ParentSessionID string
	AgentID         string
}

// maxAncestorHops bounds the walk from the hook client up to the claude
// process that owns it. Measured on 2.1.317: hook client -> `/bin/sh -c <cmd>`
// -> claude, so two ancestors; the cap leaves slack without letting the walk
// wander into a user's shell tree.
const maxAncestorHops = 4

// procReader is the slice of /proc the walk needs, swappable for tests.
type procReader struct {
	cmdline func(pid int) ([]string, error)
	ppid    func(pid int) (int, error)
}

var linuxProc = procReader{
	cmdline: func(pid int) ([]string, error) {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if err != nil {
			return nil, err
		}
		return strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00"), nil
	},
	ppid: func(pid int) (int, error) {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return 0, err
		}
		return parseStatPPID(string(raw))
	},
}

// parseStatPPID extracts the ppid from /proc/<pid>/stat: "pid (comm) S ppid
// ...". comm may contain spaces and parens, so anchor on the LAST ')'.
func parseStatPPID(s string) (int, error) {
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, os.ErrInvalid
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return 0, os.ErrInvalid
	}
	return strconv.Atoi(f[1])
}

// parentIdentity reads the identity flags of the process that owns this hook
// client. A var so tests (whose own process tree descends from a live claude)
// can substitute it; see TestMain.
var parentIdentity = func() (parentArgs, bool) {
	return walkParentArgs(linuxProc, os.Getppid())
}

// isClaudeProcess recognises a Claude Code process by its executable: either a
// binary named claude, or one under the versioned install directory
// (.../claude/versions/<ver>), which is how a tmux teammate is launched.
//
// argv[0], never /proc/<pid>/exe: the claude binary is multi-call. A live
// process on hubhost had exe = .../claude/versions/2.1.317 with argv[0] = "bfs"
// (a bundled tool run under claude's own executable), so an exe-based test
// would call it claude and stop the walk on a process that is not an agent.
// comm is no better: a teammate's comm is the bare version, "2.1.317".
//
// Known limit: a nested claude started through a wrapper whose argv[0] is
// neither (a `node .../cli.js` npm install, a shim, a symlink with another
// name) is not recognised, so the walk climbs past it and can attribute the
// surrounding teammate's flags to it, bounded only by maxAncestorHops. The
// native binary is what runs on hubhost, so this is theoretical there; the
// predicate is deliberately not made exhaustive. Pinned by
// TestKnownLimit_UnrecognisedNestedClaudeIsClimbedPast.
func isClaudeProcess(argv0 string) bool {
	return filepath.Base(argv0) == "claude" || strings.Contains(argv0, "/claude/versions/")
}

// walkParentArgs climbs from start toward the claude process that owns the
// hook client and reads the identity flags from it.
//
// The rule that survives every wrapper shape: climb past anything that is NOT
// a claude process, and stop at the first claude process. Shells (dash forks
// and stays as a parent; bash exec-optimises and vanishes), env/timeout-style
// wrappers and launchers are all simply climbed through, so the hop count is
// never assumed. A process carrying both identity flags is a match whatever it
// is called. The first claude process without them ends the walk with no
// identity: a nested `claude -p` run from inside a teammate has the teammate's
// claude further up the tree, and climbing past it would attribute the nested
// session's events to the teammate. Absence of flags on the nearest claude
// means "not a tmux teammate", never "keep looking".
//
// Failure is always toward no identity (read error, hop cap, pid 1): the
// events then register exactly as they did before this walk existed.
func walkParentArgs(p procReader, start int) (parentArgs, bool) {
	pid := start
	for hop := 0; hop < maxAncestorHops && pid > 1; hop++ {
		argv, err := p.cmdline(pid)
		if err != nil || len(argv) == 0 {
			return parentArgs{}, false
		}
		if a, ok := parseIdentityFlags(argv); ok {
			return a, true
		}
		if isClaudeProcess(argv[0]) {
			return parentArgs{}, false
		}
		next, err := p.ppid(pid)
		if err != nil {
			return parentArgs{}, false
		}
		pid = next
	}
	return parentArgs{}, false
}

// ownerPID is the pid of the nearest claude ancestor of this hook client. A var
// so tests, whose own process tree descends from a live claude, can substitute it.
var ownerPID = func() (int, bool) {
	return walkOwnerPID(linuxProc, os.Getppid())
}

// walkOwnerPID climbs like walkParentArgs but returns the pid of the owner: the
// first process carrying both identity flags or recognised as claude. The hook
// client runs under /bin/sh -c, so a single getppid() is the shell; the bounded
// walk reaches claude. Same hop cap, and failure is toward (0, false).
func walkOwnerPID(p procReader, start int) (int, bool) {
	pid := start
	for hop := 0; hop < maxAncestorHops && pid > 1; hop++ {
		argv, err := p.cmdline(pid)
		if err != nil || len(argv) == 0 {
			return 0, false
		}
		if _, ok := parseIdentityFlags(argv); ok || isClaudeProcess(argv[0]) {
			return pid, true
		}
		next, err := p.ppid(pid)
		if err != nil {
			return 0, false
		}
		pid = next
	}
	return 0, false
}

func parseIdentityFlags(argv []string) (parentArgs, bool) {
	var a parentArgs
	for i := 0; i < len(argv); i++ {
		flag, val, hasEq := strings.Cut(argv[i], "=")
		var dst *string
		switch flag {
		case "--agent-name":
			dst = &a.AgentName
		case "--parent-session-id":
			dst = &a.ParentSessionID
		case "--agent-id":
			dst = &a.AgentID
		default:
			continue
		}
		if !hasEq {
			if i+1 >= len(argv) {
				continue
			}
			i++
			val = argv[i]
		}
		*dst = val
	}
	if a.AgentName == "" || a.ParentSessionID == "" {
		return parentArgs{}, false
	}
	return a, true
}

// applyParentIdentity stamps rawData with the tmux teammate identity from the
// owning process's command line.
//
// The event must be the main thread of that process. Two payload shapes are
// accepted: agent_id empty, or agent_id equal to the process's own --agent-id.
// Either way the argv describes THIS agent. Any other non-empty agent_id means
// the event belongs to a nested agent running inside that process (a
// teammate's subagent, forked by the same claude), and the argv describes an
// ANCESTOR — applying it would rename @substrate-reader to its spawning
// teammate @mailbox and give it the teammate's parent hint. Comparing against
// --agent-id instead of requiring empty keeps the guard correct if the harness
// ever stamps a teammate's own id on its main-thread payload; a subagent's id
// never equals the teammate's.
//
// agent_type is NOT the name source here, because the same field means
// opposite things in the two teammate modes: in-process, agent_type IS the
// nickname (sidecar agentType "docset"; real type in spawnedAgentType); in
// tmux it is the real type ("claude", "general-purpose") and the nickname is
// only on --agent-name. In-process events carry agent_id and the lead's argv
// has no --agent-name, so this never fires there and the agent_type name stands.
//
// _agent_name_src is a VOUCH, not data: it asserts "the argv I read describes
// this event's agent". A client may set it only after applying the agent_id
// guard above (teamster.py ports this walk and guard; the shared fixture
// testdata/parentargs_parity.json pins the two together). The marker, rather than a condition derived
// from agent_id, is what hookd keys on because a tmux teammate's payload may
// carry its own agent_id, and anything derived from agent_id would silently
// exclude every such teammate. It marks the name as argv-derived so hookd does
// not let the Agent-tool name FIFO or the instance registry overwrite it: a
// general-purpose teammate that spawns general-purpose subagents shares
// (session, agent_type) with them, and the FIFO is keyed on exactly that pair.
//
// --team-name is deliberately ignored: it is the harness's auto
// "session-<prefix8>" namespace, never the name registerPeer wrote. hookd
// derives the real team from the lead session via _parent_session_id. --model
// is only an alias; the transcript is the model source.
func applyParentIdentity(event HookEvent, sessionID, dedupDir string, rawData map[string]interface{}) {
	a, ok := parentIdentity()
	if !ok || a.ParentSessionID == sessionID {
		return
	}
	if event.AgentID != "" && event.AgentID != a.AgentID {
		noteArgvSkip(dedupDir, sessionID, event.AgentID, a)
		return
	}
	// "@" + name is stored in agent_roster.agent_name varchar(64).
	if len(a.AgentName) > 63 || strings.ContainsAny(a.AgentName, " \t\r\n") {
		return
	}
	rawData["_agent_name"] = "@" + strings.TrimPrefix(a.AgentName, "@")
	rawData["_agent_name_src"] = "argv"
	rawData["_parent_session_id"] = a.ParentSessionID
}

// noteArgvSkip leaves a findable trace when an event carried a non-empty
// agent_id that differs from the owning process's --agent-id. For a teammate's
// subagent that is the expected case; it is also the signature of the harness
// stamping some other id on teammate main-thread payloads, in which case the
// fix would silently do nothing. Best-effort and usually one line per
// (session, agent_id): the dedup is a read-then-append with no lock, and
// PreToolUse/PostToolUse and concurrent subagents are separate processes, so a
// duplicate is possible — never rely on the count. The 4 KiB cap bounds it.
// Reading it: a teammate's subagent and the pathological case write
// structurally identical lines. The discriminator is event_agent_id — check it
// against agent_roster.agent_id WHERE relationship='subagent'; an id with no
// subagent row is the silent-no-op signature.
func noteArgvSkip(dedupDir, sessionID, eventAgentID string, a parentArgs) {
	if dedupDir == "" {
		return
	}
	name := sessionID
	if len(name) > 12 {
		name = name[:12]
	}
	path := filepath.Join(dedupDir, name+".argvskip")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() > 4096 {
		return
	}
	existing, _ := os.ReadFile(path)
	line := "event_agent_id=" + eventAgentID + " argv_agent_id=" + a.AgentID + " argv_name=" + a.AgentName + "\n"
	if strings.Contains(string(existing), "event_agent_id="+eventAgentID+" ") {
		return
	}
	_, _ = f.WriteString(line)
}
