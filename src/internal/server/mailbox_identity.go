package server

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
)

const (
	mailboxToolPrefix  = "mcp__mailbox__"
	toolUseIDMetaKey   = "claudecode/toolUseId"
	mailboxStashTTL    = 15 * time.Minute
	mailboxStashWait   = 2 * time.Second
	mailboxStashPoll   = 25 * time.Millisecond
	mailboxStashMaxLen = 4096
)

// mailboxIdent is the hook-derived identity of one mcp__mailbox__* tool call.
type mailboxIdent struct {
	SessionID   string
	SessionRoot string
	AgentType   string
	AgentID     string
	AgentName   string // resolved roster display name, no leading "@"; empty for the lead
	expires     time.Time
}

// mailboxIdentStash maps Claude Code's tool_use_id (from the PreToolUse hook)
// to the caller's identity. Claude Code's HTTP MCP request carries only that
// id in _meta["claudecode/toolUseId"], so this correlation is the only way
// hookd learns who is calling. Entries are not consumed on read (a client may
// retry the same tool use) and expire after mailboxStashTTL.
type mailboxIdentStash struct {
	mu sync.Mutex
	m  map[string]mailboxIdent
}

func (st *mailboxIdentStash) put(toolUseID string, id mailboxIdent, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.m == nil {
		st.m = make(map[string]mailboxIdent)
	}
	if len(st.m) >= mailboxStashMaxLen {
		for k, v := range st.m {
			if now.After(v.expires) {
				delete(st.m, k)
			}
		}
	}
	id.expires = now.Add(mailboxStashTTL)
	st.m[toolUseID] = id
}

// get reports the entry and whether it is live; expired is true when an entry
// existed but outlived mailboxStashTTL (a permission prompt held the tool call).
func (st *mailboxIdentStash) get(toolUseID string, now time.Time) (id mailboxIdent, ok, expired bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	id, found := st.m[toolUseID]
	if !found {
		return mailboxIdent{}, false, false
	}
	if now.After(id.expires) {
		return mailboxIdent{}, false, true
	}
	return id, true, false
}

// stashMailboxIdentity records the caller's identity for a PreToolUse of a
// mailbox tool. Must run after registration/lineage stamping so the resolved
// name and session root are in data.
func (s *Server) stashMailboxIdentity(event hook.HookEvent, data map[string]interface{}) {
	if event.HookEventName != "PreToolUse" || !strings.HasPrefix(event.ToolName, mailboxToolPrefix) {
		return
	}
	toolUseID, _ := data["tool_use_id"].(string)
	if toolUseID == "" || event.SessionID == "" {
		return
	}
	if s.preEnriched(data) {
		return
	}
	root := s.mailboxRootFor(event, data)
	s.mailboxIdents.put(toolUseID, mailboxIdent{
		SessionID:   event.SessionID,
		SessionRoot: root,
		AgentType:   event.AgentType,
		AgentID:     event.AgentID,
		AgentName:   s.mailboxAgentName(event, data),
	}, time.Now())
}

// mailboxVerifiedMetaKey marks a request whose identity hookd resolved from a
// PreToolUse it saw. It is stripped from every client request and set only on
// the stash path.
const mailboxVerifiedMetaKey = "identity_verified"

var (
	errMailboxIdentityMissing = errors.New("mailbox: cannot identify caller: no PreToolUse hook event with a matching tool_use_id reached hookd " +
		"(is the Teamster hook client installed and posting to this hookd?)")
	errMailboxIdentityExpired = errors.New("mailbox: cannot identify caller: the PreToolUse identity for this tool_use_id expired before the call arrived " +
		"(a permission prompt held longer than the stash TTL? allow mcp__mailbox__* in settings)")
)

// injectMailboxIdentity fills params._meta from the stash when the call came
// from Claude Code (toolUseId present, no explicit session_id). Explicit
// _meta.session_id from curl/Codex/scripts is left alone. wait bounds how long
// to poll for a PreToolUse that has not been processed yet.
func (s *Server) injectMailboxIdentity(raw json.RawMessage, wait time.Duration) (json.RawMessage, error) {
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw, nil
	}
	// encoding/json matches field names case-insensitively (and folds a few
	// non-ASCII look-alikes), so the mailbox's decoder would read "_META" as
	// _meta and "Identity_Verified" as identity_verified. Match the same way:
	// any spelling of _meta other than the exact one is dropped, and any
	// spelling of a trusted key is dropped from the exact one.
	stripped := false
	for k := range m {
		if k != "_meta" && strings.EqualFold(k, "_meta") {
			delete(m, k)
			stripped = true
		}
	}
	meta, _ := m["_meta"].(map[string]interface{})
	// Only hookd may name the scope and the sender: a client-supplied value is
	// forgeable, so it is discarded whether or not a stash entry is found.
	// agent_type is on the list because the mailbox falls back to it for the
	// sender name; and identity_verified because only hookd may say it.
	for k := range meta {
		for _, trusted := range []string{"session_root", "agent_name", "agent_id", "agent_type", mailboxVerifiedMetaKey} {
			if strings.EqualFold(k, trusted) {
				delete(meta, k)
				stripped = true
			}
		}
	}
	repack := func() (json.RawMessage, error) {
		if !stripped {
			return raw, nil
		}
		out, err := json.Marshal(m)
		if err != nil {
			return raw, nil
		}
		return out, nil
	}
	if sid, _ := meta["session_id"].(string); sid != "" {
		return repack()
	}
	toolUseID, _ := meta[toolUseIDMetaKey].(string)
	if toolUseID == "" {
		return repack()
	}
	deadline := time.Now().Add(wait)
	var id mailboxIdent
	for {
		got, ok, expired := s.mailboxIdents.get(toolUseID, time.Now())
		if ok {
			id = got
			break
		}
		if expired {
			return nil, errMailboxIdentityExpired
		}
		if !time.Now().Before(deadline) {
			return nil, errMailboxIdentityMissing
		}
		time.Sleep(mailboxStashPoll)
	}
	meta["session_id"] = id.SessionID
	// DO NOT DELETE THIS LINE AS REDUNDANT. It looks derivable from session_id and
	// it is not: it is the defence against a case-folded session_id. session_id is
	// deliberately NOT stripped (it is the legitimate trust-on-claim key), so a
	// client-sent "ſession_id" (U+017F) survives, and json.Marshal sorts map keys
	// by bytes, putting it AFTER "session_id" (0xC5 0xBF > 's'), so the mailbox's
	// case-folding decoder takes it LAST and it wins over the value set above.
	// session_root cannot be forged that way because every fold of it is deleted
	// above, and the mailbox scope comes from THIS assignment. Remove it and a
	// verified caller can name its own scope and read other assemblies' mail
	// bodies. If you change how session_id is handled, re-derive this first.
	meta["session_root"] = id.SessionRoot
	meta[mailboxVerifiedMetaKey] = true
	meta["agent_type"] = id.AgentType
	meta["agent_id"] = id.AgentID
	meta["agent_name"] = id.AgentName
	m["_meta"] = meta
	out, err := json.Marshal(m)
	if err != nil {
		return raw, nil
	}
	return out, nil
}

// mailboxRootFor is the mailbox scope for the agent behind a hook event: the
// roster-stamped lineage root, else the argv parent hint, else a root learned
// from the same session's earlier events (a tmux teammate's Agent-tool
// subagent, whose own row may not reach the teammate's root yet), else the
// session itself.
func (s *Server) mailboxRootFor(event hook.HookEvent, data map[string]interface{}) string {
	root, _ := data["_session_root"].(string)
	if root == "" || root == event.SessionID {
		if hint, _ := data["_parent_session_id"].(string); hint != "" {
			root = hint
		} else if r, ok := s.learnedRoots.get(event.SessionID, time.Now()); ok {
			root = r
		}
	}
	if root == "" {
		root = event.SessionID
	}
	return root
}

// mailboxPurgeInterval is a var so tests can shorten it.
var mailboxPurgeInterval = time.Minute

const learnedRootTTL = time.Hour

// learnedRootCache remembers, per session, a lineage root other than the
// session itself, as observed on that session's own enriched events.
type learnedRootCache struct {
	mu sync.Mutex
	m  map[string]learnedRoot
}

type learnedRoot struct {
	root    string
	expires time.Time
}

func (c *learnedRootCache) put(session, root string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]learnedRoot)
	}
	if len(c.m) >= mailboxStashMaxLen {
		for k, v := range c.m {
			if now.After(v.expires) {
				delete(c.m, k)
			}
		}
	}
	c.m[session] = learnedRoot{root: root, expires: now.Add(learnedRootTTL)}
}

func (c *learnedRootCache) get(session string, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[session]
	if !ok || now.After(v.expires) {
		return "", false
	}
	return v.root, true
}

// learnSessionRoot records a non-self root stamped on an event.
func (s *Server) learnSessionRoot(sessionID string, data map[string]interface{}) {
	if sessionID == "" {
		return
	}
	root, _ := data["_session_root"].(string)
	if root == "" || root == sessionID {
		root, _ = data["_parent_session_id"].(string)
	}
	if root != "" && root != sessionID {
		s.learnedRoots.put(sessionID, root, time.Now())
	}
}

const taskKindInProcessTeammate = "in_process_teammate"

// mailboxAgentName is the name an agent's mailbox lives under (no leading @).
//
//   - In-process Agent-Teams teammate: the spawn name SendMessage addresses
//     (hook agent_type, which on this backend holds the nickname), never the
//     de-duplicated "-N" roster suffix, so a respawn under the same name
//     inherits the mailbox. Signal: the agent's .meta.json sidecar has
//     taskKind "in_process_teammate".
//   - tmux teammate: the argv-derived name (_agent_name with
//     _agent_name_src "argv"), which is the spawn name and is never suffixed.
//   - Agent-tool subagent (and any agent whose sidecar is unreadable): the
//     unique roster name (explore, explore-2), keeping same-type subagents apart.
//   - Lead: "" (the mailbox layer maps it to team-lead).
func (s *Server) mailboxAgentName(event hook.HookEvent, data map[string]interface{}) string {
	if event.AgentType != "" && event.AgentID != "" && s.isInProcessTeammate(event, data) {
		return strings.TrimPrefix(event.AgentType, "@")
	}
	return strings.TrimPrefix(resolvedAgentName(data, event.AgentType), "@")
}

// kindNegativeTTL bounds how long an unreadable sidecar is remembered, so a
// hot path does not stat the filesystem on every tool call.
const kindNegativeTTL = 30 * time.Second

// isInProcessTeammate reads the agent's sidecar. A readable sidecar is cached
// per session+agent_id; a missing/unreadable one is cached negatively for
// kindNegativeTTL (a sidecar is written at spawn, so it can appear shortly
// after the first event). When the hub cannot read the sidecar itself (remote
// host), the client-forwarded _task_kind is used — the same trust level as the
// _parent_session_id hint; a readable local sidecar always wins.
func (s *Server) isInProcessTeammate(event hook.HookEvent, data map[string]interface{}) bool {
	forwarded := func() bool {
		k, _ := data["_task_kind"].(string)
		return k == taskKindInProcessTeammate
	}
	key := event.SessionID + "|" + event.AgentID
	now := time.Now()
	s.agentKinds.mu.Lock()
	e, ok := s.agentKinds.m[key]
	s.agentKinds.mu.Unlock()
	if ok {
		if e.until.IsZero() {
			return e.kind == taskKindInProcessTeammate
		}
		if now.Before(e.until) {
			return forwarded()
		}
	}
	if event.TranscriptPath == "" {
		return forwarded()
	}
	metaPath := filepath.Join(strings.TrimSuffix(event.TranscriptPath, ".jsonl"), "subagents", "agent-"+event.AgentID+".meta.json")
	meta, err := readSubagentMeta(metaPath)
	s.agentKinds.mu.Lock()
	if s.agentKinds.m == nil || len(s.agentKinds.m) >= mailboxStashMaxLen {
		s.agentKinds.m = make(map[string]agentKind)
	}
	if err != nil {
		s.agentKinds.m[key] = agentKind{until: now.Add(kindNegativeTTL)}
		s.agentKinds.mu.Unlock()
		return forwarded()
	}
	s.agentKinds.m[key] = agentKind{kind: meta.TaskKind}
	s.agentKinds.mu.Unlock()
	return meta.TaskKind == taskKindInProcessTeammate
}

type agentKind struct {
	kind  string
	until time.Time // zero for a readable sidecar; set for a negative entry
}

type agentKindCache struct {
	mu sync.Mutex
	m  map[string]agentKind
}
