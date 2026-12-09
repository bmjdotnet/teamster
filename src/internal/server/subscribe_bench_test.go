package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/observability"
)

func newBenchServer(b *testing.B, enabled bool) *Server {
	b.Helper()
	f, err := os.CreateTemp(b.TempDir(), "hookd-*.jsonl")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	s := &Server{
		cfg:     config.Config{Host: "testhost", DataDir: b.TempDir()},
		logFile: f,
		metrics: observability.NewMetrics(prometheus.NewRegistry()),
		sessions: observability.NewSessionTracker(
			"testhost", 5*time.Minute, 30*time.Second, nil,
		),
	}
	s.bus.subscribers = make(map[uint64]chan ssePayload)
	s.cfg.Mailbox.Subscribe.Enabled = enabled
	s.openSubscribe()
	b.Cleanup(func() { close(s.subSweepStop); s.subCreds.Close(); s.subHub.Close() })
	if why := s.subCreds.Disabled(); why != "" {
		b.Fatalf("cannot hold credentials: %s", why)
	}
	return s
}

func post(b *testing.B, s *Server, body []byte) {
	req := httptest.NewRequest("POST", "/event", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	s.handleEvent(rec, req)
	if rec.Code != 200 {
		b.Fatalf("status %d", rec.Code)
	}
}

// End-to-end handleEvent with the channel off, and on with every session's
// credential already in place (the steady state). The difference between the
// rows is what the feature costs each hook event.
func BenchmarkHandleEvent(b *testing.B) {
	for _, tc := range []struct {
		name     string
		enabled  bool
		sessions int
	}{
		{"feature-off/sessions=1", false, 1},
		{"feature-off/sessions=2000", false, 2000},
		{"feature-on/sessions=1", true, 1},
		{"feature-on/sessions=2000", true, 2000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := newBenchServer(b, tc.enabled)
			bodies := make([][]byte, tc.sessions)
			for i := range bodies {
				bodies[i], _ = json.Marshal(map[string]interface{}{
					"hook_event_name": "UserPromptSubmit",
					"session_id":      fmt.Sprintf("1f958e70-ee79-4a84-be57-%012d", i)})
				post(b, s, bodies[i]) // warm: issue the credential
			}
			if tc.enabled && s.subCreds.Count() != tc.sessions {
				b.Fatalf("warm-up issued %d credentials, want %d", s.subCreds.Count(), tc.sessions)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				post(b, s, bodies[i%tc.sessions])
			}
		})
	}
}

// The part of the hook added to /event, in isolation.
func BenchmarkIssueSubscribeCredential(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled=%v", enabled), func(b *testing.B) {
			s := newBenchServer(b, enabled)
			req := httptest.NewRequest("POST", "/event", nil)
			req.RemoteAddr = "127.0.0.1:5555"
			var ev = struct{}{}
			_ = ev
			event := hookEventFor("1f958e70-ee79-4a84-be57-000000000000")
			data := map[string]interface{}{}
			s.issueSubscribeCredential(req, event, data) // warm
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.issueSubscribeCredential(req, event, data)
			}
		})
	}
}

func hookEventFor(session string) hook.HookEvent {
	return hook.HookEvent{SessionID: session, HookEventName: "UserPromptSubmit"}
}
