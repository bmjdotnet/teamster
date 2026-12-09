package subscribe

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const maxBody = 64 << 10

// Handler serves POST /subscribe (the held request) and POST /subscribe/ack.
type Handler struct {
	Hub  *Hub
	Auth Authenticator
	// Local reports whether the peer is on this host (loopback or one of the
	// host's own interface addresses). The channel serves the hub's own
	// sessions only. nil means no restriction (tests).
	Local func(*http.Request) bool
	// Unavailable returns why credentials cannot be issued, or "".
	Unavailable func() string
	// Enabled is the per-session gate. When it returns false the consumer is
	// told to stay inert; nothing is registered. nil means enabled.
	Enabled func(session string) bool
}

type pollBody struct {
	Session string     `json:"session"`
	Client  ClientInfo `json:"client"`
	HoldMS  int        `json:"hold_ms"`
	Acks    []Ack      `json:"acks"`
	Bye     bool       `json:"bye"`
}

type pollResp struct {
	Enabled    bool   `json:"enabled"`
	Reason     string `json:"reason,omitempty"`
	Stop       bool   `json:"stop,omitempty"`
	Session    string `json:"session,omitempty"`
	Epoch      string `json:"epoch"`
	HoldMS     int    `json:"hold_ms"`
	NextInMS   int    `json:"next_in_ms"`
	Wakes      []Wake `json:"wakes"`
	Superseded bool   `json:"superseded,omitempty"`
	Closed     bool   `json:"closed,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, reason string) {
	writeJSON(w, code, map[string]any{"error": reason})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// authn authenticates and enforces that any session the body claims is the one
// the credential names. The consumer is never trusted about which session it is.
func (h *Handler) authn(w http.ResponseWriter, r *http.Request, b *pollBody) (Identity, bool) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return Identity{}, false
	}
	if h.Local != nil && !h.Local(r) {
		fail(w, http.StatusForbidden, "not_hub_local")
		return Identity{}, false
	}
	if h.Unavailable != nil {
		if why := h.Unavailable(); why != "" {
			slog.Warn("subscribe: credentials unavailable", "reason", why)
			fail(w, http.StatusServiceUnavailable, "credentials_unavailable")
			return Identity{}, false
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil || (len(raw) > 0 && json.Unmarshal(raw, b) != nil) {
		fail(w, http.StatusBadRequest, "bad_request")
		return Identity{}, false
	}
	id, err := h.Auth.Authenticate(r.Context(), bearer(r))
	switch {
	case err != nil:
		fail(w, http.StatusUnauthorized, "unauthenticated")
		return Identity{}, false
	}
	claimed := b.Session
	if q := r.URL.Query().Get("session"); claimed == "" {
		claimed = q
	}
	if claimed != "" && claimed != id.Session {
		slog.Warn("subscribe: session claim does not match credential", "claimed", claimed, "credential", id.Session)
		fail(w, http.StatusForbidden, "session_mismatch")
		return Identity{}, false
	}
	return id, true
}

// ServeSubscribe is the held request.
func (h *Handler) ServeSubscribe(w http.ResponseWriter, r *http.Request) {
	var b pollBody
	id, ok := h.authn(w, r, &b)
	if !ok {
		return
	}
	resp := pollResp{Session: id.Session, Epoch: h.Hub.Epoch(), Wakes: []Wake{}}
	if h.Enabled != nil && !h.Enabled(id.Session) {
		resp.Reason, resp.Stop, resp.NextInMS = "disabled", true, 300000
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// A headless `claude -p` process is kept alive by an in-flight fetch for up
	// to the fetch cap. Held polls are therefore only granted to a client that
	// asserts it is interactive; absence of the field means not interactive.
	if !b.Client.Interactive {
		resp.Reason, resp.Stop, resp.NextInMS = "non_interactive", true, 300000
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if b.Bye {
		if !h.Hub.Bye(id.Session, id.Generation) {
			fail(w, http.StatusConflict, ReasonSlotStaleGeneration)
			return
		}
		resp.Enabled, resp.Closed, resp.Reason = true, true, "bye"
		writeJSON(w, http.StatusOK, resp)
		return
	}
	res := h.Hub.Poll(r.Context(), PollRequest{
		Session: id.Session, Gen: id.Generation, Client: b.Client, Acks: b.Acks,
		Hold: time.Duration(b.HoldMS) * time.Millisecond,
	})
	if res.Refused != "" {
		fail(w, http.StatusConflict, res.Refused)
		return
	}
	resp.Enabled = true
	resp.HoldMS = int(res.Hold / time.Millisecond)
	if res.Wakes != nil {
		resp.Wakes = res.Wakes
	}
	if res.Superseded {
		resp.Superseded, resp.NextInMS = true, 5000
	}
	if res.Closed {
		resp.Closed = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// ServeAck takes acknowledgements outside a held request so a consumer can ack
// the moment it has sent, without waiting for its next dial.
func (h *Handler) ServeAck(w http.ResponseWriter, r *http.Request) {
	var b pollBody
	id, ok := h.authn(w, r, &b)
	if !ok {
		return
	}
	n := h.Hub.Ack(id.Session, id.Generation, b.Acks)
	writeJSON(w, http.StatusOK, map[string]any{"accepted": n})
}
