package subscribe

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newCreds(t *testing.T) (*Credentials, *clock, string) {
	t.Helper()
	dir := t.TempDir()
	clk := &clock{t: time.Now()}
	c := NewCredentials(dir, CredOptions{Now: clk.now})
	if why := c.Disabled(); why != "" {
		t.Fatalf("test environment cannot hold credentials: %s", why)
	}
	t.Cleanup(c.Close)
	return c, clk, dir
}

func TestEnsureWritesAMode0600FileThatAuthenticatesOnlyThatSession(t *testing.T) {
	c, _, _ := newCreds(t)
	if err := c.Ensure("sess-A"); err != nil {
		t.Fatal(err)
	}
	if err := c.Ensure("sess-B"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(c.Path("sess-A"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", fi, err)
	}
	a, _ := os.ReadFile(c.Path("sess-A"))
	b, _ := os.ReadFile(c.Path("sess-B"))
	ida, err := c.Authenticate(context.Background(), string(a))
	if err != nil || ida.Session != "sess-A" {
		t.Fatalf("A: %+v %v", ida, err)
	}
	idb, _ := c.Authenticate(context.Background(), string(b))
	if idb.Session != "sess-B" || idb.Generation == ida.Generation {
		t.Fatalf("B: %+v vs %+v", idb, ida)
	}
	if _, err := c.Authenticate(context.Background(), string(a)+"0"); err == nil {
		t.Fatal("a near-miss value authenticated")
	}
}

func TestSessionIdsThatCannotBeFileNamesAreRefused(t *testing.T) {
	c, _, dir := newCreds(t)
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", ".hidden", "a\x00b", "sess A"} {
		if err := c.Ensure(bad); err == nil {
			t.Errorf("Ensure(%q) was accepted", bad)
		}
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, credDirName)); len(ents) != 0 {
		t.Fatalf("a refused id left files behind: %v", ents)
	}
	if _, err := os.Stat(filepath.Join(dir, "escape"+credExt)); err == nil {
		t.Fatal("a path-traversing session id escaped the credential directory")
	}
}

func TestEnsureIsIdempotentWithinTheTTL(t *testing.T) {
	c, clk, _ := newCreds(t)
	c.Ensure("s")
	first, _ := os.ReadFile(c.Path("s"))
	clk.add(time.Hour)
	c.Ensure("s")
	again, _ := os.ReadFile(c.Path("s"))
	if string(first) != string(again) {
		t.Fatal("a still-fresh credential was rotated")
	}
}

func TestRotationKeepsThePreviousGenerationOnlyForTheOverlap(t *testing.T) {
	c, clk, _ := newCreds(t)
	ctx := context.Background()
	c.Ensure("s")
	old, _ := os.ReadFile(c.Path("s"))
	idOld, _ := c.Authenticate(ctx, string(old))

	clk.add(DefaultCredTTL - DefaultRenewBefore + time.Minute)
	c.Ensure("s")
	cur, _ := os.ReadFile(c.Path("s"))
	idCur, err := c.Authenticate(ctx, string(cur))
	if err != nil || idCur.Generation <= idOld.Generation {
		t.Fatalf("rotation must issue a strictly newer generation: %+v %+v %v", idOld, idCur, err)
	}
	if _, err := c.Authenticate(ctx, string(old)); err != nil {
		t.Fatalf("the previous generation must survive the overlap: %v", err)
	}
	clk.add(DefaultRotateOverlap + time.Second)
	if _, err := c.Authenticate(ctx, string(old)); err == nil {
		t.Fatal("the previous generation outlived the overlap")
	}
	if _, err := c.Authenticate(ctx, string(cur)); err != nil {
		t.Fatalf("the current generation must still be valid: %v", err)
	}
}

func TestExpiredCredentialAuthenticatesNothingAndSweepRemovesTheFile(t *testing.T) {
	c, clk, _ := newCreds(t)
	c.Ensure("s")
	tok, _ := os.ReadFile(c.Path("s"))
	clk.add(DefaultCredTTL + time.Minute)
	if _, err := c.Authenticate(context.Background(), string(tok)); err == nil {
		t.Fatal("an expired credential authenticated")
	}
	if n := c.Sweep(); n != 1 {
		t.Fatalf("sweep dropped %d", n)
	}
	if _, err := os.Stat(c.Path("s")); err == nil {
		t.Fatal("sweep left an expired credential file on disk")
	}
}

func TestDeletedFileIsReissued(t *testing.T) {
	c, clk, _ := newCreds(t)
	c.Ensure("s")
	if err := os.Remove(c.Path("s")); err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Minute) // past the re-check interval
	if err := c.Ensure("s"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.Path("s")); err != nil {
		t.Fatalf("file not reissued: %v", err)
	}
}

func TestStartupRemovesCredentialsLeftByAPreviousHookd(t *testing.T) {
	dir := t.TempDir()
	cd := filepath.Join(dir, credDirName)
	os.MkdirAll(cd, 0o700)
	stale := filepath.Join(cd, "old-session"+credExt)
	os.WriteFile(stale, []byte("leftover"), 0o600)
	c := NewCredentials(dir, CredOptions{})
	defer c.Close()
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("a credential file from a previous process survived startup")
	}
	if _, err := c.Authenticate(context.Background(), "leftover"); err == nil {
		t.Fatal("a leftover file's content authenticated")
	}
}

func TestCloseRemovesWhatWasWritten(t *testing.T) {
	c, _, _ := newCreds(t)
	c.Ensure("s")
	c.Close()
	if _, err := os.Stat(c.Path("s")); err == nil {
		t.Fatal("credential file survived Close")
	}
}

// With no data dir the credentials are disabled and say so; nothing is guessed.
func TestNoDataDirMeansNoCredentialsAndNoGuessedPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	c := NewCredentials("", CredOptions{})
	if c.Disabled() == "" {
		t.Fatal("credentials must be disabled without a data directory")
	}
	if err := c.Ensure("s"); err == nil {
		t.Fatal("Ensure succeeded without a data directory")
	}
	if ents, _ := os.ReadDir(home); len(ents) != 0 {
		t.Fatalf("a path was guessed under $HOME: %v", ents)
	}
}

// The mode probe must be able to fail. A filesystem that reports 0670 for a
// file written 0600 (NFS has been measured doing this) disables credentials and
// no file is ever written; the control arm proves the same probe passes when
// the modes survive.
func TestFilesystemThatDoesNotEnforceModesDisablesCredentials(t *testing.T) {
	control := NewCredentials(t.TempDir(), CredOptions{})
	defer control.Close()
	if control.Disabled() != "" {
		t.Fatalf("control: a mode-enforcing directory must pass the probe: %s", control.Disabled())
	}

	orig := statPerm
	t.Cleanup(func() { statPerm = orig })
	statPerm = func(path string) (os.FileMode, error) {
		fi, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		if fi.IsDir() {
			return fi.Mode().Perm(), nil
		}
		return 0o670, nil // what NFS rendered a 0600 file as
	}
	dir := t.TempDir()
	c := NewCredentials(dir, CredOptions{})
	defer c.Close()
	if c.Disabled() == "" {
		t.Fatal("the probe passed on a filesystem that does not preserve modes")
	}
	if err := c.Ensure("s"); err == nil {
		t.Fatal("Ensure wrote a credential into a directory whose modes are not enforced")
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, credDirName)); len(ents) != 0 {
		t.Fatalf("files in an unprotected credential directory: %v", ents)
	}
}

// Moving the session-id check off Ensure's fast path is only safe if no other
// route puts an id into the registry. This fails if one can: it drives the
// single entry point (issueLocked) directly with ids that must never get in, and checks the
// registry and the directory afterwards.
func TestOnlyValidatedSessionIdsCanReachTheRegistry(t *testing.T) {
	c, _, dir := newCreds(t)
	bad := []string{"", ".", "..", "../escape", "a/b", ".hidden", "a\x00b", "sess A", "x\n"}
	for _, id := range bad {
		c.mu.Lock()
		err := c.issueLocked(id, nil, c.opt.Now())
		c.mu.Unlock()
		if err == nil {
			t.Errorf("issueLocked(%q) accepted an id that is not a safe file name", id)
		}
	}
	for _, id := range bad {
		if err := c.Ensure(id); err == nil {
			t.Errorf("Ensure(%q) accepted a bad id", id)
		}
	}
	if c.Count() != 0 {
		t.Fatalf("an unvalidated id reached the registry: %d sessions", c.Count())
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, credDirName)); len(ents) != 0 {
		t.Fatalf("files for unvalidated ids: %v", ents)
	}
	if err := c.Ensure("1f958e70-ee79-4a84-be57-9c260888c9bc"); err != nil || c.Count() != 1 {
		t.Fatalf("a valid id was refused: %v (%d)", err, c.Count())
	}
}
