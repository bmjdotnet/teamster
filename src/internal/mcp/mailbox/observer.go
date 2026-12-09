package mailbox

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"time"
)

// Observer posts MailboxEvent records to hookd's /event endpoint so the
// result-side numbers appear in the activity feed. Best-effort: failures are
// logged and never reach the caller.
type Observer struct {
	serverURL string
	host      string
	client    *http.Client
}

// NewObserver creates an Observer posting to serverURL (hookd's /event URL).
// An empty host falls back to the OS hostname.
func NewObserver(serverURL, host string) *Observer {
	if host == "" {
		host, _ = os.Hostname()
	}
	if host == "" {
		host = "linux"
	}
	return &Observer{serverURL: serverURL, host: host, client: &http.Client{Timeout: 2 * time.Second}}
}

// Post sends the record in the background (fire and forget).
func (o *Observer) Post(record map[string]interface{}) {
	if o == nil || o.serverURL == "" {
		return
	}
	go o.PostSync(record)
}

// PostSync sends the record and reports whether it landed with a 2xx.
func (o *Observer) PostSync(record map[string]interface{}) bool {
	if o == nil || o.serverURL == "" {
		return false
	}
	record["_host"] = o.host
	record["hook_event_name"] = "MailboxEvent"
	record["ts"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	body, err := json.Marshal(record)
	if err != nil {
		slog.Warn("mailbox observer: marshal failed", "err", err)
		return false
	}
	req, err := http.NewRequest(http.MethodPost, o.serverURL, bytes.NewReader(body))
	if err != nil {
		slog.Warn("mailbox observer: build request failed", "err", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		slog.Warn("mailbox observer: post failed", "err", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		slog.Warn("mailbox observer: non-2xx", "status", resp.StatusCode)
		return false
	}
	return true
}
