package codexapp

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

type fakeServer struct {
	t         *testing.T
	loaded    []string
	status    string // thread/read status type; "" => return an rpc error
	mu        sync.Mutex
	methods   []string
	started   []map[string]any
	extra     []string // raw frames to send mid-call before responding
	unanswd   bool     // set if the client ever replies to a server request
	stall     bool     // never answer thread/loaded/list
	conns     int      // accepted connections
	fragments [][]byte // sent as one fragmented message before the first response
}

func newFake(t *testing.T, f *fakeServer) *Waker {
	t.Helper()
	f.t = t
	dir, err := os.MkdirTemp("", "cx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockDir := filepath.Join(dir, "app-server-control")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(sockDir, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns++
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	return New(dir)
}

func readClientFrame(r *bufio.Reader) ([]byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	n := int(h[1] & 0x7F)
	if n == 126 {
		var b [2]byte
		io.ReadFull(r, b[:])
		n = int(binary.BigEndian.Uint16(b[:]))
	}
	var mask [4]byte
	io.ReadFull(r, mask[:])
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return nil, err
	}
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return p, nil
}

func writeServerFrame(c net.Conn, s string) {
	b := []byte(s)
	hdr := []byte{0x81}
	if len(b) < 126 {
		hdr = append(hdr, byte(len(b)))
	} else {
		hdr = append(hdr, 126, byte(len(b)>>8), byte(len(b)))
	}
	c.Write(append(hdr, b...))
}

func (f *fakeServer) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	if _, err := http.ReadRequest(r); err != nil {
		return
	}
	c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
	for {
		p, err := readClientFrame(r)
		if err != nil {
			return
		}
		var m struct {
			ID     *int             `json:"id"`
			Method string           `json:"method"`
			Params map[string]any   `json:"params"`
			Result *json.RawMessage `json:"result"`
		}
		json.Unmarshal(p, &m)
		if m.ID != nil && m.Method == "" {
			f.mu.Lock()
			f.unanswd = true // a response from the client = it answered a server request
			f.mu.Unlock()
			continue
		}
		f.mu.Lock()
		f.methods = append(f.methods, m.Method)
		f.mu.Unlock()
		if m.ID == nil {
			continue
		}
		resp := func(result string) {
			writeServerFrame(c, `{"id":`+itoa(*m.ID)+`,"result":`+result+`}`)
		}
		for _, e := range f.extra {
			writeServerFrame(c, e)
		}
		for i, frag := range f.fragments {
			op := byte(0x0)
			if i == 0 {
				op = 0x1
			}
			fin := byte(0)
			if i == len(f.fragments)-1 {
				fin = 0x80
			}
			hdr := []byte{fin | op, 127}
			hdr = binary.BigEndian.AppendUint64(hdr, uint64(len(frag)))
			c.Write(append(hdr, frag...))
		}
		switch m.Method {
		case "initialize":
			resp(`{"userAgent":"fake"}`)
		case "thread/loaded/list":
			if f.stall {
				continue
			}
			b, _ := json.Marshal(map[string]any{"data": f.loaded, "nextCursor": nil})
			resp(string(b))
		case "thread/read":
			if f.status == "" {
				writeServerFrame(c, `{"id":`+itoa(*m.ID)+`,"error":{"code":-32600,"message":"nope"}}`)
			} else {
				resp(`{"thread":{"id":"x","status":{"type":"` + f.status + `"}}}`)
			}
		case "turn/start":
			f.mu.Lock()
			f.started = append(f.started, m.Params)
			f.mu.Unlock()
			resp(`{"turn":{"id":"t1","status":"inProgress"}}`)
		}
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func target(id string) mailbox.WakeTarget {
	return mailbox.WakeTarget{SessionID: id, Reach: mailbox.ReachAppServer}
}

const approval = `{"id":99,"method":"item/commandExecution/requestApproval","params":{"threadId":"th1"}}`

func TestVerifyAndWake(t *testing.T) {
	f := &fakeServer{loaded: []string{"other", "th1"}, status: "idle", extra: []string{approval, `{"method":"thread/status/changed","params":{}}`}}
	w := newFake(t, f)
	ctx := context.Background()
	if v := w.Verify(ctx, target("th1")); !v.OK {
		t.Fatalf("Verify = %+v, want OK", v)
	}
	if err := w.Wake(ctx, target("th1"), "mailbox: 1 item(s) waiting"); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conns != 1 {
		t.Errorf("Verify+Wake used %d connections, want 1", f.conns)
	}
	if len(f.started) != 1 || f.started[0]["threadId"] != "th1" {
		t.Fatalf("turn/start params = %v", f.started)
	}
	in := f.started[0]["input"].([]any)[0].(map[string]any)
	if in["type"] != "text" || in["text"] != "mailbox: 1 item(s) waiting" {
		t.Errorf("input = %v", in)
	}
	if f.unanswd {
		t.Error("client answered a server request (approval); it must stay silent")
	}
	for _, m := range f.methods {
		if m == "thread/resume" {
			t.Error("thread/resume must never be called")
		}
	}
	if f.methods[0] != "initialize" || f.methods[1] != "initialized" {
		t.Errorf("handshake order = %v", f.methods[:2])
	}
}

func TestVerifyNotLoadedStatus(t *testing.T) {
	for _, st := range []string{"notLoaded", "systemError"} {
		f := &fakeServer{loaded: []string{"th1"}, status: st}
		w := newFake(t, f)
		if v := w.Verify(context.Background(), target("th1")); v.OK || v.Transient || !strings.Contains(v.Reason, st) {
			t.Errorf("status %s: Verify = %+v, want definitive failure mentioning status", st, v)
		}
	}
}

func TestVerifyThreadAbsent(t *testing.T) {
	f := &fakeServer{loaded: []string{"a", "b"}, status: "idle"}
	w := newFake(t, f)
	if v := w.Verify(context.Background(), target("th1")); v.OK || v.Transient || v.Reason != "thread_not_loaded" {
		t.Errorf("Verify = %+v, want definitive thread_not_loaded", v)
	}
}

func TestVerifyThreadReadErrorStillLoaded(t *testing.T) {
	f := &fakeServer{loaded: []string{"th1"}}
	w := newFake(t, f)
	if v := w.Verify(context.Background(), target("th1")); !v.OK {
		t.Errorf("Verify = %+v, want OK when thread/read is unavailable", v)
	}
}

func TestTimeout(t *testing.T) {
	f := &fakeServer{loaded: []string{"th1"}, stall: true}
	w := newFake(t, f)
	start := time.Now()
	v := w.Verify(context.Background(), target("th1"))
	if v.OK || !v.Transient {
		t.Errorf("Verify = %+v on a stalled server, want transient failure", v)
	}
	if d := time.Since(start); d > OpTimeout+time.Second {
		t.Errorf("took %v, want about OpTimeout", d)
	}
	if err := New(t.TempDir()).Wake(context.Background(), target("th1"), "x"); err == nil {
		t.Error("Wake on a missing socket returned nil")
	}
}

func TestVerifyDialFailureIsTransient(t *testing.T) {
	v := New(t.TempDir()).Verify(context.Background(), target("th1"))
	if v.OK || !v.Transient || !strings.HasPrefix(v.Reason, "app_server_unreachable") {
		t.Errorf("Verify = %+v, want transient app_server_unreachable", v)
	}
}

func TestVerifyEmptyThreadIDIsDefinitive(t *testing.T) {
	v := New(t.TempDir()).Verify(context.Background(), target(""))
	if v.OK || v.Transient || v.Reason != mailbox.ReasonIdentity {
		t.Errorf("Verify = %+v, want definitive identity_mismatch", v)
	}
}

func TestWakeWithoutVerifyOpensOwnConnection(t *testing.T) {
	f := &fakeServer{loaded: []string{"th1"}, status: "idle"}
	w := newFake(t, f)
	if err := w.Wake(context.Background(), target("th1"), "x"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conns != 1 || len(f.started) != 1 {
		t.Errorf("conns=%d started=%d", f.conns, len(f.started))
	}
}

func TestVerifyThenWakeOtherThreadDoesNotReuse(t *testing.T) {
	f := &fakeServer{loaded: []string{"th1", "th2"}, status: "idle"}
	w := newFake(t, f)
	if v := w.Verify(context.Background(), target("th1")); !v.OK {
		t.Fatal(v)
	}
	if err := w.Wake(context.Background(), target("th2"), "x"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conns != 2 {
		t.Errorf("conns = %d, want 2", f.conns)
	}
}

func TestOversizeContinuationRejected(t *testing.T) {
	huge := strings.Repeat("a", maxFrame/2+1)
	f := &fakeServer{loaded: []string{"th1"}, status: "idle", extra: []string{
		`{"method":"x","params":{"p":"` + huge + `"}}`,
	}}
	w := newFake(t, f)
	// Server-side extra is sent as one text frame per entry; make the cap trip
	// with a fragmented message by sending two non-final frames.
	f.extra = nil
	f.fragments = [][]byte{[]byte(huge), []byte(huge)}
	if v := w.Verify(context.Background(), target("th1")); v.OK {
		t.Errorf("Verify = %+v, want failure on an oversize fragmented message", v)
	}
}

func TestWakeTimeoutIsError(t *testing.T) {
	// Server accepts the upgrade then goes silent.
	dir, _ := os.MkdirTemp("", "cx")
	t.Cleanup(func() { os.RemoveAll(dir) })
	os.MkdirAll(filepath.Join(dir, "app-server-control"), 0o700)
	ln, err := net.Listen("unix", filepath.Join(dir, "app-server-control", "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				r := bufio.NewReader(c)
				http.ReadRequest(r)
				c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
				io.Copy(io.Discard, r)
			}()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := New(dir).Wake(ctx, target("th1"), "x"); err == nil {
		t.Fatal("Wake against a silent server returned nil")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("took %v, ctx deadline not honored", time.Since(start))
	}
}

func TestReachAndBind(t *testing.T) {
	w := New("/nonexistent")
	if w.Reach() != mailbox.ReachAppServer {
		t.Errorf("Reach = %q", w.Reach())
	}
	tg := target("th1")
	if err := w.Bind(context.Background(), &tg); err != nil {
		t.Errorf("Bind: %v", err)
	}
}

func TestNewDefaultsCodexHome(t *testing.T) {
	t.Setenv("CODEX_HOME", "/some/home")
	if got := New("").socketPath(); got != "/some/home/app-server-control/app-server-control.sock" {
		t.Errorf("socketPath = %q", got)
	}
}
