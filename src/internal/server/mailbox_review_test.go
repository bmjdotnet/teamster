package server

import (
	"context"
	"github.com/bmjdotnet/teamster/internal/hook"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

func TestMailboxPurgerStartedAndStoppedByServer(t *testing.T) {
	old := mailboxPurgeInterval
	mailboxPurgeInterval = 20 * time.Millisecond
	t.Cleanup(func() { mailboxPurgeInterval = old })

	s := newTestServer(t)
	s.cfg.DataDir = t.TempDir()
	s.cfg.ReadOnly = false
	s.cfg.Mailbox.PurgeGraceSeconds = 1
	s.openMailbox()
	if s.mailboxStore == nil || s.mailboxPurgeDone == nil {
		t.Fatal("openMailbox did not start the purger")
	}
	ctx := context.Background()
	if _, _, err := s.mailboxStore.Queue(ctx, &mailbox.Mail{SessionRoot: "R", ToName: "a", FromName: "b", Class: mailbox.ClassNormal, Body: "secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mailboxStore.Checkin(ctx, "R", "a", 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := s.mailboxStore.History(ctx, "R", "a", nil)
		if err == nil && h != nil && len(h.Mail) > 0 && h.Mail[0].Purged {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background purger never purged the delivered body")
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.mailboxPurgeStop()
	select {
	case <-s.mailboxPurgeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("purger did not stop after cancel")
	}
}

func TestMailboxSameTypeSubagentsDistinctViaHandleEvent(t *testing.T) {
	s := newModelCaptureTestServer(t)
	lf, err := os.CreateTemp(t.TempDir(), "events*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	s.logFile = lf
	s.subagentNames.record("S-sub", "Explore", "Explore", "orchestrator")
	s.subagentNames.record("S-sub", "Explore", "Explore", "orchestrator")
	for _, id := range []string{"aex-1", "aex-2"} {
		postRaw(t, s, map[string]interface{}{
			"hook_event_name": "SubagentStart", "session_id": "S-sub", "agent_type": "Explore", "agent_id": id})
	}
	names := map[string]bool{}
	for i, id := range []string{"aex-1", "aex-2"} {
		tu := []string{"toolu_s1", "toolu_s2"}[i]
		postMailboxPre(t, s, tu, map[string]interface{}{"session_id": "S-sub", "agent_type": "Explore", "agent_id": id})
		meta, err := metaOf(t, s, tu)
		if err != nil {
			t.Fatal(err)
		}
		names[meta["agent_name"].(string)] = true
	}
	if len(names) != 2 {
		t.Fatalf("same-type subagents must get distinct stashed names, got %v", names)
	}
}

func TestMailboxStashSkipsPreEnrichedAndUsesLearnedRoot(t *testing.T) {
	s := newTestServer(t)
	s.cfg.ReadOnly = true // relayed lines are only taken as-is on a replica
	// Relayed record carrying a (forgeable) _session_root: no stash.
	postMailboxPre(t, s, "toolu_relay", map[string]interface{}{
		"session_id": "S-x", "_session_root": "VICTIM", "tag": "MAIL", "display": "relayed"})
	if _, ok, exp := s.mailboxIdents.get("toolu_relay", time.Now()); ok || exp {
		t.Fatal("pre-enriched relay record must not be stashed")
	}

	// tmux teammate's own event teaches the root; its later subagent event
	// (no hint, no roster) must resolve to the lead's root, and so must the
	// explicit-session_id resolver.
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Read", "session_id": "S-tm",
		"_parent_session_id": "S-lead", "_agent_name": "@chunk", "_agent_name_src": "argv"})
	postMailboxPre(t, s, "toolu_sub", map[string]interface{}{"session_id": "S-tm", "agent_type": "Explore", "agent_id": "x1"})
	meta, err := metaOf(t, s, "toolu_sub")
	if err != nil || meta["session_root"] != "S-lead" {
		t.Fatalf("subagent of tmux teammate: %v %v", meta, err)
	}
	if got := s.mailboxSessionRoot("S-tm"); got != "S-lead" {
		t.Fatalf("mailboxSessionRoot(tmux session) = %q, want S-lead", got)
	}
}

func TestMailboxNudgerEvictsStaleState(t *testing.T) {
	s := newMailboxNudgeServer(t)
	s.mailboxNudger.state = map[string]*mailboxNudgeState{}
	old := time.Now().Add(-2 * mailboxNudgeStateTTL)
	for i := 0; i < 100; i++ {
		s.mailboxNudger.state[string(rune('a'+i%26))+time.Duration(i).String()] = &mailboxNudgeState{checkedAt: old}
	}
	preToolUse(t, s, "S-evict", "")
	if n := len(s.mailboxNudger.state); n > 5 {
		t.Fatalf("stale nudger state not evicted: %d entries", n)
	}
}

func writeKindSidecar(t *testing.T, transcript, agentID, kind string) {
	t.Helper()
	dir := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"taskKind":"` + kind + `"}`
	if err := os.WriteFile(filepath.Join(dir, "agent-"+agentID+".meta.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMailboxNameRespawnedTeammateKeepsSpawnName(t *testing.T) {
	s := newTestServer(t)
	transcript := filepath.Join(t.TempDir(), "sess.jsonl")
	writeKindSidecar(t, transcript, "tm-1", "in_process_teammate")
	writeKindSidecar(t, transcript, "tm-2", "in_process_teammate")
	writeKindSidecar(t, transcript, "ex-1", "local_agent")
	writeKindSidecar(t, transcript, "ex-2", "local_agent")

	cases := []struct{ tu, id, typ, rosterName, want string }{
		{"toolu_t1", "tm-1", "store", "@store", "store"},
		{"toolu_t2", "tm-2", "store", "@store-2", "store"}, // respawn: roster suffix dropped
		{"toolu_e1", "ex-1", "Explore", "@Explore", "Explore"},
		{"toolu_e2", "ex-2", "Explore", "@Explore-2", "Explore-2"},
	}
	for _, c := range cases {
		postMailboxPre(t, s, c.tu, map[string]interface{}{
			"session_id": "S-r", "agent_type": c.typ, "agent_id": c.id,
			"_agent_name": c.rosterName, "transcript_path": transcript})
		meta, err := metaOf(t, s, c.tu)
		if err != nil || meta["agent_name"] != c.want {
			t.Errorf("%s: agent_name = %v (err %v), want %q", c.tu, meta["agent_name"], err, c.want)
		}
		// Name parity: the nudge / poke-stamp name must equal the stash name.
		ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "S-r", AgentType: c.typ, AgentID: c.id, TranscriptPath: transcript}
		_, callerName := s.mailboxCaller(ev, map[string]interface{}{"_agent_name": c.rosterName})
		if callerName != strings.ToLower(c.want) {
			t.Errorf("%s: mailboxCaller name = %q, stash name = %q (must agree)", c.tu, callerName, c.want)
		}
	}
}

func TestMailboxNameForwardedTaskKind(t *testing.T) {
	s := newTestServer(t)
	// transcript_path points at a place with no readable sidecar (remote host).
	tp := filepath.Join(t.TempDir(), "none.jsonl")
	post := func(tu, id, kind string) string {
		ev := map[string]interface{}{"session_id": "S-fk", "agent_type": "store", "agent_id": id,
			"_agent_name": "@store-2", "transcript_path": tp}
		if kind != "" {
			ev["_task_kind"] = kind
		}
		postMailboxPre(t, s, tu, ev)
		meta, err := metaOf(t, s, tu)
		if err != nil {
			t.Fatal(err)
		}
		return meta["agent_name"].(string)
	}
	if got := post("toolu_k1", "r-1", "in_process_teammate"); got != "store" {
		t.Errorf("forwarded teammate kind: name = %q, want spawn name store", got)
	}
	if got := post("toolu_k2", "r-2", ""); got != "store-2" {
		t.Errorf("no kind forwarded: name = %q, want roster name store-2", got)
	}
	// A readable local sidecar beats a forwarded claim.
	real := filepath.Join(t.TempDir(), "real.jsonl")
	writeKindSidecar(t, real, "r-3", "local_agent")
	postMailboxPre(t, s, "toolu_k3", map[string]interface{}{"session_id": "S-fk", "agent_type": "store", "agent_id": "r-3",
		"_agent_name": "@store-3", "transcript_path": real, "_task_kind": "in_process_teammate"})
	if meta, _ := metaOf(t, s, "toolu_k3"); meta["agent_name"] != "store-3" {
		t.Errorf("local sidecar must win over forwarded kind: %v", meta["agent_name"])
	}
}

func TestMailboxSidecarNegativeCache(t *testing.T) {
	s := newTestServer(t)
	tp := filepath.Join(t.TempDir(), "neg.jsonl")
	ev := hook.HookEvent{SessionID: "S-n", AgentType: "store", AgentID: "n-1", TranscriptPath: tp}
	if s.isInProcessTeammate(ev, map[string]interface{}{}) {
		t.Fatal("no sidecar: not a teammate")
	}
	writeKindSidecar(t, tp, "n-1", "in_process_teammate")
	if s.isInProcessTeammate(ev, map[string]interface{}{}) {
		t.Fatal("negative result must be cached (sidecar appeared within the TTL)")
	}
	key := "S-n|n-1"
	s.agentKinds.mu.Lock()
	s.agentKinds.m[key] = agentKind{until: time.Now().Add(-time.Second)}
	s.agentKinds.mu.Unlock()
	if !s.isInProcessTeammate(ev, map[string]interface{}{}) {
		t.Fatal("expired negative entry must re-read the sidecar")
	}
}

// TestMailboxForwardedKindWhileMissCached covers the steady state for remote
// teammates: the hub cannot read the sidecar, the first lookup caches a miss
// (kindNegativeTTL), and every later call inside that window must still use
// the client-forwarded _task_kind.
func TestMailboxForwardedKindWhileMissCached(t *testing.T) {
	s := newTestServer(t)
	tp := filepath.Join(t.TempDir(), "remote.jsonl") // no sidecar on the hub
	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "S-rm", AgentType: "store", AgentID: "rm-1", TranscriptPath: tp}
	data := map[string]interface{}{"_agent_name": "@store-2", "_task_kind": "in_process_teammate"}

	for i := 0; i < 2; i++ {
		if got := s.mailboxAgentName(ev, data); got != "store" {
			t.Fatalf("call %d: name = %q, want spawn name store", i+1, got)
		}
		s.agentKinds.mu.Lock()
		e, ok := s.agentKinds.m["S-rm|rm-1"]
		s.agentKinds.mu.Unlock()
		if !ok || e.until.IsZero() || !time.Now().Before(e.until) {
			t.Fatalf("call %d: expected a live negative cache entry, got %+v ok=%v", i+1, e, ok)
		}
	}

	// Without the forwarded kind the cached miss must not make it a teammate.
	if got := s.mailboxAgentName(ev, map[string]interface{}{"_agent_name": "@store-2"}); got != "store-2" {
		t.Fatalf("no forwarded kind inside the cache window: name = %q, want store-2", got)
	}
	// And a forwarded non-teammate kind keeps the roster name.
	if got := s.mailboxAgentName(ev, map[string]interface{}{"_agent_name": "@store-2", "_task_kind": "local_agent"}); got != "store-2" {
		t.Fatalf("forwarded local_agent: name = %q, want store-2", got)
	}
}
