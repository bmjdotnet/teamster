package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

func wakeTarget(name string) mailbox.WakeTarget {
	return mailbox.WakeTarget{SessionRoot: "root", AgentName: name, Runtime: mailbox.RuntimeClaudeCode,
		Backend: "pane", Reach: mailbox.ReachSocket, PID: 4242, PIDStartTime: 99}
}

func want(s *Store, to string, bypass bool) (mailbox.QueueResult, error) {
	return s.QueueWithWake(context.Background(), mail(to, "team-lead", "hi"), mailbox.WakeClaim{Want: true, BypassInFlight: bypass})
}

func TestMigrationV1ToV2PreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_version (version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range migrations[0].up {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (1)`)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO mail (session_root,to_name,from_name,class,body,body_bytes,created_at) VALUES ('root','store','lead','normal','old',3,1)`); err != nil {
		t.Fatal(err)
	}
	db.ExecContext(ctx, `INSERT INTO mailbox_state (session_root,agent_name,last_poke_at) VALUES ('root','store',5)`)
	db.Close()

	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ds, err := s.Depth(ctx, "root", "store")
	if err != nil || ds[0].Depth != 1 {
		t.Fatalf("depth after migrate: %v %+v", err, ds)
	}
	ins, _ := s.Inspect(ctx, "root", "store")
	if ins[0].LastPokeAt == nil {
		t.Fatal("last_poke_at lost in migration")
	}
	if err := s.UpsertWakeTarget(ctx, wakeTarget("store")); err != nil {
		t.Fatal(err)
	}
	var v int
	s.db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v)
	if v != 4 {
		t.Fatalf("schema version = %d", v)
	}
}

func TestMigrationV3RewritesRemoteReason(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_version (version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:2] {
		for _, stmt := range m.up {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (2)`)
	for _, row := range [][3]string{{"a", "remote", "claude_code"}, {"b", "in_process", "claude_code"}, {"c", "", "claude_code"}, {"d", "remote", "codex"}} {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO wake_target (session_root,agent_name,runtime,backend,reach,reason,updated_at) VALUES ('root',?, ?,'pane','unreachable',?,1)`,
			row[0], row[2], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, want := range map[string]string{"a": mailbox.ReasonHubNotLocal, "b": mailbox.ReasonInProcess, "c": "", "d": mailbox.ReasonHubNotLocal} {
		got, err := s.GetWakeTarget(ctx, "root", name)
		if err != nil || got.Reason != want {
			t.Fatalf("%s: reason %q err %v, want %q", name, got.Reason, err, want)
		}
	}
}

func TestConcurrentClaimExactlyOne(t *testing.T) {
	s, _ := newTest(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	claimed, inflight := 0, 0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := want(s, "store", false)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Claimed {
				claimed++
			} else if r.InFlight {
				inflight++
			}
		}()
	}
	wg.Wait()
	if claimed != 1 || inflight != 31 {
		t.Fatalf("claimed=%d inflight=%d", claimed, inflight)
	}
}

func TestInFlightPredicate(t *testing.T) {
	ctx := context.Background()
	t.Run("ttl expiry", func(t *testing.T) {
		s, c := newTest(t)
		if r, _ := want(s, "store", false); !r.Claimed {
			t.Fatal("first claim")
		}
		if r, _ := want(s, "store", false); r.Claimed || !r.InFlight {
			t.Fatal("second should be in flight")
		}
		c.advance(181 * time.Second)
		if r, _ := want(s, "store", false); !r.Claimed {
			t.Fatal("wake past TTL must not be in flight")
		}
	})
	t.Run("checkin ends it", func(t *testing.T) {
		s, c := newTest(t)
		want(s, "store", false)
		c.advance(time.Second)
		if _, err := s.Checkin(ctx, "root", "store", 0); err != nil {
			t.Fatal(err)
		}
		c.advance(time.Second)
		if r, _ := want(s, "store", false); !r.Claimed {
			t.Fatal("a wake older than the latest checkin is not in flight")
		}
	})
	t.Run("turn start ends it", func(t *testing.T) {
		s, c := newTest(t)
		s.UpsertWakeTarget(ctx, wakeTarget("store"))
		want(s, "store", false)
		c.advance(time.Second)
		if err := s.SetTurnStarted(ctx, "root", "store", c.now()); err != nil {
			t.Fatal(err)
		}
		c.advance(time.Second)
		if r, _ := want(s, "store", false); !r.Claimed {
			t.Fatal("a wake older than turn_started_at is not in flight")
		}
	})
	t.Run("depth reports in flight", func(t *testing.T) {
		s, _ := newTest(t)
		want(s, "store", false)
		ds, _ := s.Depth(ctx, "root", "store")
		if !ds[0].Wake.InFlight || ds[0].Wake.LastWakeAt == nil {
			t.Fatalf("%+v", ds[0].Wake)
		}
	})
}

func TestStopBypassClaimsWhileInFlight(t *testing.T) {
	s, _ := newTest(t)
	want(s, "store", false)
	r, _ := want(s, "store", true)
	if !r.Claimed || r.PrevWakeAt == nil {
		t.Fatalf("bypass: %+v", r)
	}
}

func TestReleaseWakeCAS(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	r1, _ := want(s, "store", false)
	c.advance(time.Second)
	r2, _ := want(s, "store", true)
	if err := s.ReleaseWake(ctx, "root", "store", r1.ClaimedAt, nil); err != nil {
		t.Fatal(err)
	}
	ds, _ := s.Depth(ctx, "root", "store")
	if ds[0].Wake.LastWakeAt == nil || !ds[0].Wake.LastWakeAt.Equal(r2.ClaimedAt) {
		t.Fatalf("stale release clobbered a later claim: %+v", ds[0].Wake)
	}
	s.ReleaseWake(ctx, "root", "store", r2.ClaimedAt, r2.PrevWakeAt)
	ds, _ = s.Depth(ctx, "root", "store")
	if ds[0].Wake.LastWakeAt == nil || !ds[0].Wake.LastWakeAt.Equal(r1.ClaimedAt) {
		t.Fatalf("release did not restore prev: %+v", ds[0].Wake)
	}
	s.ReleaseWake(ctx, "root", "store", r1.ClaimedAt, nil)
	if r, _ := want(s, "store", false); !r.Claimed {
		t.Fatal("after releasing a claim the box is claimable again")
	}
}

func TestRewakeBudget(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	want(s, "store", false)
	for i := 1; i <= 2; i++ {
		c.advance(181 * time.Second)
		ok, _, _, err := s.ClaimRewake(ctx, "root", "store", 2, 0)
		if err != nil || !ok {
			t.Fatalf("rewake %d: %v %v", i, ok, err)
		}
	}
	c.advance(181 * time.Second)
	if ok, _, _, _ := s.ClaimRewake(ctx, "root", "store", 2, 0); ok {
		t.Fatal("ClaimRewake must stop at K")
	}
	ds, _ := s.Depth(ctx, "root", "store")
	if ds[0].Wake.Rewakes != 2 {
		t.Fatalf("rewakes=%d", ds[0].Wake.Rewakes)
	}
	if first, _ := s.MarkWakeExhausted(ctx, "root", "store"); !first {
		t.Fatal("first mark")
	}
	if first, _ := s.MarkWakeExhausted(ctx, "root", "store"); first {
		t.Fatal("second mark must not be first")
	}
	// new mail resets the budget
	want(s, "store", true)
	ds, _ = s.Depth(ctx, "root", "store")
	if ds[0].Wake.Rewakes != 0 || ds[0].Wake.ExhaustedAt != nil {
		t.Fatalf("new mail must reset: %+v", ds[0].Wake)
	}
	// checkin resets it too
	c.advance(181 * time.Second)
	s.ClaimRewake(ctx, "root", "store", 2, 0)
	s.MarkWakeExhausted(ctx, "root", "store")
	s.Checkin(ctx, "root", "store", 0)
	ds, _ = s.Depth(ctx, "root", "store")
	if ds[0].Wake.Rewakes != 0 || ds[0].Wake.ExhaustedAt != nil {
		t.Fatalf("checkin must reset: %+v", ds[0].Wake)
	}
}

func TestClaimRewakeNeedsDepthAndNotInFlight(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	if ok, _, _, _ := s.ClaimRewake(ctx, "root", "store", 2, 0); ok {
		t.Fatal("no mail, no rewake")
	}
	want(s, "store", false)
	if ok, _, _, _ := s.ClaimRewake(ctx, "root", "store", 2, 0); ok {
		t.Fatal("in flight, no rewake")
	}
}

func TestAgentsListingUnchangedByWakeTarget(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	s.Queue(ctx, mail("store", "lead", "x"))
	s.UpsertWakeTarget(ctx, wakeTarget("ghost"))
	s.SetTurnStarted(ctx, "root", "ghost", time.Now())
	s.SetTurnStarted(ctx, "root", "nobody", time.Now())
	ds, err := s.Depth(ctx, "root", "")
	if err != nil || len(ds) != 1 || ds[0].Agent != "store" {
		t.Fatalf("listing=%+v err=%v", ds, err)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM mailbox_state WHERE agent_name IN ('ghost','nobody')`).Scan(&n)
	if n != 0 {
		t.Fatal("wake registry writes must not create mailbox_state rows")
	}
}

func TestWakeTargetRoundTripAndEvict(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	if _, err := s.GetWakeTarget(ctx, "root", "store"); err != mailbox.ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	tg := wakeTarget("store")
	tg.ParentSessionID, tg.SessionID, tg.PermissionMode, tg.Host = "psid", "sid", "default", "hubhost"
	s.UpsertWakeTarget(ctx, tg)
	s.SetTurnStarted(ctx, "root", "store", c.now())
	tg.PID = 777
	s.UpsertWakeTarget(ctx, tg)
	got, err := s.GetWakeTarget(ctx, "root", "store")
	if err != nil || got.PID != 777 || got.PIDStartTime != 99 || got.ParentSessionID != "psid" || got.TurnStartedAt == nil {
		t.Fatalf("%+v %v", got, err)
	}
	s.EvictWakeTarget(ctx, "root", "store", mailbox.ReasonEvicted)
	got, _ = s.GetWakeTarget(ctx, "root", "store")
	if got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonEvicted {
		t.Fatalf("%+v", got)
	}
}

func TestListSweepCandidates(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	s.UpsertWakeTarget(ctx, wakeTarget("store"))
	none := wakeTarget("dead")
	none.Reach = mailbox.ReachNone
	s.UpsertWakeTarget(ctx, none)
	for _, to := range []string{"store", "dead", "unregistered"} {
		s.Queue(ctx, mail(to, "lead", "x"))
	}
	cs, err := s.ListSweepCandidates(ctx)
	if err != nil || len(cs) != 1 || cs[0].AgentName != "store" || cs[0].Depth != 1 {
		t.Fatalf("%+v %v", cs, err)
	}
	want(s, "store", false)
	if cs, _ = s.ListSweepCandidates(ctx); len(cs) != 0 {
		t.Fatalf("in-flight box must not be a candidate: %+v", cs)
	}
	c.advance(181 * time.Second)
	if cs, _ = s.ListSweepCandidates(ctx); len(cs) != 1 {
		t.Fatalf("expired in-flight counts as none: %+v", cs)
	}
}

func TestWakeLogAndPurge(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	id := int64(7)
	s.LogWake(ctx, mailbox.WakeLogRow{SessionRoot: "root", AgentName: "store", At: c.now(), Trigger: mailbox.TriggerQueue,
		Outcome: mailbox.OutcomeSent, Reach: mailbox.ReachSocket, MailID: &id, Depth: 2, Detail: "x"})
	rows, err := s.WakeLog(ctx, "root", "store", nil)
	if err != nil || len(rows) != 1 || rows[0].MailID == nil || *rows[0].MailID != 7 || rows[0].Depth != 2 {
		t.Fatalf("%+v %v", rows, err)
	}
	c.advance(8 * 24 * time.Hour)
	if _, err := s.PurgeAll(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, _ = s.WakeLog(ctx, "root", "store", nil); len(rows) != 0 {
		t.Fatalf("wake_log not purged: %+v", rows)
	}
}

func TestClaimIsAtomicWithInsert(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	s.afterClaim = func() error { return errors.New("commit failed") }
	if _, err := want(s, "store", false); err == nil {
		t.Fatal("expected the injected failure")
	}
	s.afterClaim = nil
	ds, _ := s.Depth(ctx, "root", "store")
	if len(ds) != 1 || ds[0].Depth != 0 {
		t.Fatalf("mail must not persist when the tx fails after the claim: %+v", ds)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM mailbox_state WHERE wake_at IS NOT NULL`).Scan(&n)
	if n != 0 {
		t.Fatal("wake_at must not persist when the tx fails after the claim")
	}
	var m int
	s.db.QueryRow(`SELECT COUNT(*) FROM mail`).Scan(&m)
	if m != 0 {
		t.Fatalf("mail rows=%d", m)
	}
	if r, err := want(s, "store", false); err != nil || !r.Claimed {
		t.Fatalf("box must be claimable after the rollback: %+v %v", r, err)
	}
}

func TestClaimRefusedWhenTurnStartedSinceObserved(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	s.UpsertWakeTarget(ctx, wakeTarget("store"))
	t0 := int64(0) // Plan observed "no turn yet"
	c.advance(time.Second)
	s.SetTurnStarted(ctx, "root", "store", c.now()) // a turn started after Plan's read
	q := func(cl mailbox.WakeClaim) mailbox.QueueResult {
		t.Helper()
		r, err := s.QueueWithWake(ctx, mail("store", "lead", "x"), cl)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := q(mailbox.WakeClaim{Want: true, CheckTurn: true, ObservedTurnUS: t0})
	if r.Claimed || r.InFlight || !r.TurnRaced {
		t.Fatalf("stale observation must be refused as TurnRaced: %+v", r)
	}
	r = q(mailbox.WakeClaim{Want: true, CheckTurn: true, ObservedTurnUS: t0, BypassInFlight: true})
	if !r.Claimed || r.TurnRaced {
		t.Fatalf("STOP bypass must be unchanged: %+v", r)
	}
	s.ReleaseWake(ctx, "root", "store", r.ClaimedAt, r.PrevWakeAt)
	r = q(mailbox.WakeClaim{Want: true, CheckTurn: true, ObservedTurnUS: c.now().UnixMicro()})
	if !r.Claimed {
		t.Fatalf("an up-to-date observation must claim: %+v", r)
	}
	s.ReleaseWake(ctx, "root", "store", r.ClaimedAt, r.PrevWakeAt)
	r = q(mailbox.WakeClaim{Want: true})
	if !r.Claimed {
		t.Fatalf("legacy callers (CheckTurn off) are unaffected: %+v", r)
	}
	s.ReleaseWake(ctx, "root", "store", r.ClaimedAt, r.PrevWakeAt)
	if ok, _, _, _ := s.ClaimRewake(ctx, "root", "store", 2, t0); ok {
		t.Fatal("ClaimRewake must refuse a stale observation")
	}
	if ok, _, _, _ := s.ClaimRewake(ctx, "root", "store", 2, c.now().UnixMicro()); !ok {
		t.Fatal("ClaimRewake with a current observation must claim")
	}
	ds, _ := s.Depth(ctx, "root", "store")
	if ds[0].Wake.Rewakes != 1 {
		t.Fatalf("only the successful claim consumes a rewake: %+v", ds[0].Wake)
	}
}

func TestStoreDefaultInFlightTTLIs30s(t *testing.T) {
	s, c := newTest(t)
	if s.inFlightTTL != 30*time.Second {
		t.Fatalf("default inFlightTTL = %v, want 30s", s.inFlightTTL)
	}
	if r, _ := want(s, "store", false); !r.Claimed {
		t.Fatal("first claim")
	}
	c.advance(29 * time.Second)
	if r, _ := want(s, "store", false); r.Claimed || !r.InFlight {
		t.Fatal("29 s after a wake it is still in flight")
	}
	c.advance(2 * time.Second)
	if r, _ := want(s, "store", false); !r.Claimed {
		t.Fatal("past 30 s a swallowed wake is no longer in flight")
	}
}

// v4 must carry rows of every runtime through unchanged and leave the new
// columns empty: nothing stored says what agent_id or the failure reason were.
// The fixture holds a codex row and a claude_code row in BOTH tables, so a
// migration that rebuilds or filters by runtime loses a row and fails here.
func TestMigrationV4AddsColumnsAndKeepsEveryRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_version (version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:3] {
		for _, stmt := range m.up {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (3)`)
	for _, row := range [][2]string{{"cc", "claude_code"}, {"cx", "codex"}} {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO wake_target (session_root,agent_name,runtime,backend,reach,reason,session_id,updated_at) VALUES ('root',?,?,'pane','unreachable','in_process','S',1)`,
			row[0], row[1]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO wake_log (session_root,agent_name,at,trigger,outcome,reach,depth,detail) VALUES ('root',?,7,'queue','unreachable',?,2,'')`,
			row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	s.db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v)
	if v != 4 {
		t.Fatalf("schema version = %d, want 4", v)
	}
	for name, runtime := range map[string]string{"cc": "claude_code", "cx": "codex"} {
		got, err := s.GetWakeTarget(ctx, "root", name)
		if err != nil || got.Runtime != runtime || got.Reason != "in_process" || got.SessionID != "S" || got.AgentID != "" {
			t.Fatalf("%s: %+v err %v", name, got, err)
		}
		rows, err := s.WakeLog(ctx, "root", name, nil)
		if err != nil || len(rows) != 1 || rows[0].Outcome != "unreachable" || rows[0].Depth != 2 || rows[0].Reason != "" {
			t.Fatalf("%s: log %+v err %v", name, rows, err)
		}
	}

	// the new columns round-trip
	tt := wakeTarget("mod")
	tt.Reach, tt.Backend, tt.PID, tt.PIDStartTime = mailbox.ReachMod, mailbox.BackendInProcess, 0, 0
	tt.SessionID, tt.AgentID = "S9", "amod-0f"
	if err := s.UpsertWakeTarget(ctx, tt); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetWakeTarget(ctx, "root", "mod"); got.AgentID != "amod-0f" || got.SessionID != "S9" || got.Reach != mailbox.ReachMod {
		t.Fatalf("%+v", got)
	}
	tt.AgentID = ""
	s.UpsertWakeTarget(ctx, tt)
	if got, _ := s.GetWakeTarget(ctx, "root", "mod"); got.AgentID != "" {
		t.Fatalf("agent id must be overwritten by a later upsert, got %q", got.AgentID)
	}
	if err := s.LogWake(ctx, mailbox.WakeLogRow{SessionRoot: "root", AgentName: "mod", Trigger: "queue", Outcome: "evicted", Reach: "cc_mod", Reason: "mod_absent", Depth: 1}); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.WakeLog(ctx, "root", "mod", nil)
	if len(rows) != 1 || rows[0].Reason != "mod_absent" {
		t.Fatalf("%+v", rows)
	}
}

// unexpectedDisplacementQuery is the operator's read path for the displacement
// alert, written down here and pinned by the test below. It matches the reason
// on a sent row's detail and at the head of a failed row's detail, and nothing
// else; mod_generation_changed (routine rotation accounting) must not match.
const unexpectedDisplacementQuery = `SELECT id, datetime(at/1000000,'unixepoch') AS at_utc, session_root, agent_name, trigger, outcome, detail
 FROM wake_log WHERE detail LIKE '%unexpected_displacement%' ORDER BY at, id`

func TestUnexpectedDisplacementQueryReturnsOnlyThoseRows(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	for i, r := range []mailbox.WakeLogRow{
		{Outcome: mailbox.OutcomeSent, Detail: "wake_id=a1 unexpected_displacement"},
		{Outcome: mailbox.OutcomeSent, Detail: "wake_id=a2 mod_generation_changed unexpected_displacement"},
		{Outcome: mailbox.OutcomeWriteFailed, Detail: "unexpected_displacement: wake: unexpected displacement of the subscriber"},
		{Outcome: mailbox.OutcomeSent, Detail: "wake_id=b1 mod_generation_changed"},
		{Outcome: mailbox.OutcomeSent, Detail: "wake_id=b2"},
		{Outcome: mailbox.OutcomeWriteFailed, Detail: "ack_stale_handout: wake: ack for a superseded hand-out"},
		{Outcome: mailbox.OutcomeEvicted, Detail: mailbox.ReasonModAbsent},
	} {
		r.SessionRoot, r.AgentName, r.Trigger, r.Depth = "root", "mate", mailbox.TriggerQueue, i
		if err := s.LogWake(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.db.QueryContext(ctx, unexpectedDisplacementQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id int64
		var at, root, agent, trigger, outcome, detail string
		if err := rows.Scan(&id, &at, &root, &agent, &trigger, &outcome, &detail); err != nil {
			t.Fatal(err)
		}
		got = append(got, detail)
	}
	if len(got) != 3 || got[0] != "wake_id=a1 unexpected_displacement" ||
		got[1] != "wake_id=a2 mod_generation_changed unexpected_displacement" || got[2][:23] != "unexpected_displacement" {
		t.Fatalf("query returned %q", got)
	}
}
