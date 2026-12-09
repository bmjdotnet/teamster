package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// Two-fixture identity contract (RECOMMENDATION §3.1-A). Every scenario is
// driven twice through the real hook path (resolveSubagentName, then
// dispatchObservability), once with the event stream an in-process team
// produces (teammates share the lead's session) and once with the stream a
// tmux/iTerm2 team produces (each teammate is its own session, its main thread
// carries agent_type=subagent_type and the argv identity from parentargs.go).
// Both must store the same identity: name, relationship, parent and team. Only
// the backend label and the teammate's own session differ, by definition.
//
// The scenarios cover the lead, a teammate (in-process vs pane), a subagent of
// the lead, and a subagent of a teammate (of an in-process vs a pane teammate).
// For the lead and its subagents the payload does not depend on teammateMode,
// so their two fixtures differ only in the team around them; the contract
// still has to hold there.

const contractLead = "L"

type contractIdentity struct {
	Name         string
	Relationship string
	ParentName   string
	ParentIsLead bool
	Team         string
}

type contractFixture struct {
	t     *testing.T
	s     *Server
	dir   string
	shape string // "shared" or "separate"
}

func newContractFixture(t *testing.T, shape string) *contractFixture {
	t.Helper()
	f := &contractFixture{t: t, s: newModelCaptureTestServer(t), dir: t.TempDir(), shape: shape}
	f.feed(hook.HookEvent{HookEventName: "UserPromptSubmit", SessionID: contractLead}, nil)
	lead := waitForRosterEntry(t, f.s.obsStore, contractLead, "")
	if err := f.s.obsStore.SetRosterTeamName(context.Background(), lead.RosterID, "crew"); err != nil {
		t.Fatalf("set lead team: %v", err)
	}
	return f
}

func (f *contractFixture) feed(ev hook.HookEvent, data map[string]interface{}) {
	if data == nil {
		data = map[string]interface{}{}
	}
	f.s.resolveSubagentName(ev, data)
	f.s.dispatchObservability(ev, data)
}

func (f *contractFixture) transcript(session string) string {
	return filepath.Join(f.dir, session) + ".jsonl"
}

func paneSession(name string) string { return "pane-" + name }

func paneArgv(name string) map[string]interface{} {
	return map[string]interface{}{
		"_agent_name":        "@" + name,
		"_agent_name_src":    "argv",
		"_parent_session_id": contractLead,
	}
}

// spawnTeammate produces the stream for one Agent-Teams teammate named name
// and returns the session its events live in.
func (f *contractFixture) spawnTeammate(name string) string {
	f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: contractLead, ToolName: "Agent",
		ToolInput: map[string]interface{}{"name": name, "team_name": "crew", "description": name}}, nil)
	if f.shape == "shared" {
		writeSidecar(f.t, filepath.Join(f.dir, contractLead), "a-"+name, subagentMeta{TaskKind: taskKindInProcessTeammate})
		f.feed(hook.HookEvent{HookEventName: "SubagentStart", SessionID: contractLead, AgentType: name,
			AgentID: "a-" + name, TranscriptPath: f.transcript(contractLead)}, nil)
		waitForRosterEntry(f.t, f.s.obsStore, contractLead, "@"+name)
		return contractLead
	}
	sid := paneSession(name)
	f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: sid, AgentType: "general-purpose",
		ToolName: "Read", TranscriptPath: f.transcript(sid)}, paneArgv(name))
	waitForRosterEntry(f.t, f.s.obsStore, sid, "@"+name)
	return sid
}

// spawnSubagent has spawner (a teammate name, or "" for the lead) launch an
// Agent-tool subagent of type subType and returns the subagent's session.
func (f *contractFixture) spawnSubagent(spawner, subType, agentID string) string {
	input := map[string]interface{}{"subagent_type": subType, "description": "look around"}
	session := contractLead
	var parentAgentID string
	switch {
	case spawner == "":
		f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: contractLead, ToolName: "Agent", ToolInput: input}, nil)
	case f.shape == "shared":
		parentAgentID = "a-" + spawner
		f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: contractLead, AgentType: spawner,
			AgentID: parentAgentID, ToolName: "Agent", ToolInput: input, TranscriptPath: f.transcript(contractLead)}, nil)
	default:
		session = paneSession(spawner)
		f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: session, AgentType: "general-purpose",
			ToolName: "Agent", ToolInput: input, TranscriptPath: f.transcript(session)}, paneArgv(spawner))
	}
	writeSidecar(f.t, filepath.Join(f.dir, session), agentID, subagentMeta{ParentAgentID: parentAgentID, SpawnDepth: 1})
	f.feed(hook.HookEvent{HookEventName: "SubagentStart", SessionID: session, AgentType: subType,
		AgentID: agentID, TranscriptPath: f.transcript(session)}, nil)
	return session
}

func (f *contractFixture) identity(session, name string) (contractIdentity, string) {
	f.t.Helper()
	ctx := context.Background()
	e := waitForRosterEntry(f.t, f.s.obsStore, session, name)
	id := contractIdentity{Name: e.AgentName, Relationship: e.Relationship, Team: e.TeamName}
	if e.ParentRef != nil {
		p, err := f.s.obsStore.GetRosterEntry(ctx, *e.ParentRef)
		if err != nil {
			f.t.Fatalf("parent_ref %q of %s does not resolve: %v", *e.ParentRef, name, err)
		}
		id.ParentName = p.AgentName
		id.ParentIsLead = p.SessionID != nil && *p.SessionID == contractLead && p.AgentName == ""
	}
	return id, e.Backend
}

func TestIdentityContract_TwoFixtures(t *testing.T) {
	type scenario struct {
		name    string
		run     func(f *contractFixture) (session, agent string)
		want    contractIdentity
		backend map[string]string
	}
	lead := contractIdentity{Relationship: "lead", Team: "crew"}
	scenarios := []scenario{
		{"lead", func(f *contractFixture) (string, string) {
			if f.shape == "separate" {
				f.spawnTeammate("store")
			}
			return contractLead, ""
		}, lead, map[string]string{"shared": BackendLead, "separate": BackendLead}},
		{"teammate", func(f *contractFixture) (string, string) {
			return f.spawnTeammate("store"), "@store"
		}, contractIdentity{Name: "@store", Relationship: "teammate", ParentIsLead: true, Team: "crew"},
			map[string]string{"shared": BackendInProcess, "separate": BackendPane}},
		{"subagent of lead", func(f *contractFixture) (string, string) {
			if f.shape == "separate" {
				f.spawnTeammate("store")
			}
			return f.spawnSubagent("", "Explore", "a-exp"), "@Explore"
		}, contractIdentity{Name: "@Explore", Relationship: "subagent", ParentIsLead: true, Team: "crew"},
			map[string]string{"shared": BackendSubagent, "separate": BackendSubagent}},
		{"subagent of teammate", func(f *contractFixture) (string, string) {
			f.spawnTeammate("store")
			return f.spawnSubagent("store", "Explore", "a-exp"), "@Explore"
		}, contractIdentity{Name: "@Explore", Relationship: "subagent", ParentName: "@store", Team: "crew"},
			map[string]string{"shared": BackendSubagent, "separate": BackendSubagent}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			got := map[string]contractIdentity{}
			for _, shape := range []string{"shared", "separate"} {
				f := newContractFixture(t, shape)
				session, agent := sc.run(f)
				id, backend := f.identity(session, agent)
				got[shape] = id
				if id != sc.want {
					t.Errorf("%s-session fixture: identity = %+v, want %+v", shape, id, sc.want)
				}
				if backend != sc.backend[shape] {
					t.Errorf("%s-session fixture: backend = %q, want %q", shape, backend, sc.backend[shape])
				}
			}
			if got["shared"] != got["separate"] {
				t.Errorf("fixtures disagree: shared %+v, separate %+v", got["shared"], got["separate"])
			}
		})
	}
}

// Non-degeneracy: two teammates, and a subagent of each, must resolve to
// different identities in both shapes. An identity that collapses every
// teammate onto one value (agent_type, a salt, the lead) passes the agreement
// check above and fails here.
func TestIdentityContract_NonDegenerate(t *testing.T) {
	for _, shape := range []string{"shared", "separate"} {
		t.Run(shape, func(t *testing.T) {
			f := newContractFixture(t, shape)
			sStore, sProbe := f.spawnTeammate("store"), f.spawnTeammate("probe")
			store, _ := f.identity(sStore, "@store")
			probe, _ := f.identity(sProbe, "@probe")
			if store.Name == probe.Name {
				t.Fatalf("two teammates resolved to the same name %q", store.Name)
			}
			rs := waitForRosterEntry(t, f.s.obsStore, sStore, "@store").RosterID
			rp := waitForRosterEntry(t, f.s.obsStore, sProbe, "@probe").RosterID
			if rs == rp {
				t.Fatalf("two teammates share roster row %q", rs)
			}
			subS := f.spawnSubagent("store", "Explore", "a-exp-store")
			subP := f.spawnSubagent("probe", "Explore", "a-exp-probe")
			nameS, nameP := "@Explore", "@Explore"
			if subS == subP {
				nameP = "@Explore-2"
			}
			a, _ := f.identity(subS, nameS)
			b, _ := f.identity(subP, nameP)
			if a.ParentName != "@store" || b.ParentName != "@probe" {
				t.Fatalf("subagent parents = %q/%q, want @store/@probe", a.ParentName, b.ParentName)
			}
		})
	}
}
