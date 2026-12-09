package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/subscribe"
)

// openSubscribe builds the subscription hub. It is created whenever the
// mailbox is, independent of the enable flag: the flag is answered per dial so
// an operator can turn it off without losing the registry's view of who is
// connected.
func (s *Server) openSubscribe() {
	c := s.cfg.Mailbox.Subscribe
	s.subCreds = subscribe.NewCredentials(s.cfg.DataDir, subscribe.CredOptions{})
	s.subSweepStop = make(chan struct{})
	go func(stop <-chan struct{}, creds *subscribe.Credentials) {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				creds.Sweep()
			case <-stop:
				return
			}
		}
	}(s.subSweepStop, s.subCreds)
	s.subHub = subscribe.NewHub(subscribe.Options{
		Hold:       time.Duration(c.HoldSeconds) * time.Second,
		Grace:      time.Duration(c.GraceSeconds) * time.Second,
		AckTimeout: time.Duration(c.AckTimeoutMillis) * time.Millisecond,
		Entitled:   s.subscribeEntitled,
	})
}

// subscribeEntitled is Join A's membership proof: agentID must be a roster row
// of the session the subscriber authenticated for. It answers entitled,
// affirmatively not entitled (the roster has no such row), or don't-know: a
// store error or a missing store is never "not entitled", because that answer
// evicts the wake row and a store blip must not cost a teammate its wake path.
func (s *Server) subscribeEntitled(ctx context.Context, session, agentID string) (bool, error) {
	if s.obsStore == nil {
		return false, errors.New("roster store not available")
	}
	_, err := s.obsStore.ResolveByAgentID(ctx, session, agentID)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, store.ErrNotFound):
		return false, nil
	}
	return false, err
}

// SubscribeHub is the channel a ModWaker (or any consumer-facing waker) uses.
// It is nil until the mailbox is open.
func (s *Server) SubscribeHub() *subscribe.Hub { return s.subHub }

func (s *Server) subscribeHandler() *subscribe.Handler {
	if s.subHub == nil || s.subCreds == nil {
		return nil
	}
	return &subscribe.Handler{
		Hub:         s.subHub,
		Auth:        s.subCreds,
		Local:       s.peerIsHubLocal,
		Unavailable: s.subCreds.Disabled,
		Enabled:     func(string) bool { return s.cfg.Mailbox.Subscribe.Enabled },
	}
}

// peerIsHubLocal reports whether the TCP peer is this host: loopback or one of
// hookd's own interface addresses. It is deliberately not literal 127.0.0.1:
// the hub's own hook URL carries the hostname, so the hub's own mod arrives from
// an interface address, and a loopback-only check would lock out the only
// consumer there is.
//
// It is the address half of hubLocal (mailbox_wake.go), which also tests the
// host name an /event payload claims. /subscribe has no event payload, so it
// cannot call hubLocal; TestPeerIsHubLocalMatchesHubLocalAddressHalf pins the
// two together, and hubLocal itself is left as it was.
func (s *Server) peerIsHubLocal(r *http.Request) bool {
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

// issueSubscribeCredential gives a hub-local session its credential file. It
// runs on every /event, so it must stay cheap: Ensure is a map lookup unless the
// credential is missing or near expiry. A session that has not yet produced an
// event has no file; that is "not yet", and the mod's tick covers it.
func (s *Server) issueSubscribeCredential(r *http.Request, event hook.HookEvent, data map[string]interface{}) {
	if s.subCreds == nil || event.SessionID == "" || !s.cfg.Mailbox.Subscribe.Enabled {
		return
	}
	if !s.hubLocal(r, data) {
		return
	}
	if err := s.subCreds.Ensure(event.SessionID); err != nil && s.subCreds.Disabled() == "" {
		slog.Warn("subscribe: credential not issued", "session", event.SessionID, "error", err)
	}
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	h := s.subscribeHandler()
	if h == nil {
		http.Error(w, "subscription channel not available", http.StatusServiceUnavailable)
		return
	}
	h.ServeSubscribe(w, r)
}

func (s *Server) handleSubscribeAck(w http.ResponseWriter, r *http.Request) {
	h := s.subscribeHandler()
	if h == nil {
		http.Error(w, "subscription channel not available", http.StatusServiceUnavailable)
		return
	}
	h.ServeAck(w, r)
}
