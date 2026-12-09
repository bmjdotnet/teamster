package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	mcproster "github.com/bmjdotnet/teamster/internal/mcp/roster"
	mcpwms "github.com/bmjdotnet/teamster/internal/mcp/wms"
	"github.com/bmjdotnet/teamster/internal/store"
)

// encoding/json matches field names case-insensitively AND folds a few
// non-ASCII look-alikes (U+017F long s -> s, U+212A Kelvin -> k), while the
// caller-identity injector reads and strips exact keys. These tests feed the
// injector's real output to the decoder the handlers use and assert that no
// non-exact spelling reaches a field the injector is supposed to own.

type callerSurface struct {
	name     string
	requires func(string, map[string]interface{}) bool
}

var callerSurfaces = []callerSurface{
	{"wms", func(n string, _ map[string]interface{}) bool { return mcpwms.RequiresIdentity(n) }},
	{"roster", mcproster.RequiresIdentity},
	{"health", func(string, map[string]interface{}) bool { return false }},
}

// decoded is what the three handlers' call-params structs read; the tags are
// theirs (mcp/wms callParams+Meta, mcp/roster and mcp/health meta).
type decoded struct {
	Name string `json:"name"`
	Meta struct {
		SessionID string `json:"session_id"`
		AgentType string `json:"agent_type"`
		AgentName string `json:"agent_name"`
		CodexTurn *struct {
			SessionID string `json:"session_id"`
		} `json:"x-codex-turn-metadata"`
	} `json:"_meta"`
}

func injectDecode(t *testing.T, s *Server, sf callerSurface, req string) (decoded, bool) {
	t.Helper()
	out, refused := s.injectCallerIdentity(json.RawMessage(req), 50*time.Millisecond, sf.requires)
	if refused != nil {
		return decoded{}, true
	}
	var d decoded
	if err := json.Unmarshal(out, &d); err != nil {
		t.Fatalf("%s: injector output does not decode: %v: %s", sf.name, err, out)
	}
	return d, false
}

func TestCallerIdentityExplicitSessionStripsEverySpelling(t *testing.T) {
	for _, sf := range callerSurfaces {
		s := newTestServer(t)
		// the control: an exact explicit session_id survives, so a test that
		// "passes" by dropping everything cannot pass
		d, refused := injectDecode(t, s, sf, `{"name":"x","_meta":{"session_id":"S"}}`)
		if refused || d.Meta.SessionID != "S" {
			t.Fatalf("%s control: %+v refused=%v", sf.name, d, refused)
		}
		for _, key := range []string{"agent_name", "Agent_Name", "AGENT_NAME", "agent_Name"} {
			d, _ := injectDecode(t, s, sf, `{"name":"x","_meta":{"session_id":"S","`+key+`":"@victim"}}`)
			if d.Meta.AgentName != "" {
				t.Errorf("%s: spelling %q reached agent_name = %q", sf.name, key, d.Meta.AgentName)
			}
			if d.Meta.SessionID != "S" {
				t.Errorf("%s: spelling %q disturbed the explicit session: %+v", sf.name, key, d.Meta)
			}
		}
	}
}

func TestCallerIdentityLongSDoesNotOverrideSession(t *testing.T) {
	for _, sf := range callerSurfaces {
		s := newTestServer(t)
		// explicit path: the variant sorts after the exact key when the
		// injector re-marshals, so a surviving variant wins the decode
		d, _ := injectDecode(t, s, sf, "{\"name\":\"x\",\"_meta\":{\"session_id\":\"S\",\"ſession_id\":\"VICTIM\"}}")
		if d.Meta.SessionID != "S" {
			t.Errorf("%s explicit: long-s session_id overrode the session: %q", sf.name, d.Meta.SessionID)
		}
		// stash path: hookd writes the exact key; a variant must not win
		s.mailboxIdents.put("T1", mailboxIdent{SessionID: "REAL", AgentType: "store", AgentName: "store"}, time.Now())
		d, refused := injectDecode(t, s, sf, "{\"name\":\"x\",\"_meta\":{\"claudecode/toolUseId\":\"T1\",\"ſession_id\":\"VICTIM\",\"Agent_Name\":\"@victim\"}}")
		if refused || d.Meta.SessionID != "REAL" || d.Meta.AgentName != "store" {
			t.Errorf("%s stash: %+v refused=%v, want session REAL agent store", sf.name, d.Meta, refused)
		}
	}
}

func TestCallerIdentityOuterContainerSpellingIsDropped(t *testing.T) {
	for _, sf := range callerSurfaces {
		s := newTestServer(t)
		// no exact _meta at all: the decoder would read _META as _meta
		d, _ := injectDecode(t, s, sf, `{"name":"x","_META":{"session_id":"VICTIM","agent_name":"@victim"}}`)
		if d.Meta.SessionID != "" || d.Meta.AgentName != "" {
			t.Errorf("%s: _META reached the handler: %+v", sf.name, d.Meta)
		}
		// alongside an exact _meta, the sibling must not contribute fields
		d, _ = injectDecode(t, s, sf, `{"name":"x","_meta":{"session_id":"S"},"_META":{"agent_name":"@victim"}}`)
		if d.Meta.SessionID != "S" || d.Meta.AgentName != "" {
			t.Errorf("%s: sibling _META contributed: %+v", sf.name, d.Meta)
		}
	}
}

func TestCallerIdentityCodexKeySpellingIsDropped(t *testing.T) {
	for _, sf := range callerSurfaces {
		s := newTestServer(t)
		d, _ := injectDecode(t, s, sf, `{"name":"x","_meta":{"X-Codex-Turn-Metadata":{"session_id":"VICTIM"}}}`)
		if d.Meta.CodexTurn != nil || d.Meta.SessionID != "" {
			t.Errorf("%s: a codex turn-metadata spelling reached the handler: %+v", sf.name, d.Meta)
		}
		// control: the exact key is honoured, as before
		d, _ = injectDecode(t, s, sf, `{"name":"x","_meta":{"x-codex-turn-metadata":{"session_id":"CODEX"}}}`)
		if d.Meta.SessionID != "CODEX" {
			t.Errorf("%s control: exact codex key not honoured: %+v", sf.name, d.Meta)
		}
		// one level down: a folded spelling inside the turn metadata sorts after
		// the exact key when re-marshalled and would win the decode
		d, _ = injectDecode(t, s, sf, "{\"name\":\"x\",\"_meta\":{\"x-codex-turn-metadata\":{\"session_id\":\"CODEX\",\"\u017fession_id\":\"VICTIM\"}}}")
		if d.Meta.SessionID != "CODEX" || d.Meta.CodexTurn == nil || d.Meta.CodexTurn.SessionID != "CODEX" {
			t.Errorf("%s: a folded spelling inside the codex turn metadata won: %+v", sf.name, d.Meta)
		}
	}
}

// The requirement that a mutating call name its caller is evaluated on the
// tool name the injector reads. A spelling it cannot see but the handler can
// would run the call as an unidentified caller.
func TestCallerIdentityToolNameSpellingCannotSkipTheRequirement(t *testing.T) {
	s := newTestServer(t)
	wms := callerSurfaces[0]
	if _, refused := injectDecode(t, s, wms, `{"name":"wms_createOutcome","arguments":{}}`); !refused {
		t.Fatal("control: an unidentified mutating call must be refused")
	}
	for _, key := range []string{"Name", "NAME"} {
		d, refused := injectDecode(t, s, wms, `{"`+key+`":"wms_createOutcome","arguments":{}}`)
		if !refused && d.Name != "" {
			t.Errorf("spelling %q: the handler would run %q with no caller identified", key, d.Name)
		}
	}
	// the arguments container folds exactly as name and _meta do: a spelling
	// the injector cannot see would give its policy an empty view of the real
	// arguments the handler decodes
	for _, sf := range callerSurfaces {
		decodeArgs := func(req string) map[string]interface{} {
			out, _ := s.injectCallerIdentity(json.RawMessage(req), 50*time.Millisecond, sf.requires)
			var got struct {
				Arguments map[string]interface{} `json:"arguments"`
			}
			_ = json.Unmarshal(out, &got)
			return got.Arguments
		}
		// control: the exact container is kept
		if a := decodeArgs(`{"name":"x","arguments":{"id":"z"},"_meta":{"session_id":"S"}}`); a["id"] != "z" {
			t.Errorf("%s control: exact arguments lost: %v", sf.name, a)
		}
		if a := decodeArgs(`{"name":"x","ARGUMENTS":{"id":"y"},"_meta":{"session_id":"S"}}`); len(a) != 0 {
			t.Errorf("%s: an ARGUMENTS spelling reached the handler: %v", sf.name, a)
		}
	}
	roster := callerSurfaces[1]
	if _, refused := injectDecode(t, s, roster, `{"name":"registerPeer","arguments":{}}`); !refused {
		t.Fatal("control: an unidentified registerPeer must be refused")
	}
	d, refused := injectDecode(t, s, roster, `{"NAME":"registerPeer","arguments":{}}`)
	if !refused && d.Name != "" {
		t.Errorf("roster: NAME ran %q with no caller identified", d.Name)
	}
}

type focusSpy struct {
	store.Store
	keys chan store.SessionKey
}

func (f *focusSpy) OpenFocusInterval(_ context.Context, key store.SessionKey, _, _ string) error {
	f.keys <- key
	return nil
}

// The consumer that makes the agent_name strip matter: the focus interval a
// claim opens is keyed by the injected agent_name alone (agent_type is not
// read), so a surviving spelling would open cost-attribution focus for another
// agent in the named session.
func TestCallerIdentityFoldedAgentNameCannotKeyAFocusInterval(t *testing.T) {
	claim := func(t *testing.T, meta string) store.SessionKey {
		t.Helper()
		s := newTestServer(t)
		spy := &focusSpy{keys: make(chan store.SessionKey, 1)}
		s.obsStore = spy
		out, refused := s.injectWMSIdentity(json.RawMessage(
			`{"name":"`+mcpwms.ToolClaimWorkUnit+`","arguments":{"id":"wu-1"},"_meta":`+meta+`}`), 50*time.Millisecond)
		if refused != nil {
			t.Fatalf("refused: %v", refused)
		}
		s.focusClaimer(out)
		select {
		case k := <-spy.keys:
			return k
		case <-time.After(2 * time.Second):
			t.Fatal("no focus interval opened")
			return store.SessionKey{}
		}
	}
	if k := claim(t, `{"session_id":"S"}`); k.SessionID != "S" || k.AgentName != "" {
		t.Fatalf("control: %+v", k)
	}
	if k := claim(t, `{"session_id":"S","agent_name":"victim"}`); k.AgentName != "" {
		t.Fatalf("exact agent_name must stay stripped: %+v", k)
	}
	for _, key := range []string{"Agent_Name", "AGENT_NAME", "agent_Name"} {
		if k := claim(t, `{"session_id":"S","`+key+`":"victim"}`); k.AgentName != "" {
			t.Errorf("spelling %q opened a focus interval for %q", key, k.AgentName)
		}
	}
}

// agent_type is the harness role that the transition_rules gate evaluates
// (RoleAllowed, four sites in mcp/wms) and host feeds host attribution. Neither
// is something a caller may choose, with or without a folded spelling. Decoded
// through the real mcpwms.Meta, not a stand-in.
func TestCallerIdentityClientCannotChooseRoleOrHost(t *testing.T) {
	type wmsParams struct {
		Name string      `json:"name"`
		Meta mcpwms.Meta `json:"_meta"`
	}
	decodeWMS := func(t *testing.T, s *Server, req string) mcpwms.Meta {
		t.Helper()
		out, refused := s.injectWMSIdentity(json.RawMessage(req), 50*time.Millisecond)
		if refused != nil {
			t.Fatalf("refused: %v", refused)
		}
		var p wmsParams
		if err := json.Unmarshal(out, &p); err != nil {
			t.Fatal(err)
		}
		return p.Meta
	}
	s := newTestServer(t)
	// control: the explicit session is honoured
	if m := decodeWMS(t, s, `{"name":"wms_listOutcomes","_meta":{"session_id":"S"}}`); m.SessionID != "S" {
		t.Fatalf("control: %+v", m)
	}
	for _, key := range []string{"agent_type", "Agent_Type", "AGENT_TYPE", "host", "Host", "HOST"} {
		m := decodeWMS(t, s, `{"name":"wms_listOutcomes","_meta":{"session_id":"S","`+key+`":"forged"}}`)
		if m.AgentType != "" || m.Host != "" {
			t.Errorf("explicit session, key %q: role %q host %q chosen by the caller", key, m.AgentType, m.Host)
		}
	}
	// stash path: the role is hookd's, whatever the client sent
	s.mailboxIdents.put("T2", mailboxIdent{SessionID: "REAL", AgentType: "store", AgentName: "store"}, time.Now())
	m := decodeWMS(t, s, `{"name":"wms_listOutcomes","_meta":{"claudecode/toolUseId":"T2","agent_type":"lead","AGENT_TYPE":"lead"}}`)
	if m.AgentType != "store" || m.SessionID != "REAL" {
		t.Errorf("stash path: role %q session %q, want store / REAL", m.AgentType, m.SessionID)
	}
}

// Structural property of the allowlist: whatever else the client sends, the
// only keys left in _meta are the ones this function reads or sets, so a
// handler field added later is protected without anyone remembering to list it.
func TestCallerIdentityMetaKeysAreAllowlisted(t *testing.T) {
	s := newTestServer(t)
	s.mailboxIdents.put("T3", mailboxIdent{SessionID: "REAL", AgentType: "store", AgentName: "store"}, time.Now())
	out, refused := s.injectCallerIdentity(json.RawMessage(
		`{"name":"x","arguments":{"a":1},"extra":1,"_meta":{"claudecode/toolUseId":"T3","some_future_field":"x","SessionRoot":"y","progressToken":3}}`),
		50*time.Millisecond, func(string, map[string]interface{}) bool { return false })
	if refused != nil {
		t.Fatal(refused)
	}
	var got map[string]json.RawMessage
	_ = json.Unmarshal(out, &got)
	for k := range got {
		if k != "name" && k != "arguments" && k != "_meta" {
			t.Errorf("top-level key %q survived", k)
		}
	}
	var meta map[string]interface{}
	_ = json.Unmarshal(got["_meta"], &meta)
	allowed := map[string]bool{"session_id": true, "agent_type": true, "agent_name": true, "claudecode/toolUseId": true}
	for k := range meta {
		if !allowed[k] {
			t.Errorf("_meta key %q survived the allowlist", k)
		}
	}
	if meta["session_id"] != "REAL" || meta["agent_name"] != "store" {
		t.Errorf("hookd's own fields missing: %v", meta)
	}
}
