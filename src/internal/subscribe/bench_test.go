package subscribe

import (
	"fmt"
	"os"
	"testing"
)

func benchCreds(b *testing.B, sessions int) *Credentials {
	b.Helper()
	c := NewCredentials(b.TempDir(), CredOptions{})
	if why := c.Disabled(); why != "" {
		b.Fatalf("cannot hold credentials: %s", why)
	}
	b.Cleanup(c.Close)
	return c
}

// The common case on /event: the session already has a current credential.
// Ensure must stay O(1) in the number of sessions and files.
func BenchmarkEnsureNothingToDo(b *testing.B) {
	for _, n := range []int{1, 1000, 20000} {
		b.Run(fmt.Sprintf("sessions=%d", n), func(b *testing.B) {
			c := benchCreds(b, n)
			// Populate registry entries without writing 20k files.
			for i := 0; i < n; i++ {
				c.mu.Lock()
				s := fmt.Sprintf("sess-%d", i)
				c.gen++
				h := hashOf(s)
				c.entries[h] = &credEntry{session: s, gen: c.gen, expires: c.opt.Now().Add(DefaultCredTTL)}
				c.sessions[s] = &sessionCreds{cur: h, lastCheck: c.opt.Now()}
				c.mu.Unlock()
			}
			s := "sess-0"
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := c.Ensure(s); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// The once-a-minute path: the file is re-checked with a stat.
func BenchmarkEnsureWithStatRecheck(b *testing.B) {
	c := benchCreds(b, 1)
	if err := c.Ensure("sess-0"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.mu.Lock()
		c.sessions["sess-0"].lastCheck = c.opt.Now().Add(-2 * 60 * 1e9)
		c.mu.Unlock()
		if err := c.Ensure("sess-0"); err != nil {
			b.Fatal(err)
		}
	}
}

// What the stat costs on its own, for scale.
func BenchmarkStatOnly(b *testing.B) {
	c := benchCreds(b, 1)
	c.Ensure("sess-0")
	p := c.Path("sess-0")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := os.Stat(p); err != nil {
			b.Fatal(err)
		}
	}
}

// First event of a session: a write, once per session per ~8 h.
func BenchmarkEnsureIssue(b *testing.B) {
	c := benchCreds(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := c.Ensure(fmt.Sprintf("new-%d", i)); err != nil {
			b.Fatal(err)
		}
	}
}

// The session-id check that runs on every call, measured alone.
func BenchmarkSessionIDRegexp(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if !sessionIDRe.MatchString("1f958e70-ee79-4a84-be57-9c260888c9bc") {
			b.Fatal()
		}
	}
}

// Contention: every /event handler goroutine goes through the same mutex.
func BenchmarkEnsureNothingToDoParallel(b *testing.B) {
	c := benchCreds(b, 1)
	sessions := make([]string, 64)
	for i := range sessions {
		sessions[i] = fmt.Sprintf("1f958e70-ee79-4a84-be57-%012d", i)
		if err := c.Ensure(sessions[i]); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			i++
			if err := c.Ensure(sessions[i%len(sessions)]); err != nil {
				b.Fatal(err)
			}
		}
	})
}
