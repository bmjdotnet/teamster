package store

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// autoTeamCases is the Go-side truth table. It extends the seed set in
// mysql/migrate_v79_test.go with a trailing-newline row; the v79 SQL REGEXP
// differs there (its $ matches before a final newline, Go's does not), so this
// table pins the Go guard only and does not assert cross-engine equivalence.
var autoTeamCases = []struct {
	name string
	in   string
	auto bool
}{
	{"auto", "session-ef421d59", true},
	{"all digits", "session-00000000", true},
	{"real team", "brainwright", false},
	{"uppercase hex", "session-EF421D59", false},
	{"7 hex", "session-ef421d5", false},
	{"9 hex", "session-ef421d599", false},
	{"prefixed", "my-session-ef421d59", false},
	{"suffixed", "session-ef421d59-x", false},
	{"non-hex suffix", "session-ef421dzz", false},
	{"trailing newline", "session-ef421d59\n", false},
	{"empty", "", false},
}

// recorder is a slog.Handler that keeps every record, so tests assert on the
// structured attributes rather than on one handler's text formatting.
type recorder struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *recorder) WithGroup(string) slog.Handler            { return r }
func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec.Clone())
	return nil
}

func (r *recorder) warns() []slog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []slog.Record
	for _, rec := range r.recs {
		if rec.Level == slog.LevelWarn {
			out = append(out, rec)
		}
	}
	return out
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.recs)
}

func attrs(rec slog.Record) map[string]string {
	m := map[string]string{}
	rec.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()
		return true
	})
	return m
}

// captureWarn swaps the default slog logger for a recorder and resets the
// process-global throttle clock, restoring both on cleanup. Tests using it must
// not run in parallel.
func captureWarn(t *testing.T) *recorder {
	t.Helper()
	rec := &recorder{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(rec))

	autoTeamWarnMu.Lock()
	prevWarn := autoTeamLastWarn
	autoTeamLastWarn = time.Time{}
	autoTeamWarnMu.Unlock()

	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
		autoTeamWarnMu.Lock()
		autoTeamLastWarn = prevWarn
		autoTeamWarnMu.Unlock()
	})
	return rec
}

func TestIsAutoTeamName(t *testing.T) {
	for _, tc := range autoTeamCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAutoTeamName(tc.in); got != tc.auto {
				t.Errorf("IsAutoTeamName(%q) = %v, want %v", tc.in, got, tc.auto)
			}
		})
	}
}

// The counter is process-global, so every assertion here is a delta taken around
// the call under test, never an absolute value.
func TestNormalizeTeamName(t *testing.T) {
	captureWarn(t)
	for _, tc := range autoTeamCases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.in
			if tc.auto {
				want = ""
			}
			if got := NormalizeTeamName("test", "s-1", tc.in); got != want {
				t.Errorf("NormalizeTeamName(%q) = %q, want %q", tc.in, got, want)
			}
		})
	}
}

func TestNormalizeTeamName_CounterFiresOnlyOnRealNormalisation(t *testing.T) {
	rec := captureWarn(t)

	for _, in := range []string{"", "brainwright", "session-EF421D59", "session-ef421d5", "session-ef421d59-x"} {
		before := AutoTeamNormalizedTotal()
		NormalizeTeamName("test", "s-1", in)
		if d := AutoTeamNormalizedTotal() - before; d != 0 {
			t.Errorf("input %q: counter moved by %d, want 0", in, d)
		}
	}
	if n := rec.count(); n != 0 {
		t.Errorf("non-auto inputs produced %d log records, want 0", n)
	}

	before := AutoTeamNormalizedTotal()
	for i := 1; i <= 3; i++ {
		NormalizeTeamName("test", "s-1", "session-ef421d59")
		if d := AutoTeamNormalizedTotal() - before; d != int64(i) {
			t.Fatalf("after %d auto names counter delta = %d, want %d", i, d, i)
		}
	}
}

func TestNormalizeTeamName_WarnThrottle(t *testing.T) {
	rec := captureWarn(t)
	warns := func() int { return len(rec.warns()) }

	NormalizeTeamName("UpsertSession", "s-abc", "session-ef421d59")
	if warns() != 1 {
		t.Fatalf("first normalisation: %d warns, want 1", warns())
	}
	// The rejected value and the session id are the reason this line exists, and
	// they must be structured attributes (queryable), not text in the message.
	w := rec.warns()[0]
	got := attrs(w)
	for k, want := range map[string]string{"op": "UpsertSession", "session_id": "s-abc", "team_name": "session-ef421d59"} {
		if got[k] != want {
			t.Errorf("warn attr %s = %q, want %q (attrs %v)", k, got[k], want, got)
		}
	}
	if !strings.Contains(w.Message, "teamster_store_auto_team_name_normalized_total") {
		t.Errorf("warn message does not name the metric: %q", w.Message)
	}
	if strings.Contains(w.Message, "s-abc") {
		t.Errorf("session id leaked into the message instead of an attribute: %q", w.Message)
	}

	before := AutoTeamNormalizedTotal()
	NormalizeTeamName("UpsertSession", "s-abc", "session-ef421d59")
	NormalizeTeamName("UpsertSession", "s-abc", "session-ef421d59")
	if warns() != 1 {
		t.Errorf("within window: %d warns, want 1 (throttled)", warns())
	}
	if d := AutoTeamNormalizedTotal() - before; d != 2 {
		t.Errorf("throttled calls must still count: delta %d, want 2", d)
	}

	// Wind the throttle clock back to just inside, then just past, the window.
	setLastWarn := func(age time.Duration) {
		autoTeamWarnMu.Lock()
		autoTeamLastWarn = time.Now().Add(-age)
		autoTeamWarnMu.Unlock()
	}
	setLastWarn(autoTeamWarnEvery - time.Minute)
	NormalizeTeamName("UpsertSession", "s-abc", "session-ef421d59")
	if warns() != 1 {
		t.Errorf("just inside window: %d warns, want 1", warns())
	}
	setLastWarn(autoTeamWarnEvery + time.Second)
	NormalizeTeamName("UpsertSession", "s-abc", "session-ef421d59")
	if warns() != 2 {
		t.Errorf("past window: %d warns, want 2", warns())
	}
}

func TestRejectAutoTeamName(t *testing.T) {
	for _, tc := range autoTeamCases {
		t.Run(tc.name, func(t *testing.T) {
			err := RejectAutoTeamName("SetRosterTeamName", tc.in)
			if !tc.auto {
				if err != nil {
					t.Errorf("RejectAutoTeamName(%q) = %v, want nil", tc.in, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("RejectAutoTeamName(%q) = nil, want error", tc.in)
			}
			if !errors.Is(err, ErrPrecondition) {
				t.Errorf("error does not wrap ErrPrecondition: %v", err)
			}
			for _, frag := range []string{"SetRosterTeamName", tc.in, "implicit session-<prefix>"} {
				if !strings.Contains(err.Error(), frag) {
					t.Errorf("error %q missing %q", err.Error(), frag)
				}
			}
		})
	}
}

func TestRejectAutoTeamName_DoesNotTouchCounter(t *testing.T) {
	rec := captureWarn(t)
	before := AutoTeamNormalizedTotal()
	_ = RejectAutoTeamName("SetSessionTeam", "session-ef421d59")
	if d := AutoTeamNormalizedTotal() - before; d != 0 {
		t.Errorf("reject moved the normalised counter by %d, want 0", d)
	}
	if n := rec.count(); n != 0 {
		t.Errorf("reject produced %d log records, want 0", n)
	}
}
