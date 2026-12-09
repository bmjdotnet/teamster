package ccsock

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

const pid = 4242

type env struct {
	w        *Waker
	proc     string
	sockDir  string
	sessions string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root, err := os.MkdirTemp("", "cc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	e := &env{proc: filepath.Join(root, "proc"), sockDir: filepath.Join(root, "s"), sessions: filepath.Join(root, "sess")}
	for _, d := range []string{e.proc, e.sockDir, e.sessions} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.Chmod(e.sockDir, 0o700)
	e.w = &Waker{procRoot: e.proc, sockDirs: []string{e.sockDir}, sessionsDir: e.sessions, uid: os.Getuid()}
	return e
}

func (e *env) setProc(t *testing.T, start uint64, argv ...string) {
	t.Helper()
	d := filepath.Join(e.proc, fmt.Sprint(pid))
	os.MkdirAll(d, 0o755)
	stat := fmt.Sprintf("%d (cl) au)de) S%s %d 0 0\n", pid, strings.Repeat(" 0", 18), start)
	if err := os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cmdline"), []byte(strings.Join(argv, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func paneTarget() mailbox.WakeTarget {
	return mailbox.WakeTarget{SessionRoot: "r", AgentName: "store", Backend: "pane", Reach: mailbox.ReachSocket,
		PID: pid, ParentSessionID: "psid", SessionID: "sid"}
}

func (e *env) listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("unix", filepath.Join(e.sockDir, fmt.Sprintf("%d.sock", pid)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestPidReuseEvictionViaStarttimeAndArgv(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	argv := []string{"/home/u/.local/bin/claude", "--agent-name", "Store", "--parent-session-id", "psid"}
	e.setProc(t, 1000, argv...)
	tg := paneTarget()
	if err := e.w.Bind(ctx, &tg); err != nil {
		t.Fatal(err)
	}
	if tg.PIDStartTime != 1000 {
		t.Fatalf("starttime parsed after last ')': %d", tg.PIDStartTime)
	}
	if r := e.w.Verify(ctx, tg); !r.OK {
		t.Fatalf("verify: %s", r.Reason)
	}
	e.setProc(t, 1001, argv...)
	if r := e.w.Verify(ctx, tg); r.OK {
		t.Fatal("changed starttime must fail")
	}
	e.setProc(t, 1000, "claude", "--agent-name", "other", "--parent-session-id", "psid")
	if r := e.w.Verify(ctx, tg); r.OK {
		t.Fatal("changed --agent-name must fail")
	}
	e.setProc(t, 1000, "claude", "--agent-name", "store", "--parent-session-id", "different")
	if r := e.w.Verify(ctx, tg); r.OK {
		t.Fatal("changed --parent-session-id must fail")
	}
	e.setProc(t, 1000, "claude", "--agent-name=store", "--parent-session-id=psid")
	if r := e.w.Verify(ctx, tg); !r.OK {
		t.Fatal("= form must verify")
	}
	os.RemoveAll(filepath.Join(e.proc, fmt.Sprint(pid)))
	if r := e.w.Verify(ctx, tg); r.OK {
		t.Fatal("dead pid must fail")
	}
	bad := tg
	bad.PID = 0
	if err := e.w.Bind(ctx, &bad); err == nil {
		t.Fatal("no pid must fail Bind")
	}
}

func TestLeadIdentity(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	lead := mailbox.WakeTarget{SessionRoot: "r", AgentName: "team-lead", Backend: "lead", Reach: mailbox.ReachSocket, PID: pid, SessionID: "sid"}
	e.setProc(t, 5, "/home/u/.local/share/claude/versions/2.1.319")
	if err := e.w.Bind(ctx, &lead); err != nil {
		t.Fatalf("lead bind: %v", err)
	}
	os.WriteFile(filepath.Join(e.sessions, fmt.Sprintf("%d.json", pid)), []byte(`{"sessionId":"sid","peerToken":"secret"}`), 0o600)
	if r := e.w.Verify(ctx, lead); !r.OK {
		t.Fatalf("matching sessionId: %s", r.Reason)
	}
	os.WriteFile(filepath.Join(e.sessions, fmt.Sprintf("%d.json", pid)), []byte(`{"sessionId":"other"}`), 0o600)
	if r := e.w.Verify(ctx, lead); r.OK {
		t.Fatal("sessionId mismatch must fail")
	}
	os.WriteFile(filepath.Join(e.sessions, fmt.Sprintf("%d.json", pid)), []byte(`{"peerToken":"x"}`), 0o600)
	if r := e.w.Verify(ctx, lead); !r.OK {
		t.Fatal("a sessions file without sessionId is not a mismatch")
	}
	e.setProc(t, 5, "claude", "--agent-name", "x", "--parent-session-id", "p")
	if err := e.w.Bind(ctx, &lead); err == nil {
		t.Fatal("a lead with --agent-name is a pane, not the lead")
	}
	e.setProc(t, 5, "/usr/bin/vim")
	if err := e.w.Bind(ctx, &lead); err == nil {
		t.Fatal("non-claude argv0 must fail")
	}
}

func TestWriteLandsExactLine(t *testing.T) {
	e := newEnv(t)
	l := e.listen(t)
	got := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		s, _ := bufio.NewReader(c).ReadString('\n')
		got <- s
	}()
	if err := e.w.Wake(t.Context(), paneTarget(), `mailbox: 1 item(s) waiting — call mailbox_checkin(agent="store")`); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-got:
		want := `{"type":"user","message":{"role":"user","content":"mailbox: 1 item(s) waiting — call mailbox_checkin(agent=\"store\")"}}` + "\n"
		if s != want {
			t.Fatalf("got %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing written")
	}
}

func TestPathDerivedOnlyFromPid(t *testing.T) {
	e := newEnv(t)
	l := e.listen(t)
	decoy, err := net.Listen("unix", filepath.Join(filepath.Dir(e.sockDir), "x"))
	if err != nil {
		t.Fatal(err)
	}
	defer decoy.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			bufio.NewReader(c).ReadString('\n')
			c.Close()
			accepted <- struct{}{}
		}
	}()
	go func() {
		if c, err := decoy.Accept(); err == nil {
			c.Close()
			t.Error("decoy reached")
		}
	}()
	tg := paneTarget()
	tg.SessionID, tg.AgentName, tg.ParentSessionID = "../../x", "../x", "../../x"
	if err := e.w.Wake(t.Context(), tg, "hi"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("pid socket not used")
	}
	if p, _ := e.w.socketPath(tg.PID); filepath.Dir(p) != e.sockDir || filepath.Base(p) != fmt.Sprintf("%d.sock", pid) {
		t.Fatalf("path %s", p)
	}
}

func TestUnsafeSocketsRefused(t *testing.T) {
	t.Run("symlinked socket", func(t *testing.T) {
		e := newEnv(t)
		real := filepath.Join(filepath.Dir(e.sockDir), "real.sock")
		l, err := net.Listen("unix", real)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		os.Symlink(real, filepath.Join(e.sockDir, fmt.Sprintf("%d.sock", pid)))
		if err := e.w.Wake(t.Context(), paneTarget(), "x"); err == nil {
			t.Fatal("symlinked socket must be refused")
		}
	})
	t.Run("0755 dir", func(t *testing.T) {
		e := newEnv(t)
		e.listen(t)
		os.Chmod(e.sockDir, 0o755)
		if err := e.w.Wake(t.Context(), paneTarget(), "x"); err == nil {
			t.Fatal("group/world accessible dir must be refused")
		}
	})
	t.Run("wrong owner", func(t *testing.T) {
		e := newEnv(t)
		e.listen(t)
		e.w.uid = os.Getuid() + 1
		if err := e.w.Wake(t.Context(), paneTarget(), "x"); err == nil {
			t.Fatal("foreign-owned dir must be refused")
		}
	})
	t.Run("regular file", func(t *testing.T) {
		e := newEnv(t)
		os.WriteFile(filepath.Join(e.sockDir, fmt.Sprintf("%d.sock", pid)), nil, 0o600)
		if err := e.w.Wake(t.Context(), paneTarget(), "x"); err == nil {
			t.Fatal("a non-socket must be refused")
		}
	})
	t.Run("fallback dir", func(t *testing.T) {
		e := newEnv(t)
		e.w.sockDirs = []string{filepath.Join(e.sockDir, "missing"), e.sockDir}
		e.listen(t)
		if _, err := e.w.socketPath(pid); err != nil {
			t.Fatalf("second candidate must be tried: %v", err)
		}
	})
}

func TestVerifyClassifiesTransientVsDefinitive(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	argv := []string{"claude", "--agent-name", "store", "--parent-session-id", "psid"}
	e.setProc(t, 1000, argv...)
	tg := paneTarget()
	if err := e.w.Bind(ctx, &tg); err != nil {
		t.Fatal(err)
	}
	e.setProc(t, 1001, argv...)
	if r := e.w.Verify(ctx, tg); r.OK || r.Transient {
		t.Fatalf("starttime change is definitive: %+v", r)
	}
	e.setProc(t, 1000, "claude", "--agent-name", "other", "--parent-session-id", "psid")
	if r := e.w.Verify(ctx, tg); r.OK || r.Transient {
		t.Fatalf("argv mismatch is definitive: %+v", r)
	}
	os.RemoveAll(filepath.Join(e.proc, fmt.Sprint(pid)))
	if r := e.w.Verify(ctx, tg); r.OK || r.Transient {
		t.Fatalf("ENOENT (pid gone) is definitive: %+v", r)
	}
	// a non-ENOENT /proc read error is transient
	e.setProc(t, 1000, argv...)
	statPath := filepath.Join(e.proc, fmt.Sprint(pid), "stat")
	os.Remove(statPath)
	os.Mkdir(statPath, 0o755)
	if r := e.w.Verify(ctx, tg); r.OK || !r.Transient {
		t.Fatalf("stat read error is transient: %+v", r)
	}
	os.Remove(statPath)
	e.setProc(t, 1000, argv...)
	cmd := filepath.Join(e.proc, fmt.Sprint(pid), "cmdline")
	os.Remove(cmd)
	os.Mkdir(cmd, 0o755)
	if r := e.w.Verify(ctx, tg); r.OK || !r.Transient {
		t.Fatalf("cmdline read error is transient: %+v", r)
	}
}

func TestEngineWakeLineThroughRealSocket(t *testing.T) {
	e := newEnv(t)
	argv := []string{"claude", "--agent-name", "store", "--parent-session-id", "psid"}
	e.setProc(t, 1000, argv...)
	l := e.listen(t)
	st, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := wake.New(st, nil, wake.DefaultConfig(), e.w)
	ctx := t.Context()
	if err := eng.Register(ctx, mailbox.WakeTarget{SessionRoot: "r", AgentName: "store", Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: pid, ParentSessionID: "psid"}); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		s, _ := bufio.NewReader(c).ReadString('\n')
		got <- s
	}()
	p := eng.Plan(ctx, "r", "store", "")
	res, err := st.QueueWithWake(ctx, &mailbox.Mail{SessionRoot: "r", ToName: "store", FromName: "lead", Body: "x"}, p.Claim)
	if err != nil {
		t.Fatal(err)
	}
	if out := eng.AfterQueue(ctx, "r", "store", p, res); out.Wake != mailbox.WakeSent {
		t.Fatalf("%+v", out)
	}
	select {
	case s := <-got:
		var m struct {
			Message struct{ Content string } `json:"message"`
		}
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		base, _ := wake.WakeText(1, false, "store")
		if !regexp.MustCompile("^" + regexp.QuoteMeta(base) + ` \[wake [0-9a-f]{8}\]$`).MatchString(m.Message.Content) {
			t.Fatalf("socket line must be WakeText + unique suffix: %q", m.Message.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing written")
	}
}
