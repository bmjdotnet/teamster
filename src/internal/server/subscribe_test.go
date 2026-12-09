package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
	"github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/subscribe"
)

func subscribeRig(t *testing.T, enabled bool) (*Server, *httptest.Server, store.Store) {
	t.Helper()
	s := newTestServer(t)
	st, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s.obsStore = st
	s.cfg.DataDir = t.TempDir()
	s.cfg.Mailbox.Subscribe.Enabled = enabled
	s.cfg.Mailbox.Subscribe.HoldSeconds = 1
	s.openSubscribe()
	t.Cleanup(func() { close(s.subSweepStop); s.subCreds.Close(); s.subHub.Close() })
	if why := s.subCreds.Disabled(); why != "" {
		t.Fatalf("test environment cannot hold credentials: %s", why)
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return s, srv, st
}

// event posts a hook event as if from remote and returns the status.
func event(t *testing.T, s *Server, remote, session string) {
	t.Helper()
	b, _ := json.Marshal(map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": session})
	req := httptest.NewRequest("POST", "/event", bytes.NewReader(b))
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	s.handleEvent(rec, req)
	if rec.Code != 200 {
		t.Fatalf("event: %d %s", rec.Code, rec.Body.String())
	}
}

// credential gets session's channel credential the way production does: by
// hookd seeing a hub-local hook event from it.
func credential(t *testing.T, s *Server, session string) string {
	t.Helper()
	event(t, s, "127.0.0.1:5555", session)
	b, err := os.ReadFile(s.subCreds.Path(session))
	if err != nil {
		t.Fatalf("no credential file after a hub-local event: %v", err)
	}
	return string(b)
}

func dial(t *testing.T, url, tok string, body map[string]any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestSubscribeRouteJoinsAAndB(t *testing.T) {
	s, srv, st := subscribeRig(t, true)
	ctx := context.Background()
	// Lead: roster agent_id is empty (Join B). In-process teammate: harness-minted id (Join A).
	if _, err := roster.CreatePeer(ctx, st, roster.RegisterOpts{SessionID: "lead-sess", AgentName: "", Runtime: "claude_code", Relationship: "lead"}); err != nil {
		t.Fatal(err)
	}
	mateID, err := roster.CreatePeer(ctx, st, roster.RegisterOpts{SessionID: "lead-sess", AgentName: "mate", Runtime: "claude_code", Relationship: "teammate"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimRosterAgentID(ctx, mateID, "amate-0123456789abcdef"); err != nil || !ok {
		t.Fatalf("claim agent id: %v %v", ok, err)
	}
	leadTok := credential(t, s, "lead-sess")

	body := map[string]any{"client": map[string]any{"interactive": true}}
	for _, tc := range []struct {
		name, agent, kind string
	}{{"join A", "amate-0123456789abcdef", "agent"}, {"join B", "", "session"}} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan map[string]any, 1)
			go func() { _, o := dial(t, srv.URL+"/subscribe", leadTok, body); got <- o }()
			for end := time.Now().Add(time.Second); s.subHub.Verify(ctx, "lead-sess", 0).State != subscribe.Parked && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			}
			errc := make(chan error, 1)
			go func() {
				_, err := s.subHub.Deliver(ctx, subscribe.Target{SessionID: "lead-sess", AgentID: tc.agent}, "hi")
				errc <- err
			}()
			o := <-got
			ws, _ := o["wakes"].([]any)
			if len(ws) != 1 || ws[0].(map[string]any)["kind"] != tc.kind {
				t.Fatalf("resp = %v", o)
			}
			w := ws[0].(map[string]any)
			dial(t, srv.URL+"/subscribe/ack", leadTok, map[string]any{"acks": []subscribe.Ack{{WakeID: w["wake_id"].(string), AckNonce: w["ack_nonce"].(string), Delivered: true}}})
			if err := <-errc; err != nil {
				t.Fatalf("deliver: %v", err)
			}
		})
	}

	// An agent id that is not in this session's roster is refused before anything is queued.
	if _, err := s.subHub.Deliver(ctx, subscribe.Target{SessionID: "lead-sess", AgentID: "aimpostor-ffff"}, "x"); err == nil || err != subscribe.ErrNotEntitled {
		t.Fatalf("impostor agent: %v", err)
	}
}

// A roster bearer token, minted the way registerPeer used to mint it, must
// authenticate nothing on the real route. The control arm shows the token is
// valid in the roster, so a 401 is the rejection and not a malformed request.
func TestRouteRejectsRosterBearerTokens(t *testing.T) {
	s, srv, st := subscribeRig(t, true)
	_, tok, err := roster.RegisterPeer(context.Background(), st, roster.RegisterOpts{SessionID: "sess", AgentName: "", Runtime: "claude_code", Relationship: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := roster.VerifyToken(context.Background(), st, tok); err != nil {
		t.Fatalf("precondition: roster token must be valid: %v", err)
	}
	credential(t, s, "sess") // the session also has a real channel credential
	body := map[string]any{"client": map[string]any{"interactive": true}, "hold_ms": -1}
	if c, out := dial(t, srv.URL+"/subscribe", tok, body); c != 401 {
		t.Fatalf("roster token on /subscribe: %d %v", c, out)
	}
	if c, _ := dial(t, srv.URL+"/subscribe/ack", tok, map[string]any{}); c != 401 {
		t.Fatalf("roster token on /subscribe/ack: %d", c)
	}
	if c, _ := dial(t, srv.URL+"/subscribe", credential(t, s, "sess"), body); c != 200 {
		t.Fatalf("control: the channel credential must work: %d", c)
	}
}

func TestSubscribeRouteRefusesPeersThatAreNotThisHost(t *testing.T) {
	s, _, _ := subscribeRig(t, true)
	tok := credential(t, s, "sess")
	b, _ := json.Marshal(map[string]any{"client": map[string]any{"interactive": true}, "hold_ms": -1})
	for remote, want := range map[string]int{
		"127.0.0.1:5555":  200,
		"203.0.113.9:4000": 403,
		"[2001:db8::1]:1":  403,
	} {
		req := httptest.NewRequest("POST", "/subscribe", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		s.handleSubscribe(rec, req)
		if rec.Code != want {
			t.Errorf("%s -> %d, want %d (%s)", remote, rec.Code, want, rec.Body.String())
		}
	}
}

// The credential is issued only for a hub-local event, and only when the channel
// is enabled: an event that claims to be a session but arrives from off-host must
// not cause a secret to be written for that session.
func TestCredentialIsIssuedOnlyForHubLocalEventsWhenEnabled(t *testing.T) {
	s, _, _ := subscribeRig(t, true)
	event(t, s, "203.0.113.9:4000", "remote-sess")
	if _, err := os.Stat(s.subCreds.Path("remote-sess")); err == nil {
		t.Fatal("a credential was issued for an off-host event")
	}
	event(t, s, "127.0.0.1:1", "local-sess")
	if fi, err := os.Stat(s.subCreds.Path("local-sess")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("hub-local event: %v %v", fi, err)
	}

	off, _, _ := subscribeRig(t, false)
	event(t, off, "127.0.0.1:1", "local-sess")
	if _, err := os.Stat(off.subCreds.Path("local-sess")); err == nil {
		t.Fatal("a credential was issued while the channel is disabled")
	}
}

// The credential path is anchored on the data directory hookd already uses.
// Without one, hookd does not write somewhere plausible.
func TestNoDataDirMeansHookdWritesNoCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := newTestServer(t)
	s.cfg.DataDir = ""
	s.cfg.Mailbox.Subscribe.Enabled = true
	s.openSubscribe()
	t.Cleanup(func() { close(s.subSweepStop); s.subCreds.Close(); s.subHub.Close() })
	event(t, s, "127.0.0.1:1", "sess")
	if ents, _ := os.ReadDir(home); len(ents) != 0 {
		t.Fatalf("hookd wrote under $HOME without a configured data dir: %v", ents)
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/subscribe", bytes.NewReader([]byte(`{}`)))
	req.RemoteAddr = "127.0.0.1:1"
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("route with no credential store: %d", rec.Code)
	}
}

// peerIsHubLocal is the address half of hubLocal and must not drift from it.
// hubLocal is left as it was; this pins the two together over addresses that
// separate a loopback-only check from the real one (the hub's own interface
// address is what its own mod arrives from).
func TestPeerIsHubLocalMatchesHubLocalAddressHalf(t *testing.T) {
	s := newTestServer(t)
	s.localAddrs.lookup = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.20.30.40"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	data := map[string]interface{}{} // no _host: hubLocal falls back to hookd's own host
	for remote, want := range map[string]bool{
		"127.0.0.1:5000":  true,
		"[::1]:5000":      true,
		"10.20.30.40:123": true,
		"10.20.30.41:123": false,
		"203.0.113.9:80":  false,
		"not-an-address":  false,
		"":                false,
		"10.20.30.40":     true,
	} {
		r := httptest.NewRequest("POST", "/x", nil)
		r.RemoteAddr = remote
		got, hub := s.peerIsHubLocal(r), s.hubLocal(r, data)
		if got != want || hub != want {
			t.Errorf("%q: peerIsHubLocal=%v hubLocal=%v want %v", remote, got, hub, want)
		}
	}
	if s.peerIsHubLocal(nil) {
		t.Error("nil request is not hub-local")
	}
}

func TestSubscribeRouteDisabledByDefaultAndReadOnly(t *testing.T) {
	s, srv, _ := subscribeRig(t, false)
	// Disabled: hookd issues no credential, so there is nothing to dial with.
	if c, _ := dial(t, srv.URL+"/subscribe", "anything", map[string]any{"client": map[string]any{"interactive": true}}); c != 401 {
		t.Fatalf("disabled, no credential: %d", c)
	}
	// A credential that exists (issued while enabled) still gets the explicit answer.
	s.cfg.Mailbox.Subscribe.Enabled = true
	tok := credential(t, s, "s")
	s.cfg.Mailbox.Subscribe.Enabled = false
	c, o := dial(t, srv.URL+"/subscribe", tok, map[string]any{"client": map[string]any{"interactive": true}})
	if c != 200 || o["enabled"] != false || o["reason"] != "disabled" {
		t.Fatalf("default-off: %d %v", c, o)
	}

	ro := newTestServer(t)
	ro.cfg.ReadOnly = true
	mux := http.NewServeMux()
	ro.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/subscribe", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only: %d", rec.Code)
	}
}

func TestSubscribeRouteUnavailableWithoutHub(t *testing.T) {
	s := newTestServer(t)
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/subscribe", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no hub: %d", rec.Code)
	}
}

type failingRoster struct {
	store.Store
	err error
}

func (f failingRoster) ResolveByAgentID(context.Context, string, string) (string, error) {
	return "", f.err
}

// Entitlement has three answers; only an affirmative "no such roster row" may
// lead to eviction. A store error or a missing store is don't-know.
func TestSubscribeEntitledDistinguishesNotEntitledFromDontKnow(t *testing.T) {
	ctx := context.Background()
	s, _, st := subscribeRig(t, true)
	rid, _, err := roster.RegisterPeer(ctx, st, roster.RegisterOpts{SessionID: "sess", AgentName: "mate", Runtime: "claude_code", Relationship: "teammate"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimRosterAgentID(ctx, rid, "amate-1"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := s.subscribeEntitled(ctx, "sess", "amate-1"); !ok || err != nil {
		t.Fatalf("member: %v %v", ok, err)
	}
	if ok, err := s.subscribeEntitled(ctx, "sess", "astranger"); ok || err != nil {
		t.Fatalf("affirmatively not a member must be (false, nil): %v %v", ok, err)
	}
	s.obsStore = failingRoster{Store: st, err: errors.New("connection refused")}
	if ok, err := s.subscribeEntitled(ctx, "sess", "amate-1"); ok || err == nil {
		t.Fatalf("store error must be don't-know: %v %v", ok, err)
	}
	s.obsStore = nil
	if ok, err := s.subscribeEntitled(ctx, "sess", "amate-1"); ok || err == nil {
		t.Fatalf("no store must be don't-know: %v %v", ok, err)
	}
}

// Through the engine's ModWaker, a retryable hub failure must never come back
// as an EvictError. An untested safe default is one refactor from unsafe.
func TestModWakerNeverEvictsOnRetryableHubErrors(t *testing.T) {
	ctx := context.Background()
	target := mailbox.WakeTarget{Runtime: mailbox.RuntimeClaudeCode, SessionID: "sess", AgentID: "amate-1", Backend: mailbox.BackendInProcess, Reach: mailbox.ReachMod}
	notEvict := func(t *testing.T, name string, err error) {
		t.Helper()
		var ev *wake.EvictError
		if err == nil || errors.As(err, &ev) {
			t.Fatalf("%s: want a retryable error, got %v", name, err)
		}
	}

	t.Run("backpressure", func(t *testing.T) {
		h := subscribe.NewHub(subscribe.Options{MaxPending: 1, RedialWait: 400 * time.Millisecond})
		defer h.Close()
		h.Poll(ctx, subscribe.PollRequest{Gen: 1, Session: "sess", Client: subscribe.ClientInfo{Interactive: true}, Hold: -1})
		go h.Deliver(ctx, subscribe.Target{SessionID: "sess"}, "fills the outbox")
		for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
			if h.Snapshot()[0].Pending == 1 {
				break
			}
		}
		err := wake.NewModWaker(modChannel{h}).Wake(ctx, target, "x")
		if !errors.Is(err, subscribe.ErrBackpressure) {
			t.Fatalf("precondition: want ErrBackpressure from the hub, got %v", err)
		}
		notEvict(t, "backpressure", err)
	})

	t.Run("closed", func(t *testing.T) {
		h := subscribe.NewHub(subscribe.Options{RedialWait: 2 * time.Second})
		defer h.Close()
		h.Poll(ctx, subscribe.PollRequest{Gen: 1, Session: "sess", Client: subscribe.ClientInfo{Interactive: true}, Hold: -1})
		errc := make(chan error, 1)
		go func() { errc <- wake.NewModWaker(modChannel{h}).Wake(ctx, target, "x") }()
		for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
			if h.Snapshot()[0].Pending == 1 {
				break
			}
		}
		h.Bye("sess", 1)
		err := <-errc
		if !errors.Is(err, subscribe.ErrClosed) {
			t.Fatalf("precondition: want ErrClosed from the hub, got %v", err)
		}
		notEvict(t, "closed", err)
	})

	t.Run("entitlement unknown", func(t *testing.T) {
		h := subscribe.NewHub(subscribe.Options{Entitled: func(context.Context, string, string) (bool, error) {
			return false, errors.New("store down")
		}})
		defer h.Close()
		err := wake.NewModWaker(modChannel{h}).Wake(ctx, target, "x")
		if !errors.Is(err, subscribe.ErrEntitlementUnknown) {
			t.Fatalf("precondition: want ErrEntitlementUnknown, got %v", err)
		}
		notEvict(t, "entitlement unknown", err)
	})
}
