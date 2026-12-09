// Package codexapp wakes an idle Codex thread through the Codex app-server
// control socket (turn/start). It implements wake.Waker.
package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

// OpTimeout bounds one whole connection: dial, handshake, request, response.
const OpTimeout = 2 * time.Second

// Waker talks to the app-server under codexHome. Each call opens its own
// connection and closes it after the response. Server-to-client requests
// (approvals) are never answered.
//
// A successful Verify keeps its connection for the Wake that follows on the
// same thread, so the pair shares one connection and one OpTimeout deadline.
type Waker struct {
	codexHome string

	mu     sync.Mutex
	cached *cachedConn
}

type cachedConn struct {
	c     *rpcClient
	id    string
	timer *time.Timer
}

// New returns a Waker for the Codex home directory (empty: $CODEX_HOME, else ~/.codex).
func New(codexHome string) *Waker {
	if codexHome == "" {
		codexHome = os.Getenv("CODEX_HOME")
	}
	if codexHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			codexHome = filepath.Join(h, ".codex")
		}
	}
	return &Waker{codexHome: codexHome}
}

func (w *Waker) socketPath() string {
	return filepath.Join(w.codexHome, "app-server-control", "app-server-control.sock")
}

func (w *Waker) Reach() string { return mailbox.ReachAppServer }

// Bind is a no-op: the hook session_id is already the app-server thread id.
func (w *Waker) Bind(ctx context.Context, t *mailbox.WakeTarget) error { return nil }

type rpcClient struct {
	ws       *wsConn
	nextID   int
	deadline time.Time
}

func (w *Waker) open(ctx context.Context) (*rpcClient, error) {
	deadline := time.Now().Add(OpTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ws, err := dialWS(w.socketPath(), deadline)
	if err != nil {
		return nil, err
	}
	c := &rpcClient{ws: ws, deadline: deadline}
	if _, err := c.call("initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "teamster-mailbox", "title": nil, "version": "0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}); err != nil {
		ws.close()
		return nil, fmt.Errorf("codexapp: initialize: %w", err)
	}
	if err := c.notify("initialized"); err != nil {
		ws.close()
		return nil, err
	}
	return c, nil
}

func (c *rpcClient) notify(method string) error {
	b, _ := json.Marshal(map[string]any{"method": method})
	return c.ws.writeText(b)
}

// call sends one request and reads until its response, discarding
// notifications and server requests (never answered).
func (c *rpcClient) call(method string, params any) (json.RawMessage, error) {
	c.nextID++
	id := c.nextID
	b, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := c.ws.writeText(b); err != nil {
		return nil, err
	}
	for {
		raw, err := c.ws.readMessage()
		if err != nil {
			return nil, err
		}
		var m struct {
			ID     *json.Number    `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &m) != nil || m.Method != "" || m.ID == nil || m.ID.String() != fmt.Sprint(id) {
			continue
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: rpc error %d: %s", method, m.Error.Code, m.Error.Message)
		}
		return m.Result, nil
	}
}

func statusType(raw json.RawMessage) string {
	var obj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Type != "" {
		return obj.Type
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// stash keeps c for the next Wake on thread id until its deadline passes.
func (w *Waker) stash(c *rpcClient, id string) {
	cc := &cachedConn{c: c, id: id}
	cc.timer = time.AfterFunc(time.Until(c.deadline), func() { w.drop(cc) })
	w.mu.Lock()
	old := w.cached
	w.cached = cc
	w.mu.Unlock()
	if old != nil {
		old.timer.Stop()
		old.c.ws.close()
	}
}

func (w *Waker) drop(cc *cachedConn) {
	w.mu.Lock()
	if w.cached == cc {
		w.cached = nil
	}
	w.mu.Unlock()
	cc.c.ws.close()
}

// take returns the connection stashed for thread id, if any and unexpired.
func (w *Waker) take(id string) *rpcClient {
	w.mu.Lock()
	cc := w.cached
	if cc == nil || cc.id != id {
		w.mu.Unlock()
		return nil
	}
	w.cached = nil
	w.mu.Unlock()
	cc.timer.Stop()
	if !time.Now().Before(cc.c.deadline) {
		cc.c.ws.close()
		return nil
	}
	return cc.c
}

// Verify checks, without ever resuming, that the thread is loaded in the
// daemon and not in a dead state. Dial, timeout and listing failures are
// Transient (the row is kept); a missing or dead thread is definitive.
func (w *Waker) Verify(ctx context.Context, t mailbox.WakeTarget) wake.VerifyResult {
	if t.SessionID == "" {
		return wake.VerifyResult{Reason: mailbox.ReasonIdentity}
	}
	c, err := w.open(ctx)
	if err != nil {
		return wake.VerifyResult{Reason: "app_server_unreachable: " + err.Error(), Transient: true}
	}
	loaded, err := c.threadLoaded(t.SessionID)
	if err != nil {
		c.ws.close()
		return wake.VerifyResult{Reason: "thread_list_failed: " + err.Error(), Transient: true}
	}
	if !loaded {
		c.ws.close()
		return wake.VerifyResult{Reason: "thread_not_loaded"}
	}
	// thread/read is advisory: an error means the method or thread is not
	// readable, which the loaded list already vouched for.
	res, err := c.call("thread/read", map[string]any{"threadId": t.SessionID, "includeTurns": false})
	if err == nil {
		var r struct {
			Status json.RawMessage `json:"status"`
			Thread struct {
				Status json.RawMessage `json:"status"`
			} `json:"thread"`
		}
		if json.Unmarshal(res, &r) == nil {
			st := statusType(r.Thread.Status)
			if st == "" {
				st = statusType(r.Status)
			}
			if st == "notLoaded" || st == "systemError" {
				c.ws.close()
				return wake.VerifyResult{Reason: "thread_" + st}
			}
		}
	}
	w.stash(c, t.SessionID)
	return wake.VerifyResult{OK: true}
}

func (c *rpcClient) threadLoaded(id string) (bool, error) {
	var cursor any
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != nil {
			params["cursor"] = cursor
		}
		res, err := c.call("thread/loaded/list", params)
		if err != nil {
			return false, err
		}
		var l struct {
			Data       []string `json:"data"`
			NextCursor *string  `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &l); err != nil {
			return false, err
		}
		for _, d := range l.Data {
			if d == id {
				return true, nil
			}
		}
		if l.NextCursor == nil || *l.NextCursor == "" {
			return false, nil
		}
		cursor = *l.NextCursor
	}
	return false, nil
}

// Wake appends text as a user turn. turn/start is safe against an active
// turn: it joins that turn.
func (w *Waker) Wake(ctx context.Context, t mailbox.WakeTarget, text string) error {
	if strings.TrimSpace(t.SessionID) == "" {
		return errors.New("codexapp: no thread id")
	}
	c := w.take(t.SessionID)
	if c == nil {
		var err error
		if c, err = w.open(ctx); err != nil {
			return err
		}
	}
	defer c.ws.close()
	_, err := c.call("turn/start", map[string]any{
		"threadId": t.SessionID,
		"input":    []map[string]any{{"type": "text", "text": text}},
	})
	return err
}
