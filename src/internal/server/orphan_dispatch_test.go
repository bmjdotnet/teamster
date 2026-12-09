package server

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/observability"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/wms"
	"github.com/prometheus/client_golang/prometheus"
)

// newOrphanTestServer wires a real sqlite store and a FRESH session tracker.
// A fresh tracker is exactly the state hookd is in after the 5-minute sweeper
// has evicted an idle (session, agent) key, or after a hookd restart: the
// in-memory WMS refs are gone while the durable focus intervals remain.
func newOrphanTestServer(t *testing.T) *Server {
	t.Helper()
	st, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	f, err := os.CreateTemp(t.TempDir(), "hookd-*.jsonl")
	if err != nil {
		t.Fatalf("create temp log: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	s := &Server{
		cfg:      config.Config{Host: "testhost"},
		logFile:  f,
		metrics:  observability.NewMetrics(prometheus.NewRegistry()),
		sessions: observability.NewSessionTracker("testhost", 5*time.Minute, 30*time.Second, nil),
		obsStore: st,
	}
	s.bus.subscribers = make(map[uint64]chan ssePayload)
	return s
}

func openFocus(t *testing.T, s *Server, session, agent, entityType, id string) {
	t.Helper()
	key := store.SessionKey{SessionID: session, AgentName: agent}
	if err := s.obsStore.OpenFocusInterval(context.Background(), key, entityType, id); err != nil {
		t.Fatalf("OpenFocusInterval(%s,%q,%s): %v", session, agent, id, err)
	}
}

func sendMessage(t *testing.T, s *Server, session, agentType, to, msg string) string {
	t.Helper()
	ev := map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      session,
		"tool_name":       "SendMessage",
		"tool_input":      map[string]interface{}{"to": to, "message": msg},
	}
	if agentType != "" {
		ev["agent_type"] = agentType
	}
	ctx, _ := postEvent(t, s, ev)["additionalContext"].(string)
	return ctx
}

func TestOrphanDispatch_Predicate(t *testing.T) {
	const sess = "sess-lead"
	cases := []struct {
		name      string
		setup     func(t *testing.T, s *Server)
		session   string
		agentType string
		to        string
		wantWarn  bool
	}{
		{
			name: "lead poke about existing WU, lead focus on outcome, memory evicted",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, sess, "", wms.EntityOutcome, "oc-1")
			},
			session: sess, to: "worker", wantWarn: false,
		},
		{
			name: "teammate reply to lead, only lead holds focus",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, sess, "", wms.EntityOutcome, "oc-1")
			},
			session: sess, agentType: "worker", to: "team-lead", wantWarn: false,
		},
		{
			name: "teammate to teammate after claim, claim-opened WU interval",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, sess, "@worker", wms.EntityWorkUnit, "wu-1")
			},
			session: sess, agentType: "worker", to: "peer", wantWarn: false,
		},
		{
			name: "pane teammate in its own session with its own claim",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, "sess-pane", "", wms.EntityWorkUnit, "wu-2")
			},
			session: "sess-pane", to: "team-lead", wantWarn: false,
		},
		{
			name:    "no focus anywhere in the session is a real orphan",
			setup:   func(t *testing.T, s *Server) {},
			session: sess, to: "worker", wantWarn: true,
		},
		{
			name: "focus held only by a different session does not count",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, "sess-other", "", wms.EntityOutcome, "oc-1")
			},
			session: sess, to: "worker", wantWarn: true,
		},
		{
			name: "closed focus interval does not count",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, sess, "", wms.EntityOutcome, "oc-1")
				if err := s.obsStore.CloseFocusInterval(context.Background(), store.SessionKey{SessionID: sess}); err != nil {
					t.Fatalf("close: %v", err)
				}
			},
			session: sess, to: "worker", wantWarn: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrphanTestServer(t)
			tc.setup(t, s)
			time.Sleep(2 * time.Millisecond)
			got := strings.Contains(sendMessage(t, s, tc.session, tc.agentType, tc.to, "check your mailbox"), orphanDispatchWarning)
			if got != tc.wantWarn {
				t.Fatalf("warned = %v, want %v", got, tc.wantWarn)
			}
		})
	}
}

func TestOrphanDispatch_InMemoryRefSuppressesWithoutStore(t *testing.T) {
	s := newTestServer(t)
	postEvent(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      "sess-mem",
		"tool_name":       "mcp__wms__wms_setFocus",
		"tool_input":      map[string]interface{}{"entityType": "outcome", "entityID": "oc-1", "focus": "x"},
	})
	if ctx := sendMessage(t, s, "sess-mem", "", "worker", "go"); strings.Contains(ctx, orphanDispatchWarning) {
		t.Fatalf("in-memory focus should suppress the warning, got %q", ctx)
	}
}

func TestOrphanDispatch_StoreErrorDoesNotWarn(t *testing.T) {
	s := newOrphanTestServer(t)
	s.obsStore.Close()
	if ctx := sendMessage(t, s, "sess-err", "", "worker", "go"); strings.Contains(ctx, orphanDispatchWarning) {
		t.Fatalf("an unreadable store must not produce a false orphan warning, got %q", ctx)
	}
}

func paneSend(t *testing.T, s *Server, session, parentHint string) bool {
	t.Helper()
	ev := map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      session,
		"agent_type":      "worker",
		"tool_name":       "SendMessage",
		"tool_input":      map[string]interface{}{"to": "team-lead", "message": "check your mailbox"},
	}
	if parentHint != "" {
		ev["_parent_session_id"] = parentHint
	}
	ctx, _ := postEvent(t, s, ev)["additionalContext"].(string)
	return strings.Contains(ctx, orphanDispatchWarning)
}

func TestOrphanDispatch_PaneTeammateLineageRoot(t *testing.T) {
	const lead, pane = "sess-lead", "sess-pane"
	cases := []struct {
		name     string
		setup    func(t *testing.T, s *Server)
		hint     string
		wantWarn bool
	}{
		{
			name:  "pane teammate before claim, argv hint names a lead with focus",
			setup: func(t *testing.T, s *Server) { openFocus(t, s, lead, "", wms.EntityOutcome, "oc-1") },
			hint:  lead, wantWarn: false,
		},
		{
			name: "pane teammate before claim, root learned from earlier events",
			setup: func(t *testing.T, s *Server) {
				openFocus(t, s, lead, "", wms.EntityOutcome, "oc-1")
				s.learnedRoots.put(pane, lead, time.Now())
			},
			wantWarn: false,
		},
		{
			name: "lead focus only in tracker memory still counts",
			setup: func(t *testing.T, s *Server) {
				postEvent(t, s, map[string]interface{}{
					"hook_event_name": "PreToolUse",
					"session_id":      lead,
					"tool_name":       "mcp__wms__wms_setFocus",
					"tool_input":      map[string]interface{}{"entityType": "outcome", "entityID": "oc-1", "focus": "x"},
				})
			},
			hint: lead, wantWarn: false,
		},
		{
			name:  "real orphan: pane teammate whose lead holds no focus",
			setup: func(t *testing.T, s *Server) {},
			hint:  lead, wantWarn: true,
		},
		{
			name:     "real orphan: no lineage root known",
			setup:    func(t *testing.T, s *Server) { openFocus(t, s, lead, "", wms.EntityOutcome, "oc-1") },
			wantWarn: true,
		},
		{
			name:  "a hint naming the session itself is not a root",
			setup: func(t *testing.T, s *Server) {},
			hint:  pane, wantWarn: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrphanTestServer(t)
			tc.setup(t, s)
			time.Sleep(2 * time.Millisecond)
			if got := paneSend(t, s, pane, tc.hint); got != tc.wantWarn {
				t.Fatalf("warned = %v, want %v", got, tc.wantWarn)
			}
		})
	}
}
