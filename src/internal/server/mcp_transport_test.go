package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPHTTPHandlersIgnoreHubSessionFile pins the call-site wiring of
// handleMCPRoster and handleMCPHealth to the HTTP entry points: a remote
// caller with no session id of its own must not be scoped by the hub's
// ~/.claude/current-session-id. Reverting either handler to HandleToolCall
// makes the caller inherit the file's session, so it sees one team's agent
// instead of both.
//
// There is no positive control in this test. That this fixture's session file
// is actually read (so "sees 2" is not vacuous) is pinned by
// TestListAgentsSessionFileScopesStdioButNotHTTP in internal/mcp/roster and
// internal/mcp/health, which assert the stdio path IS scoped to 1 by the same
// fixture shape. Do not delete or rewrite those without revisiting this test.
func TestMCPHTTPHandlersIgnoreHubSessionFile(t *testing.T) {
	ms := openTestObsStore(t)
	gs := newFakeGaugeStore()
	seedHealthAPIAgent(t, ms, gs, "r-alpha", "sess-alpha", "", "alpha", 10.0)
	seedHealthAPIAgent(t, ms, gs, "r-beta", "sess-beta", "", "beta", 20.0)

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "current-session-id"), []byte("sess-alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{obsStore: ms, gaugeStore: gs}

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		tool    string
	}{
		{"roster", s.handleMCPRoster, "roster_listAgents"},
		{"health", s.handleMCPHealth, "health_listAgents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, _ := json.Marshal(map[string]interface{}{
				"name":      tc.tool,
				"arguments": map[string]interface{}{},
			})
			body, _ := json.Marshal(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params":  json.RawMessage(params),
			})
			req := httptest.NewRequest(http.MethodPost, "/mcp/"+tc.name, strings.NewReader(string(body)))
			rec := httptest.NewRecorder()
			tc.handler(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
				Error json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v (body: %s)", err, rec.Body.String())
			}
			if len(resp.Result.Content) != 1 {
				t.Fatalf("no result content (error: %s, body: %s)", resp.Error, rec.Body.String())
			}
			var views []struct {
				TeamName string `json:"team_name"`
			}
			if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &views); err != nil {
				t.Fatalf("unmarshal views: %v (text: %s)", err, resp.Result.Content[0].Text)
			}
			if len(views) != 2 {
				t.Fatalf("HTTP caller saw %d agents, want 2 (scoped by the hub's session file?): %+v", len(views), views)
			}
		})
	}
}
