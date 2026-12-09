package server

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
)

func mailboxRPC(t *testing.T, s *Server, method string, params interface{}) map[string]interface{} {
	t.Helper()
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	rec := httptest.NewRecorder()
	s.handleMCPMailbox(rec, httptest.NewRequest("POST", "/mcp/mailbox", bytes.NewReader(body)))
	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestMailboxMCPEndpoint(t *testing.T) {
	s := newTestServer(t)

	if out := mailboxRPC(t, s, "tools/list", nil); out["error"] == nil {
		t.Fatalf("nil store should error: %v", out)
	}

	dbPath := filepath.Join(t.TempDir(), "mailbox.db")
	ms, err := mailboxsqlite.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	s.mailboxStore = ms

	init := mailboxRPC(t, s, "initialize", nil)
	if init["result"].(map[string]interface{})["serverInfo"].(map[string]interface{})["name"] != "mailbox-mcp" {
		t.Fatalf("initialize: %v", init)
	}
	list := mailboxRPC(t, s, "tools/list", nil)["result"].(map[string]interface{})["tools"].([]interface{})
	if len(list) != 5 {
		t.Fatalf("want 5 tools, got %d", len(list))
	}

	call := func(name string, args map[string]interface{}) map[string]interface{} {
		return mailboxRPC(t, s, "tools/call", map[string]interface{}{
			"name": name, "arguments": args, "_meta": map[string]interface{}{"session_id": "sess-A"},
		})
	}
	q := call("mailbox_queue", map[string]interface{}{"to": "store", "body": "hello"})
	if q["error"] != nil || !strings.Contains(q["result"].(map[string]interface{})["content"].([]interface{})[0].(map[string]interface{})["text"].(string), `"depth":1`) {
		t.Fatalf("queue: %v", q)
	}
	bad := call("mailbox_queue", map[string]interface{}{"to": "store"})
	if bad["error"].(map[string]interface{})["reason"] != "VALIDATION_ERROR" {
		t.Fatalf("validation error shape: %v", bad)
	}
	// "store" is a hook-verified caller: its PreToolUse reached hookd, so the
	// check-in resolves through the stash. The mail it pulls was queued by an
	// explicit-session caller and so is marked as coming from ~unverified.
	postMailboxPre(t, s, "toolu_store", map[string]interface{}{"session_id": "sess-A", "agent_type": "store"})
	ck := mailboxRPC(t, s, "tools/call", map[string]interface{}{
		"name": "mailbox_checkin", "arguments": map[string]interface{}{"agent": "store"},
		"_meta": map[string]interface{}{toolUseIDMetaKey: "toolu_store"},
	})
	text := ck["result"].(map[string]interface{})["content"].([]interface{})[0].(map[string]interface{})["text"].(string)
	if !strings.Contains(text, `"body":"hello"`) || !strings.Contains(text, `"from":"~unverified"`) {
		t.Fatalf("checkin: %v", ck)
	}
	if out := mailboxRPC(t, s, "bogus", nil); out["error"] == nil {
		t.Fatalf("unknown method: %v", out)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("mailbox.db missing: %v", err)
	}
}

func TestMailboxEventReachesFeed(t *testing.T) {
	s := newTestServer(t)
	postEvent(t, s, map[string]interface{}{
		"hook_event_name": "MailboxEvent", "session_id": "sess-A", "_host": "h",
		"_tool_tag": "MAIL", "_tool_display": "check in __@store__ (__1__ delivered)", "_agent_name": "store",
	})
	data, err := os.ReadFile(s.logFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(data))
	var rec map[string]interface{}
	if err := json.Unmarshal([]byte(line[strings.LastIndex(line, "\n")+1:]), &rec); err != nil {
		t.Fatalf("decode %q: %v", line, err)
	}
	if rec["tag"] != "MAIL" || rec["display"] != "check in __@store__ (__1__ delivered)" {
		t.Fatalf("record: %v", rec)
	}
}
