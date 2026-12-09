package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestParity_AgentSpawnOutcome runs the fixture shared with
// skel/lib/scripts/test_teamster_agentspawn.py, which runs the same cases
// against teamster.py's _agent_spawn_outcome.
func TestParity_AgentSpawnOutcome(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "agentspawn_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []struct {
			Name    string      `json:"name"`
			Resp    interface{} `json:"resp"`
			Status  string      `json:"status"`
			AgentID string      `json:"agent_id"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			st, id := agentSpawnOutcome(c.Resp)
			if st != c.Status || id != c.AgentID {
				t.Fatalf("got (%q, %q), want (%q, %q)", st, id, c.Status, c.AgentID)
			}
		})
	}
}

// TestParity_AgentSpawnEvents runs whole payloads through ProcessEvent; the
// Python test runs the same payloads through teamster.py's main().
func TestParity_AgentSpawnEvents(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "agentspawn_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Events []struct {
			Name    string            `json:"name"`
			Payload json.RawMessage   `json:"payload"`
			Want    map[string]string `json:"want"`
		} `json:"events"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Events) == 0 {
		t.Fatal("fixture has no events")
	}
	for _, c := range f.Events {
		t.Run(c.Name, func(t *testing.T) {
			withIdentity(t, parentArgs{}, false)
			var ev HookEvent
			var raw map[string]interface{}
			if err := json.Unmarshal(c.Payload, &ev); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(c.Payload, &raw); err != nil {
				t.Fatal(err)
			}
			ProcessEvent(ev, raw, "http://127.0.0.1:1/event", t.TempDir(), true)
			got := map[string]string{}
			for k, v := range raw {
				if strings.HasPrefix(k, "_agent_spawn_") {
					got[k], _ = v.(string)
				}
			}
			if !reflect.DeepEqual(got, c.Want) {
				t.Fatalf("got %v, want %v", got, c.Want)
			}
		})
	}
}
