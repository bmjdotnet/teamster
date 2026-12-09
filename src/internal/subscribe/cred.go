package subscribe

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Credential defaults.
const (
	DefaultCredTTL     = 12 * time.Hour
	DefaultRenewBefore = 4 * time.Hour
	// DefaultRotateOverlap keeps the previous generation valid after a rotation,
	// so a request already in flight under it can finish and its ack still lands.
	DefaultRotateOverlap = 2 * time.Minute
	credDirName          = "subscribe"
	credExt              = ".tok"
)

// sessionIDRe is the only shape of session id that becomes a file name. It
// cannot contain a path separator and cannot begin with a dot.
var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// CredOptions tunes Credentials. Zero values take the defaults.
type CredOptions struct {
	TTL           time.Duration
	RenewBefore   time.Duration
	RotateOverlap time.Duration
	Now           func() time.Time
}

type credEntry struct {
	session string
	gen     uint64
	expires time.Time
}

type sessionCreds struct {
	cur         hashKey
	prev        hashKey
	prevExpires time.Time
	lastCheck   time.Time
}

type hashKey [sha256.Size]byte

// Credentials issues, stores and verifies the per-session channel credential.
//
// The secret is written to <dataDir>/subscribe/<session_id>.tok, mode 0600, and
// only its hash is kept in memory. hookd's restart therefore invalidates every
// credential: the mod gets a 401 and re-reads the file hookd rewrites on the
// next hook event.
//
// What it authenticates: a process that can read that file, i.e. the session's
// OS user on the hub, ASSUMING the filesystem enforces and the OS respects the
// mode. That second half is probed at startup and the other-user read is not
// yet tested; do not read this as stronger than it is.
type Credentials struct {
	dir string
	opt CredOptions

	mu       sync.Mutex
	entries  map[hashKey]*credEntry
	sessions map[string]*sessionCreds
	gen      uint64

	disabled string

	// statFile reads a path's permission bits. A seam, so a test can block inside
	// the stat and prove the lock is not held across it.
	statFile func(path string) (os.FileMode, error)
}

// NewCredentials prepares dir/subscribe. It never guesses a location: an empty
// dataDir yields a disabled Credentials that issues nothing and says why.
//
// It removes every *.tok left by a previous hookd (their hashes are gone, so
// they authenticate nothing) and then proves the directory enforces the modes
// it sets. If it cannot prove that, it is disabled rather than writing a
// credential whose protection is imaginary.
func NewCredentials(dataDir string, opt CredOptions) *Credentials {
	if opt.TTL <= 0 {
		opt.TTL = DefaultCredTTL
	}
	if opt.RenewBefore <= 0 {
		opt.RenewBefore = DefaultRenewBefore
	}
	if opt.RotateOverlap <= 0 {
		opt.RotateOverlap = DefaultRotateOverlap
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	c := &Credentials{opt: opt, entries: map[hashKey]*credEntry{}, sessions: map[string]*sessionCreds{}, statFile: statPerm}
	if dataDir == "" {
		c.disabled = "no data directory configured; not guessing a credential path"
		return c
	}
	c.dir = filepath.Join(dataDir, credDirName)
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		c.disabled = fmt.Sprintf("cannot create %s: %v", c.dir, err)
		return c
	}
	if err := os.Chmod(c.dir, 0o700); err != nil {
		c.disabled = fmt.Sprintf("cannot chmod %s: %v", c.dir, err)
		return c
	}
	if ents, err := os.ReadDir(c.dir); err == nil {
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), credExt) || strings.HasPrefix(e.Name(), ".") {
				_ = os.Remove(filepath.Join(c.dir, e.Name()))
			}
		}
	}
	if err := probeModes(c.dir); err != nil {
		c.disabled = err.Error()
	}
	if c.disabled != "" {
		slog.Error("subscribe: credentials disabled, no credential file will be written", "reason", c.disabled)
	}
	return c
}

// probeModes writes a file with the modes credentials use and reads the modes
// back. A filesystem that renders 0600 as anything else (NFS has been measured
// doing exactly that) cannot protect a credential.
func probeModes(dir string) error {
	p := filepath.Join(dir, ".probe")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot write probe in %s: %v", dir, err)
	}
	f.Close()
	defer os.Remove(p)
	if err := os.Chmod(p, 0o600); err != nil {
		return fmt.Errorf("cannot chmod probe in %s: %v", dir, err)
	}
	got, err := statPerm(p)
	if err != nil {
		return fmt.Errorf("cannot stat probe in %s: %v", dir, err)
	}
	if got != 0o600 {
		return fmt.Errorf("%s does not enforce file modes (wrote 0600, read back %04o)", dir, got)
	}
	dgot, err := statPerm(dir)
	if err != nil || dgot != 0o700 {
		return fmt.Errorf("%s does not enforce directory modes", dir)
	}
	return nil
}

// statPerm reads a path's permission bits. A variable so a test can stand in
// for a filesystem that does not preserve them.
var statPerm = func(path string) (os.FileMode, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Mode().Perm(), nil
}

// Disabled returns why credentials are not being issued, or "".
func (c *Credentials) Disabled() string { return c.disabled }

// Dir is the credential directory ("" when disabled for lack of a data dir).
func (c *Credentials) Dir() string { return c.dir }

// Path is where a session's credential file lives.
func (c *Credentials) Path(session string) string {
	return filepath.Join(c.dir, session+credExt)
}

func hashOf(secret string) hashKey { return sha256.Sum256([]byte(secret)) }

// Ensure makes sure session has a live credential file, issuing or rotating as
// needed. It is called for every hub-local hook event, so the common case is a
// map lookup under a short lock. Not-yet is normal: a session gets its file on
// the first event hookd sees from it, and a new session id (after /clear) on its
// first event.
//
// The once-a-minute stat of the file runs OUTSIDE the lock. It is the frequent
// file operation (once per session per minute), and a stalled disk under c.mu
// would stall every /event and every Authenticate. Issuing a credential (a
// write, once per session per ~8 h) still runs under the lock: that half has a
// reservation design written and reviewed but deliberately not landed (see the
// deliverable).
func (c *Credentials) Ensure(session string) error {
	if c.disabled != "" {
		return errors.New(c.disabled)
	}
	now := c.opt.Now()
	c.mu.Lock()
	// No validation on the fast path: the only way a session id enters
	// c.sessions is issueLocked, which validates it, so a hit has passed.
	// TestOnlyValidatedSessionIdsCanReachTheRegistry holds that invariant.
	if sc := c.sessions[session]; sc != nil {
		cur := c.entries[sc.cur]
		if cur != nil && cur.expires.Sub(now) > c.opt.RenewBefore {
			if now.Sub(sc.lastCheck) < time.Minute {
				c.mu.Unlock()
				return nil
			}
			// The file can be deleted behind our back, so it is re-checked about
			// once a minute. The claim is taken BEFORE the stat and is not given
			// back if the stat or the reissue fails: it is a rate limiter on a
			// resource that may be failing. A session whose file is missing retries
			// once a minute, not once per event.
			sc.lastCheck = now
			c.mu.Unlock()
			if mode, err := c.statFile(c.Path(session)); err == nil && mode == 0o600 {
				return nil
			}
			c.mu.Lock()
		}
	}
	defer c.mu.Unlock()
	return c.issueLocked(session, c.sessions[session], c.opt.Now())
}

// issueLocked is the single entry point by which a session id reaches the
// registry (c.sessions) and the file system, so it is where the id is checked.
func (c *Credentials) issueLocked(session string, old *sessionCreds, now time.Time) error {
	if !sessionIDRe.MatchString(session) {
		return fmt.Errorf("subscribe: session id %q is not usable as a credential file name", session)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("subscribe: cannot generate credential: %v", err)
	}
	secret := hex.EncodeToString(raw[:])
	tmp, err := os.CreateTemp(c.dir, ".issue-*")
	if err != nil {
		return fmt.Errorf("subscribe: cannot write credential: %v", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := os.Chmod(tmpName, 0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("subscribe: cannot chmod credential: %v", err)
	}
	if _, err := tmp.WriteString(secret); err != nil {
		tmp.Close()
		return fmt.Errorf("subscribe: cannot write credential: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("subscribe: cannot write credential: %v", err)
	}
	if err := os.Rename(tmpName, c.Path(session)); err != nil {
		return fmt.Errorf("subscribe: cannot install credential: %v", err)
	}

	c.gen++
	h := hashOf(secret)
	c.entries[h] = &credEntry{session: session, gen: c.gen, expires: now.Add(c.opt.TTL)}
	sc := &sessionCreds{cur: h, lastCheck: now}
	if old != nil {
		// prev is the current generation as the registry has it now, and the
		// generation before that is dropped so nothing in c.entries is
		// unreachable from c.sessions.
		delete(c.entries, old.prev)
		sc.prev = old.cur
		sc.prevExpires = now.Add(c.opt.RotateOverlap)
		if pe := c.entries[old.cur]; pe != nil && pe.expires.After(sc.prevExpires) {
			pe.expires = sc.prevExpires
		}
	}
	c.sessions[session] = sc
	return nil
}

// Revoke drops a session's credentials and file.
func (c *Credentials) Revoke(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sc := c.sessions[session]; sc != nil {
		delete(c.entries, sc.cur)
		delete(c.entries, sc.prev)
		delete(c.sessions, session)
		if c.disabled == "" && sessionIDRe.MatchString(session) {
			_ = os.Remove(c.Path(session))
		}
	}
}

// Sweep removes expired credentials and their files. Returns how many sessions
// were dropped.
func (c *Credentials) Sweep() int {
	now := c.opt.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for session, sc := range c.sessions {
		cur := c.entries[sc.cur]
		if cur == nil || !cur.expires.After(now) {
			delete(c.entries, sc.cur)
			delete(c.entries, sc.prev)
			delete(c.sessions, session)
			if c.disabled == "" {
				_ = os.Remove(c.Path(session))
			}
			n++
			continue
		}
		if sc.prev != (hashKey{}) && !sc.prevExpires.After(now) {
			delete(c.entries, sc.prev)
			sc.prev = hashKey{}
		}
	}
	return n
}

// Authenticate implements Authenticator. It accepts only a value this registry
// issued and has not expired; anything else, including a roster bearer token,
// is unauthenticated.
func (c *Credentials) Authenticate(_ context.Context, token string) (Identity, error) {
	if token == "" {
		return Identity{}, ErrUnauthenticated
	}
	h := hashOf(token)
	now := c.opt.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[h]
	if e == nil || !e.expires.After(now) {
		return Identity{}, ErrUnauthenticated
	}
	return Identity{Session: e.session, Generation: e.gen}, nil
}

// Count is the number of sessions holding a live credential.
func (c *Credentials) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sessions)
}

// Close removes every credential file this registry wrote. They authenticate
// nothing once the process is gone, so leaving them would only leave secrets
// on disk.
func (c *Credentials) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disabled == "" {
		for session := range c.sessions {
			_ = os.Remove(c.Path(session))
		}
	}
	c.entries = map[hashKey]*credEntry{}
	c.sessions = map[string]*sessionCreds{}
}
