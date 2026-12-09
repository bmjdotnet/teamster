package subscribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
)

type rig struct {
	h     *Hub
	creds *Credentials
	srv   *httptest.Server
	clk   *clock
}

func newRig(t *testing.T, mut func(*Handler)) *rig {
	t.Helper()
	clk := &clock{t: time.Now()}
	creds := NewCredentials(t.TempDir(), CredOptions{Now: clk.now})
	if why := creds.Disabled(); why != "" {
		t.Fatalf("test environment cannot hold credentials: %s", why)
	}
	hub := newHub(t, Options{Hold: 400 * time.Millisecond, AckTimeout: 600 * time.Millisecond, RedialWait: 300 * time.Millisecond})
	hd := &Handler{Hub: hub, Auth: creds, Unavailable: creds.Disabled}
	if mut != nil {
		mut(hd)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/subscribe", hd.ServeSubscribe)
	mux.HandleFunc("/subscribe/ack", hd.ServeAck)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(creds.Close)
	return &rig{h: hub, creds: creds, srv: srv, clk: clk}
}

// secret issues (or re-issues) session's credential and returns the file's content.
func (r *rig) secret(t *testing.T, session string) string {
	t.Helper()
	if err := r.creds.Ensure(session); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.creds.Path(session))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rotate forces a new generation for session and returns its secret.
func (r *rig) rotate(t *testing.T, session string) string {
	t.Helper()
	r.clk.add(DefaultCredTTL - DefaultRenewBefore + time.Minute)
	return r.secret(t, session)
}

func (r *rig) do(path, tok string, body any) (int, map[string]any, error) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", r.srv.URL+path, bytes.NewReader(b))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, nil
}

func (r *rig) post(t *testing.T, path, tok string, body any) (int, map[string]any) {
	t.Helper()
	c, o, err := r.do(path, tok, body)
	if err != nil {
		t.Fatal(err)
	}
	return c, o
}

func (r *rig) postQuiet(path, tok string, body any) { _, _, _ = r.do(path, tok, body) }

func interactive() map[string]any {
	return map[string]any{"client": map[string]any{"kind": "mod", "interactive": true}}
}

func interactivePID(pid int) map[string]any {
	return map[string]any{"client": map[string]any{"kind": "mod", "interactive": true, "pid": pid}}
}

func interactiveInstance(id string) map[string]any {
	return map[string]any{"client": map[string]any{"kind": "mod", "interactive": true, "instance": id}}
}

func withAcks(acks ...Ack) map[string]any {
	b := interactive()
	b["acks"] = acks
	return b
}

func TestAuthRejections(t *testing.T) {
	r := newRig(t, nil)
	if c, _ := r.post(t, "/subscribe", "", interactive()); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c, _ := r.post(t, "/subscribe", "deadbeef", interactive()); c != 401 {
		t.Fatalf("bad token: %d", c)
	}
	tok := r.secret(t, "sess-A")
	body := interactive()
	body["hold_ms"] = -1
	if c, _ := r.post(t, "/subscribe", tok, body); c != 200 {
		t.Fatalf("valid credential: %d", c)
	}
	r.clk.add(DefaultCredTTL + time.Minute)
	if c, _ := r.post(t, "/subscribe", tok, body); c != 401 {
		t.Fatalf("expired credential must authenticate nothing: %d", c)
	}
	tok2 := r.secret(t, "sess-A")
	r.creds.Revoke("sess-A")
	if c, _ := r.post(t, "/subscribe", tok2, body); c != 401 {
		t.Fatalf("revoked credential: %d", c)
	}
	if len(r.h.Snapshot()) != 1 || r.h.Snapshot()[0].Session != "sess-A" {
		t.Fatalf("rejected requests registered slots: %+v", r.h.Snapshot())
	}
}

// A roster bearer token must authenticate nothing on /subscribe. The control
// arm proves the token is a real, valid credential in the old world: the same
// request IS accepted by an authenticator that trusts roster tokens. Without the
// control, a 401 could just mean the test fed /subscribe a malformed value.
func TestRosterBearerTokenAuthenticatesNothing(t *testing.T) {
	st, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	_, tok, err := roster.RegisterPeer(context.Background(), st, roster.RegisterOpts{
		SessionID: "sess-A", AgentName: "", Runtime: "claude_code", Relationship: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := roster.VerifyToken(context.Background(), st, tok); err != nil {
		t.Fatalf("precondition: the roster token must be valid in the roster: %v", err)
	}
	body := interactive()
	body["hold_ms"] = -1

	r := newRig(t, nil)
	r.secret(t, "sess-A") // sess-A has a legitimate channel credential too
	if c, out := r.post(t, "/subscribe", tok, body); c != 401 {
		t.Fatalf("roster token on /subscribe: %d %v", c, out)
	}
	if c, _ := r.post(t, "/subscribe/ack", tok, withAcks()); c != 401 {
		t.Fatalf("roster token on /subscribe/ack: %d", c)
	}

	control := newRig(t, func(h *Handler) { h.Auth = rosterTrusting{st: st, fallback: h.Auth} })
	if c, out := control.post(t, "/subscribe", tok, body); c != 200 || out["session"] != "sess-A" {
		t.Fatalf("control: an authenticator that trusts roster tokens must accept it: %d %v", c, out)
	}
}

// rosterTrusting is the retired behaviour, kept only as the control arm.
type rosterTrusting struct {
	st       *sqlite.Store
	fallback Authenticator
}

func (a rosterTrusting) Authenticate(ctx context.Context, token string) (Identity, error) {
	if id, err := a.fallback.Authenticate(ctx, token); err == nil {
		return id, nil
	}
	_, entry, err := roster.VerifyToken(ctx, a.st, token)
	if err != nil || entry.SessionID == nil {
		return Identity{}, ErrUnauthenticated
	}
	return Identity{Session: *entry.SessionID, Generation: 1}, nil
}

func TestSessionClaimMustMatchCredential(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	body := interactive()
	body["session"] = "sess-B"
	if c, out := r.post(t, "/subscribe", tok, body); c != 403 || out["error"] != "session_mismatch" {
		t.Fatalf("claim B with A's credential: %d %v", c, out)
	}
	for _, s := range r.h.Snapshot() {
		if s.Session == "sess-B" {
			t.Fatal("registered a slot for the claimed session")
		}
	}
	body["session"] = "sess-A"
	body["hold_ms"] = -1
	if c, out := r.post(t, "/subscribe", tok, body); c != 200 || out["session"] != "sess-A" {
		t.Fatalf("matching claim: %d %v", c, out)
	}
}

func TestHeadlessClientIsNeverHeldOrRegistered(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	for _, body := range []map[string]any{
		{"client": map[string]any{"kind": "mod", "interactive": false}},
		{"client": map[string]any{"kind": "mod"}},
		{},
	} {
		start := time.Now()
		c, out := r.post(t, "/subscribe", tok, body)
		if c != 200 || out["enabled"] != false || out["stop"] != true || out["reason"] != "non_interactive" {
			t.Fatalf("%v -> %d %v", body, c, out)
		}
		if time.Since(start) > 200*time.Millisecond {
			t.Fatalf("headless poll was held for %v", time.Since(start))
		}
	}
	if len(r.h.Snapshot()) != 0 {
		t.Fatalf("headless client registered: %+v", r.h.Snapshot())
	}
}

func TestDisabledSessionStaysInert(t *testing.T) {
	r := newRig(t, func(h *Handler) { h.Enabled = func(s string) bool { return s != "sess-A" } })
	tokA, tokB := r.secret(t, "sess-A"), r.secret(t, "sess-B")
	if c, out := r.post(t, "/subscribe", tokA, interactive()); c != 200 || out["reason"] != "disabled" || out["stop"] != true {
		t.Fatalf("A: %d %v", c, out)
	}
	body := interactive()
	body["hold_ms"] = -1
	if c, out := r.post(t, "/subscribe", tokB, body); c != 200 || out["enabled"] != true {
		t.Fatalf("B: %d %v", c, out)
	}
	if st := r.h.Verify(context.Background(), "sess-A", 0); st.State == Parked || st.Reason == "disconnected" {
		t.Fatalf("disabled session is visible as subscribed: %+v", st)
	}
}

func TestOnlyHubLocalPeersMayDial(t *testing.T) {
	local := true
	r := newRig(t, func(h *Handler) { h.Local = func(*http.Request) bool { return local } })
	tok := r.secret(t, "sess-A")
	body := interactive()
	body["hold_ms"] = -1
	if c, _ := r.post(t, "/subscribe", tok, body); c != 200 {
		t.Fatalf("hub-local: %d", c)
	}
	local = false
	if c, out := r.post(t, "/subscribe", tok, body); c != 403 || out["error"] != "not_hub_local" {
		t.Fatalf("remote peer with a VALID credential: %d %v", c, out)
	}
	if c, out := r.post(t, "/subscribe/ack", tok, withAcks()); c != 403 || out["error"] != "not_hub_local" {
		t.Fatalf("remote peer on ack: %d %v", c, out)
	}
}

func TestCredentialsUnavailableAnswers503NotSilence(t *testing.T) {
	r := newRig(t, func(h *Handler) { h.Unavailable = func() string { return "data dir does not enforce file modes" } })
	tok := r.secret(t, "sess-A")
	if c, out := r.post(t, "/subscribe", tok, interactive()); c != 503 || out["error"] != "credentials_unavailable" {
		t.Fatalf("%d %v", c, out)
	}
}

// dialWake parks a request under tok and returns a channel with its first response.
func (r *rig) dial(t *testing.T, tok string, body map[string]any) <-chan map[string]any {
	t.Helper()
	ch := make(chan map[string]any, 1)
	go func() {
		_, o, _ := r.do("/subscribe", tok, body)
		ch <- o
	}()
	return ch
}

func firstWake(t *testing.T, o map[string]any) map[string]any {
	t.Helper()
	ws, _ := o["wakes"].([]any)
	if len(ws) != 1 {
		t.Fatalf("wakes = %v", o)
	}
	return ws[0].(map[string]any)
}

func ackBody(w map[string]any, nonce string) Ack {
	return Ack{WakeID: w["wake_id"].(string), AckNonce: nonce, Delivered: true}
}

func TestHeldPollReturnsInsideHoldAndEndToEndWake(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")

	start := time.Now()
	c, out := r.post(t, "/subscribe", tok, interactive())
	took := time.Since(start)
	if c != 200 || len(out["wakes"].([]any)) != 0 || took < 300*time.Millisecond || took > 900*time.Millisecond {
		t.Fatalf("idle hold: %d %v after %v", c, out, took)
	}

	got := r.dial(t, tok, interactive())
	waitParked(t, r.h, "sess-A")
	errc := make(chan error, 1)
	go func() {
		_, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A", AgentID: "aw-1"}, "hello")
		errc <- err
	}()
	w := firstWake(t, <-got)
	if w["kind"] != "agent" || w["agent_id"] != "aw-1" || w["text"] != "hello" || w["session_id"] != "sess-A" || w["ack_nonce"] == "" {
		t.Fatalf("wake = %v", w)
	}
	if c, out := r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w, w["ack_nonce"].(string)))); c != 200 || out["accepted"] != float64(1) {
		t.Fatalf("ack: %d %v", c, out)
	}
	if err := <-errc; err != nil {
		t.Fatalf("deliver: %v", err)
	}
}

// An ack must echo the nonce minted at hand-out. Presenting the right wake_id
// from the right principal without it must not complete the wake, and the
// failure must say why.
func TestAckNeedsTheHandOutNonce(t *testing.T) {
	for name, nonce := range map[string]string{"missing": "", "invented": "n0000000000000000"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			tok := r.secret(t, "sess-A")
			got := r.dial(t, tok, interactive())
			waitParked(t, r.h, "sess-A")
			errc := make(chan error, 1)
			go func() { _, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x"); errc <- err }()
			w := firstWake(t, <-got)
			if _, out := r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w, nonce))); out["accepted"] != float64(0) {
				t.Fatalf("an ack with a %s nonce was accepted: %v", name, out)
			}
			err := <-errc
			if !errors.Is(err, ErrAckTimeout) || !errors.Is(err, ErrAckUnattributable) || errors.Is(err, ErrAckStaleHandout) {
				t.Fatalf("err = %v", err)
			}
			if si := r.h.Snapshot()[0]; si.Unattributable != 1 || si.Acked != 0 {
				t.Fatalf("snapshot = %+v", si)
			}
		})
	}
}

// A re-offer mints a new nonce. A consumer acking its FIRST receipt afterwards
// presents a stale but honest nonce: counted, never alerted, and it does not
// complete the wake (the re-offer's own ack will).
func TestStaleNonceAfterReofferIsBenignNotUnattributable(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	first := r.dial(t, tok, interactive())
	waitParked(t, r.h, "sess-A")
	errc := make(chan error, 1)
	go func() { _, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x"); errc <- err }()
	w1 := firstWake(t, <-first)

	// The consumer never saw that response; it re-dials and gets a re-offer.
	_, o2 := r.post(t, "/subscribe", tok, interactive())
	w2 := firstWake(t, o2)
	if w2["wake_id"] != w1["wake_id"] || w2["ack_nonce"] == w1["ack_nonce"] || w2["attempt"] != float64(2) {
		t.Fatalf("re-offer must be the same wake with a new nonce: %v vs %v", w1, w2)
	}
	// Now the first receipt's ack arrives late.
	if _, out := r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w1, w1["ack_nonce"].(string)))); out["accepted"] != float64(0) {
		t.Fatalf("stale ack completed the wake: %v", out)
	}
	if si := r.h.Snapshot()[0]; si.StaleHandouts != 1 || si.Unattributable != 0 {
		t.Fatalf("stale ack must be counted as stale, not unattributable: %+v", si)
	}
	// The honest current ack still completes it.
	if _, out := r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w2, w2["ack_nonce"].(string)))); out["accepted"] != float64(1) {
		t.Fatalf("current ack: %v", out)
	}
	if err := <-errc; err != nil {
		t.Fatalf("deliver: %v", err)
	}
}

func TestStaleAckThenTimeoutSurfacesStaleNotUnattributable(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	first := r.dial(t, tok, interactive())
	waitParked(t, r.h, "sess-A")
	errc := make(chan error, 1)
	go func() { _, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x"); errc <- err }()
	w1 := firstWake(t, <-first)
	r.post(t, "/subscribe", tok, withAcks()) // re-offer, new nonce
	r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w1, w1["ack_nonce"].(string))))
	err := <-errc
	if !errors.Is(err, ErrAckTimeout) || !errors.Is(err, ErrAckStaleHandout) || errors.Is(err, ErrAckUnattributable) {
		t.Fatalf("err = %v", err)
	}
}

// A dial presenting a different credential generation than the one holding a
// parked request is refused, and refusing it changes nothing about the slot.
func TestOlderGenerationIsRefusedWhileNewerIsParked(t *testing.T) {
	r := newRig(t, nil)
	oldTok := r.secret(t, "sess-A")
	newTok := r.rotate(t, "sess-A")
	if oldTok == newTok {
		t.Fatal("precondition: rotation must issue a new secret")
	}
	held := r.dial(t, newTok, interactive())
	waitParked(t, r.h, "sess-A")
	before := r.h.Snapshot()[0]

	c, out := r.post(t, "/subscribe", oldTok, interactive())
	if c != 409 || out["error"] != ReasonSlotStaleGeneration {
		t.Fatalf("older generation dial: %d %v", c, out)
	}
	after := r.h.Snapshot()[0]
	if after.Refusals != 1 || after.Superseded != before.Superseded || after.Gen != before.Gen {
		t.Fatalf("the refused dial changed the slot: before %+v after %+v", before, after)
	}
	if st := r.h.Verify(context.Background(), "sess-A", 0); st.State != Parked || st.Refused != ReasonSlotStaleGeneration {
		t.Fatalf("legitimate subscriber must still be parked and the refusal visible: %+v", st)
	}
	// And a goodbye from the older generation is refused too.
	bye := interactive()
	bye["bye"] = true
	if c, out := r.post(t, "/subscribe", oldTok, bye); c != 409 || out["error"] != ReasonSlotStaleGeneration {
		t.Fatalf("older generation bye: %d %v", c, out)
	}
	if st := r.h.Verify(context.Background(), "sess-A", 0); st.State != Parked {
		t.Fatalf("an older generation's bye ended the subscription: %+v", st)
	}
	r.h.Close()
	<-held
}

func TestRefusedDialIsVisibleToTheProducerWhenDeliverFails(t *testing.T) {
	r := newRig(t, nil)
	oldTok := r.secret(t, "sess-A")
	newTok := r.rotate(t, "sess-A")
	// Newer generation parks, then its request ends; an older dial is refused only
	// while something is parked, so refuse while parked, then let the hold lapse.
	held := r.dial(t, newTok, interactive())
	waitParked(t, r.h, "sess-A")
	if c, _ := r.post(t, "/subscribe", oldTok, interactive()); c != 409 {
		t.Fatalf("precondition: refusal expected")
	}
	<-held // hold expires: the slot is now not parked and nobody re-dials
	_, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x")
	if !errors.Is(err, ErrNotHanded) || !errors.Is(err, ErrSlotStaleGeneration) {
		t.Fatalf("err = %v", err)
	}
}

func TestNewerGenerationMayDisplaceAndIsReported(t *testing.T) {
	r := newRig(t, nil)
	oldTok := r.secret(t, "sess-A")
	oldPoll := r.dial(t, oldTok, interactive())
	waitParked(t, r.h, "sess-A")

	errc := make(chan struct {
		rc  Receipt
		err error
	}, 1)
	// Queue a wake while the older generation is parked, but make it unable to take
	// it first: a newer generation displaces and is the one handed the wake.
	newTok := r.rotate(t, "sess-A")
	go func() {
		rc, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x")
		errc <- struct {
			rc  Receipt
			err error
		}{rc, err}
	}()
	// The older parked request is handed the wake first in the normal course; to
	// force the displacement case, take it from the newer generation's dial by
	// consuming the older response and re-offering.
	w1 := firstWake(t, <-oldPoll)
	got := r.dial(t, newTok, interactive())
	w2 := firstWake(t, <-got)
	if w2["wake_id"] != w1["wake_id"] {
		t.Fatalf("expected a re-offer of the same wake to the newer generation: %v %v", w1, w2)
	}
	r.post(t, "/subscribe/ack", newTok, withAcks(ackBody(w2, w2["ack_nonce"].(string))))
	res := <-errc
	if res.err != nil || res.rc.Detail != ReasonGenerationChanged {
		t.Fatalf("receipt = %+v err = %v", res.rc, res.err)
	}
}

func TestAckFromAnotherGenerationIsUnattributable(t *testing.T) {
	r := newRig(t, nil)
	oldTok := r.secret(t, "sess-A")
	newTok := r.rotate(t, "sess-A")
	got := r.dial(t, newTok, interactive())
	waitParked(t, r.h, "sess-A")
	errc := make(chan error, 1)
	go func() { _, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x"); errc <- err }()
	w := firstWake(t, <-got)
	// Right wake, right nonce, wrong principal.
	if _, out := r.post(t, "/subscribe/ack", oldTok, withAcks(ackBody(w, w["ack_nonce"].(string)))); out["accepted"] != float64(0) {
		t.Fatalf("an ack from a different generation was accepted: %v", out)
	}
	if err := <-errc; !errors.Is(err, ErrAckUnattributable) {
		t.Fatalf("err = %v", err)
	}
}

func TestAckWithAnotherSessionsCredentialIsRejectedAsUnknown(t *testing.T) {
	r := newRig(t, nil)
	tokA, tokB := r.secret(t, "sess-A"), r.secret(t, "sess-B")
	got := r.dial(t, tokA, interactive())
	waitParked(t, r.h, "sess-A")
	errc := make(chan error, 1)
	go func() { _, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x"); errc <- err }()
	w := firstWake(t, <-got)
	if _, out := r.post(t, "/subscribe/ack", tokB, withAcks(ackBody(w, w["ack_nonce"].(string)))); out["accepted"] != float64(0) {
		t.Fatalf("B accepted: %v", out)
	}
	for _, s := range r.h.Snapshot() {
		if s.Session == "sess-A" && s.Acked != 0 {
			t.Fatal("B completed A's wake")
		}
	}
	r.post(t, "/subscribe/ack", tokA, withAcks(ackBody(w, w["ack_nonce"].(string))))
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestByeMakesVerifyAbsentImmediately(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	go r.postQuiet("/subscribe", tok, interactive())
	waitParked(t, r.h, "sess-A")
	body := interactive()
	body["bye"] = true
	if c, out := r.post(t, "/subscribe", tok, body); c != 200 || out["closed"] != true {
		t.Fatalf("bye: %d %v", c, out)
	}
	if st := r.h.Verify(context.Background(), "sess-A", 0); st.State != Absent {
		t.Fatalf("after bye: %+v", st)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	r := newRig(t, nil)
	resp, err := http.Get(r.srv.URL + "/subscribe")
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("GET: %v %v", resp, err)
	}
	resp.Body.Close()
}

func TestCredentialFileNeverAppearsInResponses(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	body := interactive()
	body["hold_ms"] = -1
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", r.srv.URL+"/subscribe", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	if strings.Contains(buf.String(), tok) {
		t.Fatal("the credential was echoed in a response")
	}
}

// Unexpected displacement is the alert: the same credential generation taken
// over by a DIFFERENT process, with no rotation behind it. A reconnect of the
// same process, a rotation, and an unreported pid are not.
func TestUnexpectedDisplacementIsOnlyTheSameGenerationFromADifferentProcess(t *testing.T) {
	cases := []struct {
		name       string
		first      int
		second     int
		rotate     bool
		wantAlert  int
		wantGenChg int
	}{
		{"same process re-dials after a dropped connection", 100, 100, false, 0, 0},
		{"different process, same credential", 100, 200, false, 1, 0},
		{"rotation is accounting, not an alert", 100, 200, true, 0, 1},
		{"unreported pid cannot be called unexpected", 0, 200, false, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			tok := r.secret(t, "sess-A")
			old := r.dial(t, tok, interactivePID(tc.first))
			waitParked(t, r.h, "sess-A")
			second := tok
			if tc.rotate {
				second = r.rotate(t, "sess-A")
			}
			cur := r.dial(t, second, interactivePID(tc.second))
			if o := <-old; o["superseded"] != true {
				t.Fatalf("the first request was not displaced: %v", o)
			}
			waitParked(t, r.h, "sess-A")
			si := r.h.Snapshot()[0]
			if si.Unexpected != tc.wantAlert || si.GenChanges != tc.wantGenChg {
				t.Fatalf("unexpected=%d genChanges=%d, want %d and %d", si.Unexpected, si.GenChanges, tc.wantAlert, tc.wantGenChg)
			}
			st := r.h.Verify(context.Background(), "sess-A", 0)
			if st.UnexpectedDisplacements != tc.wantAlert {
				t.Fatalf("status = %+v", st)
			}
			r.h.Close()
			<-cur
		})
	}
}

func TestUnexpectedDisplacementIsReportedOnceOnADeliveredWake(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	old := r.dial(t, tok, interactivePID(100))
	waitParked(t, r.h, "sess-A")
	cur := r.dial(t, tok, interactivePID(200))
	<-old
	waitParked(t, r.h, "sess-A")

	errc := make(chan struct {
		rc  Receipt
		err error
	}, 1)
	go func() {
		rc, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x")
		errc <- struct {
			rc  Receipt
			err error
		}{rc, err}
	}()
	w := firstWake(t, <-cur)
	r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w, w["ack_nonce"].(string))))
	got := <-errc
	if got.err != nil || got.rc.Detail != ReasonUnexpectedDisplacement {
		t.Fatalf("first delivered wake: %+v %v", got.rc, got.err)
	}

	// Reported once: the next wake carries no note.
	cur2 := r.dial(t, tok, interactivePID(200))
	waitParked(t, r.h, "sess-A")
	errc2 := make(chan struct {
		rc  Receipt
		err error
	}, 1)
	go func() {
		rc, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "y")
		errc2 <- struct {
			rc  Receipt
			err error
		}{rc, err}
	}()
	w2 := firstWake(t, <-cur2)
	r.post(t, "/subscribe/ack", tok, withAcks(ackBody(w2, w2["ack_nonce"].(string))))
	got2 := <-errc2
	if got2.err != nil || got2.rc.Detail != "" {
		t.Fatalf("second delivered wake must carry no note: %+v %v", got2.rc, got2.err)
	}
}

// If the wake then FAILS, the alert still reaches the caller, as an extra cause
// on the failure, and stays pending for the next success.
func TestUnexpectedDisplacementSurfacesOnAFailedDeliverToo(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	old := r.dial(t, tok, interactivePID(100))
	waitParked(t, r.h, "sess-A")
	cur := r.dial(t, tok, interactivePID(200))
	<-old
	waitParked(t, r.h, "sess-A")
	errc := make(chan error, 1)
	go func() { _, err := r.h.Deliver(context.Background(), Target{SessionID: "sess-A"}, "x"); errc <- err }()
	firstWake(t, <-cur) // handed, never acked
	err := <-errc
	if !errors.Is(err, ErrAckTimeout) || !errors.Is(err, ErrUnexpectedDisplacement) {
		t.Fatalf("err = %v", err)
	}
	if r.h.Snapshot()[0].Unexpected != 1 {
		t.Fatal("counter lost")
	}
}

// A mod cannot learn its pid, so it identifies itself with a per-load random
// instance id. The predicate prefers it, falls back to pid, and calls an
// unreported holder "unknown", never "different".
func TestDifferentHolderUsesInstanceThenPid(t *testing.T) {
	cases := []struct {
		name         string
		first, next  ClientInfo
		wantDifferent bool
	}{
		{"same instance", ClientInfo{Instance: "aa"}, ClientInfo{Instance: "aa"}, false},
		{"different instance", ClientInfo{Instance: "aa"}, ClientInfo{Instance: "bb"}, true},
		{"instance beats a matching pid", ClientInfo{Instance: "aa", PID: 5}, ClientInfo{Instance: "bb", PID: 5}, true},
		{"instance beats a differing pid", ClientInfo{Instance: "aa", PID: 5}, ClientInfo{Instance: "aa", PID: 6}, false},
		{"old mod: pid fallback differs", ClientInfo{PID: 5}, ClientInfo{PID: 6}, true},
		{"old mod: pid fallback same", ClientInfo{PID: 5}, ClientInfo{PID: 5}, false},
		{"one side has no instance, no pid: unknown", ClientInfo{Instance: "aa"}, ClientInfo{}, false},
		{"neither reported: unknown", ClientInfo{}, ClientInfo{}, false},
	}
	for _, tc := range cases {
		got := differentHolder(&parker{instance: tc.first.Instance, pid: tc.first.PID}, tc.next)
		if got != tc.wantDifferent {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.wantDifferent)
		}
	}
}

func TestUnexpectedDisplacementFiresOnADifferentInstanceOverTheWire(t *testing.T) {
	r := newRig(t, nil)
	tok := r.secret(t, "sess-A")
	old := r.dial(t, tok, interactiveInstance("0123456789abcdef0123456789abcdef"))
	waitParked(t, r.h, "sess-A")
	same := r.dial(t, tok, interactiveInstance("0123456789abcdef0123456789abcdef"))
	<-old
	waitParked(t, r.h, "sess-A")
	if r.h.Snapshot()[0].Unexpected != 0 {
		t.Fatal("a reconnect of the same instance was flagged")
	}
	other := r.dial(t, tok, interactiveInstance("fedcba9876543210fedcba9876543210"))
	<-same
	waitParked(t, r.h, "sess-A")
	if r.h.Snapshot()[0].Unexpected != 1 {
		t.Fatalf("a different instance with the same credential was not flagged: %+v", r.h.Snapshot()[0])
	}
	r.h.Close()
	<-other
}
