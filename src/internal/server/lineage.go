package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
)

const (
	lineageTTL         = 30 * time.Second
	lineageFallbackTTL = 3 * time.Second
	// lineageLookupLimit bounds the synchronous roster lookups stampLineage does
	// on the ingest path; a miss past it degrades to the client hints.
	lineageLookupLimit = 250 * time.Millisecond
	lineageCacheMax    = 4096
)

type lineageInfo struct {
	rootSession string
	team        string
	agentID     string // the emitter's own roster row's agent_id ("" for the lead / unknown)
	expires     time.Time
}

// lineageCache memoises per-(session, agent) lineage resolution so stamping
// identity on every event costs a handful of queries per half-minute, not per
// event. Zero value is ready to use.
type lineageCache struct {
	mu sync.Mutex
	m  map[string]lineageInfo
}

func (c *lineageCache) get(key string, now time.Time) (lineageInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	li, ok := c.m[key]
	if !ok || now.After(li.expires) {
		return lineageInfo{}, false
	}
	return li, true
}

func (c *lineageCache) put(key string, li lineageInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]lineageInfo)
	}
	if len(c.m) > lineageCacheMax {
		c.m = make(map[string]lineageInfo)
	}
	c.m[key] = li
}

// flush drops every cached resolution. Called after any roster write that can
// change parent_ref or team_name, so a stamp is never staler than the write
// that fixed it. Cheap: writes are rare next to events.
func (c *lineageCache) flush() {
	c.mu.Lock()
	c.m = nil
	c.mu.Unlock()
}

// upsertRoster is UpsertRosterEntry plus lineage cache invalidation.
func (s *Server) upsertRoster(ctx context.Context, entry store.RosterEntry) error {
	if entry.SessionID != nil {
		s.gaugeRosterIDs.Delete(rosterLinkKey(*entry.SessionID, entry.AgentName))
	}
	err := s.obsStore.UpsertRosterEntry(ctx, entry)
	s.lineage.flush()
	return err
}

// preEnriched reports whether data is a relayed, already-enriched JSONL line to
// be written as-is: only on a replica (read-only mode, the relay's target). A
// hub never receives relayed lines, so there a payload that merely looks
// enriched (tag + display) is an ordinary event from an untrusted client: it is
// processed like any other, which discards its forged session_root/team/agent_id
// and re-stamps them from hook-verified data instead of planting them in another
// session's history.
func (s *Server) preEnriched(data map[string]interface{}) bool {
	return s.cfg.ReadOnly && isPreEnriched(data)
}

// isPreEnriched reports whether data has the shape of an already-enriched JSONL
// line (buildRecord's passthrough case). Identity is not re-derived for those.
func isPreEnriched(data map[string]interface{}) bool {
	_, hasTag := data["tag"]
	_, hasDisplay := data["display"]
	return hasTag && hasDisplay
}

// emitterAgentName is the agent_name the roster knows the emitting agent by.
func emitterAgentName(event hook.HookEvent, data map[string]interface{}) string {
	if name := resolvedAgentName(data, event.AgentType); name != "" {
		return name
	}
	if event.TeammateName != "" {
		return agentNameFor(event.TeammateName)
	}
	return ""
}

// stampLineage sets data["_session_root"] and data["_team"], which buildRecord
// emits as the JSONL/SSE fields session_root and team. The roster is
// authoritative: any client-supplied value is discarded first. When the
// emitter has no roster row yet (its first event), the client's argv-derived
// _parent_session_id is used as the root fallback so the very first record is
// already usable; with it absent, session_root and team are left absent so the
// consumer applies its own fallback rather than trusting a guess. The team
// name is never taken from a client hint: the harness's --team-name is Claude
// Code's implicit "session-<prefix>" namespace, which never meets the one
// registerPeer writes.
func (s *Server) stampLineage(event hook.HookEvent, data map[string]interface{}) {
	delete(data, "_session_root")
	delete(data, "_team")
	delete(data, "_agent_id") // forgeable: only the roster's value is ever stamped
	if event.SessionID == "" {
		return
	}

	fallbackRoot := ""
	if psid, _ := data["_parent_session_id"].(string); psid != "" {
		fallbackRoot = psid
	} else if learned, ok := s.learnedRoots.get(event.SessionID, time.Now()); ok {
		// No argv hint: the agent is not its process's main thread (a pane
		// teammate's subagent, whose hooks the argv guard refuses) or the
		// client cannot walk. The session's earlier events already proved
		// its root, so the first, pre-registration event still gets one.
		fallbackRoot = learned
	}

	agent := emitterAgentName(event, data)
	key := event.SessionID + "|" + agent
	now := time.Now()
	li, ok := s.lineage.get(key, now)
	if !ok {
		li = lineageInfo{rootSession: fallbackRoot, expires: now.Add(lineageFallbackTTL)}
		if s.obsStore != nil {
			ctx, cancel := context.WithTimeout(context.Background(), lineageLookupLimit)
			if self, root, found := s.resolveLineageRoot(ctx, event.SessionID, agent); found {
				li.agentID = self.AgentID
				// A root that is the emitter's own row only means parent_ref is
				// nil, which is absence of evidence; a --parent-session-id hint
				// is positive evidence and wins over it.
				if root.SessionID != nil && *root.SessionID != "" &&
					(root.RosterID != self.RosterID || fallbackRoot == "") {
					li.rootSession = *root.SessionID
				}
				if root.TeamName != "" {
					li.team = root.TeamName
				}
				li.expires = now.Add(lineageTTL)
			} else if fallbackRoot == "" && agent != "" {
				// The emitter is not registered yet and nothing else names its
				// root (an async subagent's SubagentStart, which can arrive
				// after the lead's Agent call returned). An agent in a session
				// with a lead row belongs to that lead's lineage.
				if _, leadRoot, ok := s.resolveLineageRoot(ctx, event.SessionID, ""); ok &&
					leadRoot.SessionID != nil && *leadRoot.SessionID != "" {
					li.rootSession = *leadRoot.SessionID
					li.team = leadRoot.TeamName
				}
			}
			cancel()
		}
		s.lineage.put(key, li)
	}

	if li.rootSession != "" {
		data["_session_root"] = li.rootSession
	}
	if li.team != "" {
		data["_team"] = li.team
	}
	// The instance id, so a consumer can tell two same-named instances apart. A
	// hook payload that carries agent_id (Claude Code puts it on subagent
	// lifecycle and tool events) names the instance itself: stamp THAT, never the
	// roster row the (possibly racing, name-FIFO-derived) emitter name resolved to,
	// which for two same-named instances can be the other one's. Only a payload
	// with no agent_id falls back to the emitter's own roster row. A client-supplied
	// _agent_id was discarded above and is never read.
	if event.AgentID != "" {
		data["_agent_id"] = event.AgentID
	} else if li.agentID != "" {
		data["_agent_id"] = li.agentID
	}
}

// resolveLineageRoot returns the emitter's own roster row and its lineage root.
func (s *Server) resolveLineageRoot(ctx context.Context, sessionID, agent string) (self, root store.RosterEntry, found bool) {
	rid, err := s.obsStore.ResolveRosterID(ctx, sessionID, agent)
	if err != nil {
		return store.RosterEntry{}, store.RosterEntry{}, false
	}
	self, err = s.obsStore.GetRosterEntry(ctx, rid)
	if err != nil {
		return store.RosterEntry{}, store.RosterEntry{}, false
	}
	return self, roster.LineageRoot(ctx, s.obsStore, self), true
}

// registeredTeamFor returns the real team name of sessionID's lead: its roster
// row's team_name, else the sessions row's (durable across a roster row being
// swept and recreated; propagateSessionTeam keeps it current). The harness's
// auto "session-<prefix>" name never counts. Empty when none is known.
func (s *Server) registeredTeamFor(ctx context.Context, sessionID string) string {
	if s.obsStore == nil || sessionID == "" {
		return ""
	}
	if rid, err := s.obsStore.ResolveRosterID(ctx, sessionID, ""); err == nil {
		if e, err := s.obsStore.GetRosterEntry(ctx, rid); err == nil && e.TeamName != "" && !roster.IsAutoTeamName(e.TeamName) {
			return e.TeamName
		}
	}
	if sess, err := s.obsStore.GetSession(ctx, store.SessionKey{SessionID: sessionID, AgentName: ""}); err == nil &&
		sess.TeamName != "" && !roster.IsAutoTeamName(sess.TeamName) {
		return sess.TeamName
	}
	return ""
}

// touchRoster is the liveness heartbeat for an agent's roster row (see
// store.RosterStore.TouchRoster). Best-effort: a failure is only logged.
func (s *Server) touchRoster(ctx context.Context, sessionID, agent string) {
	if err := s.obsStore.TouchRoster(ctx, sessionID, agent); err != nil {
		slog.Warn("touch roster", "session", sessionID, "agent", agent, "error", err)
	}
}
