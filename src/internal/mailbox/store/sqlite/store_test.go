package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTest(t *testing.T) (*Store, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	s, err := New(":memory:", WithClock(c.now), WithPurgeGrace(600))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, c
}

func mail(to, from, body string) *mailbox.Mail {
	return &mailbox.Mail{SessionRoot: "root", ToName: to, FromName: from, Body: body}
}

func TestQueueDepthAndValidation(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	id1, d1, err := s.Queue(ctx, mail("store", "team-lead", "one"))
	if err != nil || d1 != 1 {
		t.Fatalf("queue1: %v depth=%d", err, d1)
	}
	id2, d2, _ := s.Queue(ctx, mail("store", "engine", "two"))
	if d2 != 2 || id2 <= id1 {
		t.Fatalf("queue2 id=%d depth=%d", id2, d2)
	}
	// other mailbox / other assembly are independent
	if _, d, _ := s.Queue(ctx, mail("engine", "team-lead", "x")); d != 1 {
		t.Fatalf("other mailbox depth=%d", d)
	}
	other := mail("store", "team-lead", "x")
	other.SessionRoot = "root2"
	if _, d, _ := s.Queue(ctx, other); d != 1 {
		t.Fatalf("other assembly depth=%d", d)
	}
	for name, m := range map[string]*mailbox.Mail{
		"empty":    mail("store", "a", ""),
		"toolarge": mail("store", "a", strings.Repeat("x", mailbox.MaxBodyBytes+1)),
		"badclass": {SessionRoot: "root", ToName: "store", FromName: "a", Body: "b", Class: "weird"},
		"nofrom":   {SessionRoot: "root", ToName: "store", Body: "b"},
	} {
		if _, _, err := s.Queue(ctx, m); !errors.Is(err, mailbox.ErrValidation) {
			t.Errorf("%s: want ErrValidation, got %v", name, err)
		}
	}
	if _, _, err := s.Queue(ctx, mail("store", "a", strings.Repeat("x", mailbox.MaxBodyBytes))); err != nil {
		t.Errorf("exact-cap body rejected: %v", err)
	}
}

func TestDepthCap50(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	for i := 0; i < mailbox.MaxUndelivered; i++ {
		if _, _, err := s.Queue(ctx, mail("store", "lead", "m")); err != nil {
			t.Fatalf("mail %d: %v", i, err)
		}
	}
	_, _, err := s.Queue(ctx, mail("store", "lead", "m"))
	if !errors.Is(err, mailbox.ErrValidation) || !strings.Contains(err.Error(), "undelivered") {
		t.Fatalf("51st: %v", err)
	}
	// delivering frees the cap
	if _, err := s.Checkin(ctx, "root", "store", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Queue(ctx, mail("store", "lead", "m")); err != nil {
		t.Fatalf("after checkin: %v", err)
	}
}

func TestCheckin(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	empty, err := s.Checkin(ctx, "root", "store", 0)
	if err != nil || len(empty.Stack) != 0 || empty.DepthBefore != 0 || empty.HasStop {
		t.Fatalf("empty checkin: %+v %v", empty, err)
	}
	s.Queue(ctx, mail("store", "lead", "first"))
	c.advance(30 * time.Second)
	stop := mail("store", "lead", "halt")
	stop.Class = mailbox.ClassStop
	s.Queue(ctx, stop)
	c.advance(30 * time.Second)

	r, err := s.Checkin(ctx, "root", "store", 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.DepthBefore != 2 || len(r.Stack) != 2 || !r.HasStop {
		t.Fatalf("checkin: %+v", r)
	}
	if r.Stack[0].Body != "first" || r.Stack[1].Body != "halt" || r.Stack[0].AgeS != 60 || r.Stack[0].From != "lead" {
		t.Fatalf("stack: %+v", r.Stack)
	}
	again, _ := s.Checkin(ctx, "root", "store", 0)
	if len(again.Stack) != 0 || again.DepthBefore != 0 {
		t.Fatalf("second checkin should be empty: %+v", again)
	}
	if _, err := s.Checkin(ctx, "root", "store", 51); !errors.Is(err, mailbox.ErrValidation) {
		t.Fatalf("include_delivered cap: %v", err)
	}
}

func TestCheckinPurgeInteraction(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	s.Queue(ctx, mail("store", "lead", "secret"))
	first, _ := s.Checkin(ctx, "root", "store", 0)
	if first.Stack[0].Body != "secret" {
		t.Fatal("body should be delivered")
	}

	// Within grace: body still retrievable via include_delivered.
	c.advance(5 * time.Minute)
	r, _ := s.Checkin(ctx, "root", "store", 5)
	if len(r.Context) != 1 || r.Context[0].Body != "secret" || r.Context[0].Purged {
		t.Fatalf("context in grace: %+v", r.Context)
	}

	// Past grace: this checkin purges (after reading context), next shows purged.
	c.advance(6 * time.Minute)
	s.Checkin(ctx, "root", "store", 0)
	r, _ = s.Checkin(ctx, "root", "store", 5)
	if len(r.Context) != 1 || r.Context[0].Body != "" || !r.Context[0].Purged || r.Context[0].BodyBytes != len("secret") {
		t.Fatalf("context after grace: %+v", r.Context)
	}
}

func TestMailDeliveredNowIsNotPurgedByOwnCheckin(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	s.Queue(ctx, mail("store", "lead", "old"))
	c.advance(time.Hour) // queued long ago, but delivery is now
	r, _ := s.Checkin(ctx, "root", "store", 0)
	if r.Stack[0].Body != "old" {
		t.Fatal("body lost")
	}
	h, _ := s.History(ctx, "root", "store", nil)
	if h.Mail[0].Purged || h.Mail[0].Body != "old" {
		t.Fatalf("freshly delivered mail purged: %+v", h.Mail[0])
	}
}

func TestPurgeStandalone(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	s.Queue(ctx, mail("store", "lead", "a"))
	s.Queue(ctx, mail("engine", "lead", "undelivered"))
	s.Checkin(ctx, "root", "store", 0)
	n, err := s.Purge(ctx, "root", 600)
	if err != nil || n != 0 {
		t.Fatalf("purge too early: %d %v", n, err)
	}
	c.advance(601 * time.Second)
	n, _ = s.Purge(ctx, "root", 600)
	if n != 1 {
		t.Fatalf("purge want 1, got %d", n)
	}
	if n, _ = s.Purge(ctx, "root", 600); n != 0 {
		t.Fatalf("purge not idempotent: %d", n)
	}
	h, _ := s.History(ctx, "root", "engine", nil)
	if h.Mail[0].Purged || h.Mail[0].Body != "undelivered" {
		t.Fatalf("undelivered mail purged: %+v", h.Mail[0])
	}
	if _, err := s.Purge(ctx, "root", -1); !errors.Is(err, mailbox.ErrValidation) {
		t.Fatalf("negative grace: %v", err)
	}
}

func TestDepthAndInspect(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	s.Queue(ctx, mail("store", "lead", "a"))
	c.advance(10 * time.Second)
	stop := mail("store", "engine", "b")
	stop.Class = mailbox.ClassStop
	s.Queue(ctx, stop)
	s.Queue(ctx, mail("engine", "lead", "c"))
	s.Checkin(ctx, "root", "engine", 0)
	c.advance(20 * time.Second)

	ds, err := s.Depth(ctx, "root", "")
	if err != nil || len(ds) != 2 {
		t.Fatalf("depth all: %+v %v", ds, err)
	}
	var store, engine mailbox.DepthResult
	for _, d := range ds {
		if d.Agent == "store" {
			store = d
		} else {
			engine = d
		}
	}
	if store.Depth != 2 || store.OldestUnreadAgeS != 30 || !store.HasStop || store.LastCheckinAt != nil {
		t.Fatalf("store depth: %+v", store)
	}
	if engine.Depth != 0 || engine.LastCheckinAt == nil || engine.HasStop {
		t.Fatalf("engine depth: %+v", engine)
	}
	one, _ := s.Depth(ctx, "root", "store")
	if len(one) != 1 || one[0].Depth != 2 {
		t.Fatalf("depth one: %+v", one)
	}
	if none, _ := s.Depth(ctx, "root", "ghost"); len(none) != 1 || none[0].Depth != 0 {
		t.Fatalf("unknown agent: %+v", none)
	}

	poke := c.now()
	s.SetLastPokeAt(ctx, "root", "store", poke)
	s.SetLastPokeAt(ctx, "root", "store", poke.Add(time.Second)) // upsert
	is, err := s.Inspect(ctx, "root", "store")
	if err != nil || len(is) != 1 {
		t.Fatalf("inspect: %+v %v", is, err)
	}
	r := is[0]
	if r.Depth != 2 || len(r.BySender) != 2 || r.BySender[0].From != "engine" || r.BySender[1].From != "lead" ||
		r.BySender[0].Undelivered != 1 || r.LastPokeAt == nil || !r.LastPokeAt.Equal(poke.Add(time.Second)) ||
		r.OldestUnreadAt == nil || r.CheckinsLastHour != 0 {
		t.Fatalf("inspect result: %+v", r)
	}
	s.Checkin(ctx, "root", "store", 0)
	is, _ = s.Inspect(ctx, "root", "store")
	if is[0].CheckinsLastHour != 1 {
		t.Fatalf("checkins last hour: %+v", is[0])
	}
	c.advance(2 * time.Hour)
	is, _ = s.Inspect(ctx, "root", "store")
	if is[0].CheckinsLastHour != 0 {
		t.Fatalf("checkin should age out: %+v", is[0])
	}
	if _, err := s.Depth(ctx, "", ""); !errors.Is(err, mailbox.ErrValidation) {
		t.Fatalf("empty root: %v", err)
	}
}

func TestHistory(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	wu := "wu-1"
	m := mail("store", "lead", "alpha")
	m.WuID = &wu
	id1, _, _ := s.Queue(ctx, m)
	c.advance(time.Minute)
	cut := c.now()
	id2, _, _ := s.Queue(ctx, mail("store", "lead", "beta"))
	s.Checkin(ctx, "root", "store", 0)

	h, err := s.History(ctx, "root", "store", nil)
	if err != nil || len(h.Mail) != 2 || len(h.Checkins) != 1 {
		t.Fatalf("history: %+v %v", h, err)
	}
	if h.Mail[0].ID != id1 || h.Mail[0].WuID == nil || *h.Mail[0].WuID != "wu-1" || h.Mail[0].CheckinID == nil {
		t.Fatalf("mail0: %+v", h.Mail[0])
	}
	if got := h.Checkins[0]; got.DepthBefore != 2 || len(got.DeliveredIDs) != 2 || got.OldestAgeS == nil || *got.OldestAgeS != 60 {
		t.Fatalf("checkin rec: %+v", got)
	}
	h, _ = s.History(ctx, "root", "store", &cut)
	if len(h.Mail) != 1 || h.Mail[0].ID != id2 {
		t.Fatalf("since filter: %+v", h.Mail)
	}
	c.advance(time.Hour)
	s.Purge(ctx, "root", 600)
	h, _ = s.History(ctx, "root", "store", nil)
	if !h.Mail[0].Purged || h.Mail[0].Body != "" || h.Mail[0].BodyBytes != 5 || h.Mail[0].From != "lead" {
		t.Fatalf("purged history: %+v", h.Mail[0])
	}
	if _, err := s.History(ctx, "root", "", nil); !errors.Is(err, mailbox.ErrValidation) {
		t.Fatalf("empty agent: %v", err)
	}
}

func TestFileBackedWALAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode=%q err=%v", mode, err)
	}
	s.Queue(context.Background(), mail("store", "lead", "persist"))
	s.Close()

	s2, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	r, _ := s2.Checkin(context.Background(), "root", "store", 0)
	if len(r.Stack) != 1 || r.Stack[0].Body != "persist" {
		t.Fatalf("not persisted: %+v", r)
	}
}

func TestMemoryIsolation(t *testing.T) {
	a, _ := newTest(t)
	b, _ := newTest(t)
	a.Queue(context.Background(), mail("store", "lead", "x"))
	if ds, _ := b.Depth(context.Background(), "root", ""); len(ds) != 0 {
		t.Fatalf("in-memory stores share state: %+v", ds)
	}
}

func TestPurgeAllSpansRootsWithoutCheckinD5(t *testing.T) {
	s, c := newTest(t)
	ctx := context.Background()
	for _, root := range []string{"r1", "r2"} {
		m := mail("store", "lead", "secret")
		m.SessionRoot = root
		s.Queue(ctx, m)
		s.Checkin(ctx, root, "store", 0)
	}
	if n, err := s.PurgeAll(ctx); err != nil || n != 0 {
		t.Fatalf("early PurgeAll: %d %v", n, err)
	}
	c.advance(601 * time.Second)
	if n, err := s.PurgeAll(ctx); err != nil || n != 2 {
		t.Fatalf("PurgeAll want 2, got %d %v", n, err)
	}
	h, _ := s.History(ctx, "r2", "store", nil)
	if !h.Mail[0].Purged || h.Mail[0].Body != "" {
		t.Fatalf("body survived: %+v", h.Mail[0])
	}
}

func TestRunPurgerPurgesOnTimerD5(t *testing.T) {
	s, err := New(":memory:", WithPurgeGrace(0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	s.Queue(ctx, mail("store", "lead", "secret"))
	s.Checkin(ctx, "root", "store", 0)
	done := make(chan struct{})
	go func() { mailbox.RunPurger(ctx, s, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h, _ := s.History(ctx, "root", "store", nil)
		if h != nil && len(h.Mail) == 1 && h.Mail[0].Purged {
			cancel()
			<-done
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("RunPurger never purged")
}
