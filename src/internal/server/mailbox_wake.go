package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/mailbox"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
)

const (
	wakeRegisterTimeout = 2 * time.Second
	hubAddrCacheTTL     = 60 * time.Second
	stopBlockKey        = "_mailbox_stop_block"

	// blockedStopWindow is how long after a blocked (marked) Stop an unmarked
	// Stop for the same agent is treated as its duplicate and does not end the
	// turn. It covers a session that runs two hook clients, one old and one new.
	blockedStopWindow = 5 * time.Second
	// weakRecheck is how long an unchanged ReachNone registration is trusted
	// before the live-row guard looks at the store again.
	weakRecheck = 30 * time.Second
)

// stopLedger remembers recently blocked Stops and recently evaluated weak
// registrations, both keyed root|name.
type stopLedger struct {
	mu      sync.Mutex
	blocked map[string]time.Time
	weak    map[string]weakSeen
}

type weakSeen struct {
	reason, host string
	at           time.Time
}

func (l *stopLedger) noteBlocked(k string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocked == nil {
		l.blocked = map[string]time.Time{}
	}
	l.blocked[k] = now
}

func (l *stopLedger) clearBlocked(k string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.blocked, k)
}

func (l *stopLedger) recentlyBlocked(k string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.blocked[k]
	if ok && now.Sub(at) >= blockedStopWindow {
		delete(l.blocked, k)
		return false
	}
	return ok
}

// weakFresh reports whether this exact weak registration was evaluated within
// weakRecheck; otherwise it records it as evaluated now.
func (l *stopLedger) weakFresh(k string, t *mailbox.WakeTarget, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.weak == nil {
		l.weak = map[string]weakSeen{}
	}
	cur := weakSeen{reason: t.Reason, host: t.Host, at: now}
	if prev, ok := l.weak[k]; ok && prev.reason == cur.reason && prev.host == cur.host && now.Sub(prev.at) < weakRecheck {
		return true
	}
	if len(l.weak) > 4096 {
		l.weak = map[string]weakSeen{}
	}
	l.weak[k] = cur
	return false
}

// mailboxStopBlocked reports whether the Stop event was answered with a block,
// which makes it a continuation of the turn rather than a turn end (D3).
func mailboxStopBlocked(data map[string]interface{}) bool {
	b, _ := data[stopBlockKey].(bool)
	return b
}

// mailboxStopBlock asks the engine whether a Stop must be answered with a
// block because mail is waiting. Stop events only.
func (s *Server) mailboxStopBlock(event hook.HookEvent, data map[string]interface{}) (bool, string) {
	if s.wakeEngine == nil || event.HookEventName != "Stop" || event.SessionID == "" || s.preEnriched(data) {
		return false, ""
	}
	root, name := s.mailboxCaller(event, data)
	k := root + "|" + name
	if marker, _ := data["_stop_block"].(float64); marker != 1 {
		if s.stopLedger.recentlyBlocked(k, time.Now()) {
			data[stopBlockKey] = true
		}
		return false, ""
	}
	block, reason := s.wakeEngine.StopDecision(context.Background(), root, name, event.StopHookActive)
	if block {
		s.stopLedger.noteBlocked(k, time.Now())
	} else {
		s.stopLedger.clearBlocked(k)
	}
	return block, reason
}

// observeWake feeds the engine's presence tracker and keeps the wake-target
// registry current from hook events.
func (s *Server) observeWake(r *http.Request, event hook.HookEvent, data map[string]interface{}, stopBlocked bool) {
	eng := s.wakeEngine
	if eng == nil || s.preEnriched(data) || event.SessionID == "" {
		return
	}
	root, name := s.mailboxCaller(event, data)
	now := time.Now()
	eng.Seen(root, name, now)
	switch event.HookEventName {
	case "UserPromptSubmit", "SubagentStart":
		eng.TurnStarted(root, name, now)
	case "Stop":
		if !stopBlocked {
			eng.TurnEnded(root, name, now)
		}
	case "SubagentStop":
		if event.AgentType != "" && !stopBlocked {
			eng.TurnEnded(root, name, now)
		}
	}
	if !s.cfg.Mailbox.Wake.Enabled {
		return
	}
	if hookdOwnEvent(event.HookEventName) {
		return
	}
	t := s.wakeTargetFor(r, event, data, root, name)
	if t == nil {
		return
	}
	if t.Reach == mailbox.ReachNone && weakReason(t.Reason) &&
		(s.stopLedger.weakFresh(root+"|"+name, t, now) || s.hasLiveRegistration(root, name)) {
		slog.Debug("mailbox wake: weak registration would replace a live row", "root", root, "name", name, "reason", t.Reason)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), wakeRegisterTimeout)
	defer cancel()
	if err := eng.RegisterAt(ctx, *t, event.HookEventName == "SessionStart"); err != nil {
		slog.Debug("mailbox wake register", "root", root, "name", name, "error", err)
	}
}

// hookdOwnEventKinds are the records hookd posts to its own /event over
// loopback: the WMS observer's WMSStatusChange and WMSFocusChange
// (wms.HookObserver) and the mailbox observer's MailboxEvent
// (mailbox.Observer). TestHookdOwnEventKindsAreEnumerated fails when a
// hook_event_name literal appears in non-test code that is neither here nor
// recorded there as never posted to /event, so a new observer cannot silently
// reintroduce the defect this list closes.
//
// Read-only: nothing mutates it, and the enumeration test reads this same
// object on purpose. Its oracle is the source tree, not a copy of the list, so
// "the list is wrong relative to reality" is exactly what it reports; a second
// hand-maintained copy in the test could drift, and the guard reading a
// different list than the one declared is impossible by construction. A test
// that mutates it must restore it.
var hookdOwnEventKinds = map[string]bool{
	"WMSStatusChange": true,
	"WMSFocusChange":  true,
	"MailboxEvent":    true,
}

// hookdOwnEvent reports whether the event kind is one hookd posts about itself.
// Such a record carries the hub's own _host and the CALLER's session id, so
// hubLocal calls it local by construction, and it carries no pid and no
// agent_type: left to register, it overwrites a remote lead's hub_not_local row
// with a hub-local no_pid one until that lead's next real hook event.
//
// Where the line is: a self-posted record DOES evidence that the caller was
// active, which is why eng.Seen and the turn-state switch in observeWake stay
// above this guard, and it does NOT evidence a process identity, which is why
// registration is skipped. A future guard belongs on that side of the line.
//
// Why MailboxEvent is on the list: the principle (a record hookd posts about
// itself describes no agent's process), not the measured flip. On a remote
// host the observed MailboxEvent lines carried that remote host's name, because
// canonicalMailboxEmitter rewrites _host from the caller's roster row, so they
// produced the correct hub_not_local; the flip to no_pid/host=<hub> came from the two WMS kinds,
// whose records are not rewritten. MailboxEvent can still flip a row when the
// roster row does not resolve. Skipping it loses no correct registration: a
// Claude Code caller's PreToolUse always precedes its MCP call, and the record
// carries no _runtime or pid.
//
// The test is the exact event kind, never a host, an address or a pid: those
// are what these packets lie with. It cannot be used to suppress anyone else's
// registration: a real agent's hook events carry the kinds Claude Code sends,
// and a client that labels its own packet with one of these only stops that
// packet from registering itself. Anything else, including any other spelling
// or an unrecognised kind, is treated as a real event and registers as before.
func hookdOwnEvent(kind string) bool {
	return hookdOwnEventKinds[kind]
}

// wakeTargetFor builds the registration for this event, or nil when the event
// names no single wakeable agent: the lead's own events about an in-process
// teammate, a lead payload describing some other agent, a backend that is
// neither a lead, a pane main thread nor an Agent-tool subagent.
//
// An agent with no wake channel is NOT one of those cases and does register:
// in-process teammates, Agent-tool subagents and non-hub-local processes each
// get a row with Reach none and the reason why. Registering it is the point —
// an absent row makes the queue report not_registered, which is also what an
// agent that never posted a hook event looks like, and the identity in the row
// (pid, session id, permission mode, host) is what any future transport needs.
// Nothing here is woken; Reach is the only thing that decides that.
func (s *Server) wakeTargetFor(r *http.Request, event hook.HookEvent, data map[string]interface{}, root, name string) *mailbox.WakeTarget {
	local := s.hubLocal(r, data)
	perm, _ := data["permission_mode"].(string)
	host := hostFromData(data, s.cfg.Host)

	if rt, _ := data["_runtime"].(string); rt == "codex" {
		if !local {
			return &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeCodex,
				Backend: BackendLead, Reach: mailbox.ReachNone, Reason: mailbox.ReasonHubNotLocal, Host: host}
		}
		t := &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeCodex,
			Backend: BackendLead, Reach: mailbox.ReachAppServer, SessionID: event.SessionID,
			PermissionMode: perm, Host: host}
		if event.AgentID != "" {
			return nil
		}
		return t
	}

	id := resolveIdentity(event, data)
	if id.Backend == BackendInProcess {
		if name == mcpmailbox.LeadName || event.AgentType == "" {
			return nil
		}
		if s.cfg.Mailbox.Wake.Mod && event.AgentID != "" && event.SessionID != "" && s.isInProcessTeammate(event, data) {
			// Join A: (session_id, agent_id). The row says which channel the
			// teammate is on, not whether it is healthy: Verify answers that
			// per wake. ReachMod is not ReachNone, so this row never goes
			// through weakFresh and its identity is never up to weakRecheck
			// stale; sameTarget compares AgentID, so a changed agent id is a
			// new registration. Agent-tool subagents are not registered here
			// (v1 revives no finished subagent), and an event without an
			// agent_id falls through to the weak row below, which the
			// live-row guard keeps from replacing this one.
			if !local {
				// The subscription channel is hub-local only in v1: a remote
				// may register its identity, but holds no subscription, so the
				// row must not claim a reach the hub will not serve. Same
				// shape as the Codex branch above.
				return &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
					Backend: id.Backend, Reach: mailbox.ReachNone, Reason: mailbox.ReasonHubNotLocal,
					SessionID: event.SessionID, AgentID: event.AgentID, Host: host}
			}
			return &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
				Backend: id.Backend, Reach: mailbox.ReachMod, SessionID: event.SessionID, AgentID: event.AgentID, Host: host}
		}
		return &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
			Backend: id.Backend, Reach: mailbox.ReachNone, Reason: mailbox.ReasonInProcess, Host: host}
	}
	if id.Backend == BackendSubagent {
		// An Agent-tool subagent is a thread in its spawner's process, so it
		// has no wake channel of its own — but it is a real, mailable agent,
		// and saying "subagent" is not the same as saying "not_registered".
		// No pid: _claude_pid would be the spawner's, and a pid that addresses
		// someone else is worse than none.
		if name == mcpmailbox.LeadName {
			// Same guard as the in-process branch above: a weak row must never
			// land on the lead's own mailbox key.
			return nil
		}
		return &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
			Backend: id.Backend, Reach: mailbox.ReachNone, Reason: mailbox.ReasonSubagent, Host: host}
	}
	if id.Backend != BackendPane && id.Backend != BackendLead {
		return nil
	}
	if id.Backend == BackendLead {
		if event.AgentID != "" || event.TeammateName != "" || name != mcpmailbox.LeadName ||
			event.HookEventName == "TeammateIdle" || event.HookEventName == "TaskCompleted" {
			return nil
		}
	}
	// Identity first, reachability second. Every field below is known from the
	// event itself whether or not the hub can reach the host, so fill it once
	// and let Reach alone decide whether anything is woken.
	t := &mailbox.WakeTarget{SessionRoot: root, AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
		Backend: id.Backend, Host: host, SessionID: event.SessionID, PermissionMode: perm}
	if id.Backend == BackendPane {
		t.ParentSessionID, _ = data["_parent_session_id"].(string)
	}
	pid, hasPID := claudePID(data)
	t.PID = pid
	if !local {
		// The hub has no channel to this host today. Record what the agent
		// told us anyway — the pid is valid on ITS host, and a later transport
		// that runs there is the consumer. Reach stays none, so this target is
		// no more wakeable than before and the caller is still told to poke.
		t.Reach, t.Reason = mailbox.ReachNone, mailbox.ReasonHubNotLocal
		return t
	}
	if perm == "bypassPermissions" {
		// Checked before the pid: the permission mode is a property of the
		// session that the event states outright, so it is the more specific
		// truth and must not be displaced by "we could not find a pid" on an
		// event that happens to carry none.
		t.Reach, t.Reason = mailbox.ReachNone, mailbox.ReasonBypass
		return t
	}
	if !hasPID {
		// Hub-local, but the client's ancestry walk found no claude pid, so
		// there is no socket to address. The walk fails toward no identity by
		// design (internal/hook/parentargs.go); record that it happened rather
		// than dropping the registration without a trace. weakReason keeps
		// this row from displacing one that can be woken.
		t.Reach, t.Reason = mailbox.ReachNone, mailbox.ReasonNoPID
		return t
	}
	t.Reach = mailbox.ReachSocket
	return t
}

// claudePID reads the hook client's _claude_pid. JSON numbers arrive as
// float64, so a non-integral or out-of-range value is rejected rather than
// truncated into some other process's pid.
func claudePID(data map[string]interface{}) (int, bool) {
	v, ok := data["_claude_pid"].(float64)
	if !ok || v <= 1 || v != float64(int(v)) {
		return 0, false
	}
	return int(v), true
}

// hubLocal reports whether the event came from a process on this host: the
// claimed host is hookd's own AND the TCP source is loopback or one of
// hookd's own interface addresses.
func (s *Server) hubLocal(r *http.Request, data map[string]interface{}) bool {
	if hostFromData(data, s.cfg.Host) != shortHostname(s.cfg.Host) {
		return false
	}
	if r == nil {
		return false
	}
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		h = r.RemoteAddr
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	return s.localAddrs.has(ip)
}

type localAddrCache struct {
	mu      sync.Mutex
	at      time.Time
	addrs   []net.IP
	lookup  func() ([]net.Addr, error)
	nowFunc func() time.Time
}

func (c *localAddrCache) has(ip net.IP) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.nowFunc != nil {
		now = c.nowFunc()
	}
	if c.addrs == nil || now.Sub(c.at) > hubAddrCacheTTL {
		lookup := net.InterfaceAddrs
		if c.lookup != nil {
			lookup = c.lookup
		}
		c.addrs = []net.IP{}
		if as, err := lookup(); err == nil {
			for _, a := range as {
				switch v := a.(type) {
				case *net.IPNet:
					c.addrs = append(c.addrs, v.IP)
				case *net.IPAddr:
					c.addrs = append(c.addrs, v.IP)
				}
			}
		}
		c.at = now
	}
	for _, a := range c.addrs {
		if a.Equal(ip) {
			return true
		}
	}
	return false
}

// rosterDirectory is the engine's roster view: a recipient is pokeable when
// SendMessage can address it.
type rosterDirectory struct{ s *Server }

func (d rosterDirectory) Pokeable(ctx context.Context, root, name string) (bool, error) {
	teammate, _, ok := d.s.rosterTarget(ctx, root, "", name)
	if !ok {
		return false, nil
	}
	return teammate, nil
}

// weakReason marks registrations that record only "this key cannot be woken
// from here" and so must never replace a row that can.
//
// Every reason wakeTargetFor can set on an unreachable row belongs here except
// ReasonBypass, which is a property of the live session itself rather than a
// limit of the observer, and so is allowed to demote a reachable row.
// IsHubNotLocal covers both the current spelling and the legacy "remote" one
// still held by rows older hubs wrote.
func weakReason(reason string) bool {
	return mailbox.IsHubNotLocal(reason) ||
		reason == mailbox.ReasonInProcess ||
		reason == mailbox.ReasonSubagent ||
		reason == mailbox.ReasonNoPID
}

func (s *Server) hasLiveRegistration(root, name string) bool {
	if s.mailboxStore == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), wakeRegisterTimeout)
	defer cancel()
	cur, err := s.mailboxStore.GetWakeTarget(ctx, root, name)
	return err == nil && cur != nil && cur.Reach != mailbox.ReachNone
}
