// Package ccsock is the Claude Code inbox-socket Waker.
package ccsock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

// WriteTimeout bounds one socket write.
const WriteTimeout = 500 * time.Millisecond

// Waker writes one user-message line to a Claude Code process's inbox socket.
type Waker struct {
	procRoot    string
	sockDirs    []string
	sessionsDir string
	uid         int
}

// New returns a Waker rooted at the real /proc and the current user's socket dirs.
func New() *Waker {
	uid := os.Getuid()
	home, _ := os.UserHomeDir()
	return &Waker{
		procRoot: "/proc",
		sockDirs: []string{
			fmt.Sprintf("/run/user/%d/cc-socks", uid),
			fmt.Sprintf("/tmp/cc-socks-%d", uid),
		},
		sessionsDir: filepath.Join(home, ".claude", "sessions"),
		uid:         uid,
	}
}

func (w *Waker) Reach() string { return mailbox.ReachSocket }

// Bind fills PIDStartTime from /proc and checks the process is what the event claimed.
func (w *Waker) Bind(ctx context.Context, t *mailbox.WakeTarget) error {
	if t.PID <= 1 {
		return errors.New("no pid")
	}
	st, err := startTime(w.procRoot, t.PID)
	if err != nil {
		return err
	}
	t.PIDStartTime = st
	return w.checkIdentity(*t)
}

// Verify re-checks starttime and argv identity before every write. A /proc
// read error other than ENOENT is transient; a vanished pid, a changed
// starttime or an argv mismatch is a definitive eviction.
func (w *Waker) Verify(ctx context.Context, t mailbox.WakeTarget) wake.VerifyResult {
	if t.PID <= 1 {
		return wake.VerifyResult{Reason: mailbox.ReasonEvicted}
	}
	st, err := startTime(w.procRoot, t.PID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return wake.VerifyResult{Reason: mailbox.ReasonEvicted}
		}
		return wake.VerifyResult{Reason: "proc_read_failed", Transient: true}
	}
	if st != t.PIDStartTime {
		return wake.VerifyResult{Reason: mailbox.ReasonEvicted}
	}
	if err := w.checkIdentity(t); err != nil {
		var re *readError
		if errors.As(err, &re) {
			if errors.Is(re.err, fs.ErrNotExist) {
				return wake.VerifyResult{Reason: mailbox.ReasonEvicted}
			}
			return wake.VerifyResult{Reason: "proc_read_failed", Transient: true}
		}
		return wake.VerifyResult{Reason: mailbox.ReasonIdentity}
	}
	return wake.VerifyResult{OK: true}
}

// readError marks a /proc read failure (as opposed to an identity mismatch).
type readError struct{ err error }

func (e *readError) Error() string { return e.err.Error() }
func (e *readError) Unwrap() error { return e.err }

func (w *Waker) checkIdentity(t mailbox.WakeTarget) error {
	argv, err := cmdline(w.procRoot, t.PID)
	if err != nil {
		return &readError{err}
	}
	name, hasName := flagValue(argv, "--agent-name")
	switch t.Backend {
	case "pane":
		if !hasName || mailbox.NormalizeName(name) != t.AgentName {
			return errors.New("agent-name mismatch")
		}
		parent, ok := flagValue(argv, "--parent-session-id")
		if !ok || parent != t.ParentSessionID {
			return errors.New("parent-session-id mismatch")
		}
	case "lead":
		if hasName || !isClaudeProcess(argv[0]) {
			return errors.New("not a lead claude process")
		}
		if w.sessionsDir != "" && t.SessionID != "" {
			if sid, ok := readSessionID(filepath.Join(w.sessionsDir, strconv.Itoa(t.PID)+".json")); ok && sid != t.SessionID {
				return errors.New("session id mismatch")
			}
		}
	default:
		return errors.New("unsupported backend")
	}
	return nil
}

// readSessionID reads only the sessionId field of a ~/.claude/sessions file.
func readSessionID(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var v struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(b, &v) != nil || v.SessionID == "" {
		return "", false
	}
	return v.SessionID, true
}

// socketPath finds a safe socket for the pid; the path derives from the pid only.
func (w *Waker) socketPath(pid int) (string, error) {
	var last error = errors.New("no socket")
	for _, d := range w.sockDirs {
		di, err := os.Lstat(d)
		if err != nil {
			last = err
			continue
		}
		if !di.IsDir() || di.Mode().Perm()&0o077 != 0 || !ownedBy(di, w.uid) {
			last = errors.New("unsafe socket dir")
			continue
		}
		p := filepath.Join(d, strconv.Itoa(pid)+".sock")
		si, err := os.Lstat(p)
		if err != nil {
			last = err
			continue
		}
		if si.Mode()&os.ModeSocket == 0 || !ownedBy(si, w.uid) {
			last = errors.New("unsafe socket")
			continue
		}
		return p, nil
	}
	return "", last
}

func ownedBy(fi os.FileInfo, uid int) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

type wireMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type wireLine struct {
	Type    string  `json:"type"`
	Message wireMsg `json:"message"`
}

// Wake writes one user-message line. No auth line, never a token.
func (w *Waker) Wake(ctx context.Context, t mailbox.WakeTarget, text string) error {
	p, err := w.socketPath(t.PID)
	if err != nil {
		return err
	}
	line, err := json.Marshal(wireLine{Type: "user", Message: wireMsg{Role: "user", Content: text}})
	if err != nil {
		return err
	}
	d := net.Dialer{Timeout: WriteTimeout}
	c, err := d.DialContext(ctx, "unix", p)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetWriteDeadline(time.Now().Add(WriteTimeout))
	_, err = c.Write(append(line, '\n'))
	return err
}
