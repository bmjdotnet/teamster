package subscribe

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A stat that stalls must not hold the lock: Authenticate (every /subscribe) and
// Ensure (every hub-local /event) must keep working while one session's
// once-a-minute stat is stuck. The window is made controllable through the
// statFile seam, so the red is reachable on demand and not by luck.
func TestStatRecheckIsNotUnderTheLock(t *testing.T) {
	c, clk, _ := newCreds(t)
	if err := c.Ensure("s"); err != nil {
		t.Fatal(err)
	}
	secret, _ := os.ReadFile(c.Path("s"))
	stall := make(chan struct{})
	entered := make(chan struct{}, 4)
	c.statFile = func(string) (os.FileMode, error) {
		entered <- struct{}{}
		<-stall
		return 0o600, nil
	}
	clk.add(2 * time.Minute)
	go c.Ensure("s")
	<-entered
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Authenticate(context.Background(), string(secret))
		c.Ensure("s") // within the claimed minute: fast path
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		close(stall) // let the stuck goroutines finish so cleanup cannot deadlock
		t.Fatal("the stat recheck holds the lock: Authenticate/Ensure waited on it")
	}
	close(stall)
}

// The recheck claim is a rate limiter on a resource that may be failing. When
// the credential directory is gone, both the stat and the reissue fail, the
// registry entry is left as it was, and without the claim EVERY event would
// stat and retry the write. With it, a burst costs one attempt, and a minute
// later it tries again. (If the reissue succeeded the claim would not matter,
// because publishing resets it: the failing reissue is what makes this test
// able to fail.)
func TestFailingDiskCostsOneAttemptPerMinuteNotOnePerEvent(t *testing.T) {
	c, clk, _ := newCreds(t)
	if err := c.Ensure("s"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(c.dir); err != nil {
		t.Fatal(err)
	}
	stats := 0
	real := c.statFile
	c.statFile = func(p string) (os.FileMode, error) { stats++; return real(p) }
	clk.add(2 * time.Minute)
	var failures int
	for i := 0; i < 200; i++ {
		if err := c.Ensure("s"); err != nil {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("precondition: exactly one reissue attempt should have run and failed, got %d failures", failures)
	}
	if stats != 1 {
		t.Fatalf("200 events against a failing disk made %d stats, want 1", stats)
	}
	clk.add(2 * time.Minute)
	_ = c.Ensure("s")
	if stats != 2 {
		t.Fatalf("a minute later: %d stats, want 2 (self-healing retry)", stats)
	}
}

// Rotation must not leave entries that no session points at.
func TestRotationLeavesNoOrphanedEntries(t *testing.T) {
	c, clk, _ := newCreds(t)
	for i := 0; i < 5; i++ {
		if err := c.Ensure("s"); err != nil {
			t.Fatal(err)
		}
		clk.add(DefaultCredTTL - DefaultRenewBefore + time.Minute)
	}
	if err := c.Ensure("s"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) > 2 {
		t.Fatalf("%d entries for one session after several rotations: previous generations leaked", len(c.entries))
	}
}

// Many sessions issuing at once: no cross-talk, every file authenticates to its own session.
func TestConcurrentIssueForManySessionsIsIndependent(t *testing.T) {
	c, _, _ := newCreds(t)
	var wg sync.WaitGroup
	ids := []string{"a1", "b2", "c3", "d4", "e5", "f6", "g7", "h8"}
	for _, id := range ids {
		wg.Add(1)
		go func(id string) { defer wg.Done(); _ = c.Ensure(id) }(id)
	}
	wg.Wait()
	for _, id := range ids {
		b, err := os.ReadFile(filepath.Join(c.dir, id+credExt))
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Authenticate(context.Background(), string(b))
		if err != nil || got.Session != id {
			t.Fatalf("%s: %+v %v", id, got, err)
		}
	}
}
