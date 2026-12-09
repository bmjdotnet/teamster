package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

// parityFixture is shared with skel/lib/scripts/test_teamster_parentargs.py,
// which runs the same cases against teamster.py (the remote Python client).
// hookd must not be able to tell which client sent an event, so a case that
// passes here must pass there.
type parityFixture struct {
	Walk []struct {
		Name  string `json:"name"`
		Table map[string]struct {
			Argv []string `json:"argv"`
			PPID int      `json:"ppid"`
		} `json:"table"`
		Start   int         `json:"start"`
		Want    *parityArgs `json:"want"`
		WantPID *int        `json:"want_pid"`
	} `json:"walk"`
	Apply []struct {
		Name      string            `json:"name"`
		Identity  *parityArgs       `json:"identity"`
		Event     map[string]string `json:"event"`
		Want      map[string]string `json:"want"`
		SkipTrace bool              `json:"skip_trace"`
	} `json:"apply"`
}

type parityArgs struct {
	AgentName       string `json:"agent_name"`
	ParentSessionID string `json:"parent_session_id"`
	AgentID         string `json:"agent_id"`
}

func loadParity(t *testing.T) parityFixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "parentargs_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f parityFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestParity_Walk(t *testing.T) {
	for _, c := range loadParity(t).Walk {
		t.Run(c.Name, func(t *testing.T) {
			table := fakeProc{}
			for k, v := range c.Table {
				pid, err := strconv.Atoi(k)
				if err != nil {
					t.Fatal(err)
				}
				table[pid] = struct {
					argv []string
					ppid int
				}{v.Argv, v.PPID}
			}
			a, ok := walkParentArgs(table.reader(), c.Start)
			if c.Want == nil {
				if ok {
					t.Fatalf("got %+v, want no identity", a)
				}
				return
			}
			want := parentArgs{c.Want.AgentName, c.Want.ParentSessionID, c.Want.AgentID}
			if !ok || a != want {
				t.Fatalf("got (%+v, %v), want %+v", a, ok, want)
			}
		})
	}
}

func TestParity_WalkOwnerPID(t *testing.T) {
	for _, c := range loadParity(t).Walk {
		t.Run(c.Name, func(t *testing.T) {
			table := fakeProc{}
			for k, v := range c.Table {
				pid, err := strconv.Atoi(k)
				if err != nil {
					t.Fatal(err)
				}
				table[pid] = struct {
					argv []string
					ppid int
				}{v.Argv, v.PPID}
			}
			pid, ok := walkOwnerPID(table.reader(), c.Start)
			if c.WantPID == nil {
				if ok {
					t.Fatalf("got pid %d, want none", pid)
				}
				return
			}
			if !ok || pid != *c.WantPID {
				t.Fatalf("got (%d, %v), want %d", pid, ok, *c.WantPID)
			}
		})
	}
}

func TestParity_Apply(t *testing.T) {
	for _, c := range loadParity(t).Apply {
		t.Run(c.Name, func(t *testing.T) {
			if c.Identity == nil {
				withIdentity(t, parentArgs{}, false)
			} else {
				withIdentity(t, parentArgs{c.Identity.AgentName, c.Identity.ParentSessionID, c.Identity.AgentID}, true)
			}
			ev := HookEvent{SessionID: c.Event["session_id"], AgentType: c.Event["agent_type"], AgentID: c.Event["agent_id"]}
			sid := ev.SessionID
			if sid == "" {
				sid = "unknown"
			}
			dir := t.TempDir()
			raw := map[string]interface{}{}
			applyParentIdentity(ev, sid, dir, raw)
			got := map[string]string{}
			for k, v := range raw {
				got[k], _ = v.(string)
			}
			if !reflect.DeepEqual(got, c.Want) {
				t.Fatalf("fields = %v, want %v", got, c.Want)
			}
			_, err := os.Stat(filepath.Join(dir, sid[:min(len(sid), 12)]+".argvskip"))
			if (err == nil) != c.SkipTrace {
				t.Fatalf("skip trace present=%v, want %v", err == nil, c.SkipTrace)
			}
		})
	}
}
