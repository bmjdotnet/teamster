package wake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

// VerifyResult is the outcome of a pre-write liveness/identity check.
// Transient (dial/timeout, app_server_unreachable, thread_list_failed, a /proc
// read error other than ENOENT): release the claim, log write_failed, keep the
// registry row. !OK && !Transient (identity or liveness mismatch): evict.
type VerifyResult struct {
	OK        bool
	Reason    string
	Transient bool
}

// Waker delivers one content-free line through one runtime channel.
type Waker interface {
	Reach() string
	Bind(ctx context.Context, t *mailbox.WakeTarget) error
	Verify(ctx context.Context, t mailbox.WakeTarget) VerifyResult
	Wake(ctx context.Context, t mailbox.WakeTarget, text string) error
}

// DetailWaker is a Waker that can also report a producer-visible note on a
// delivered wake. The note is recorded in the wake_log detail of the sent row.
type DetailWaker interface {
	WakeDetail(ctx context.Context, t mailbox.WakeTarget, text string) (string, error)
}

// Directory is the roster view the engine cannot import.
type Directory interface {
	Pokeable(ctx context.Context, root, name string) (bool, error)
}

// Plan is the pre-write decision for one queue call.
type Plan struct {
	Claim   mailbox.WakeClaim
	Target  *mailbox.WakeTarget
	Outcome string
	Reason  string
}

// QueueOutcome is what the queue handler reports.
type QueueOutcome struct {
	Wake, Reason string
	Poke         bool
	Hint         string
}

// DedupGuard is how long Claude Code remembers a delivered inbox text and drops
// an identical repeat: the window ends somewhere in (28.0, 32.5] s after the
// last DELIVERED identical text (02-claude-code-wake.md, "Lost wake after
// Stop", probes/cc/lw/). 35 s clears the upper bound with margin.
const DedupGuard = 35 * time.Second

type writtenLine struct {
	line string
	at   time.Time
}

func randomID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", uint32(time.Now().UnixNano()))
	}
	return hex.EncodeToString(b[:])
}

// SetIDFunc overrides the wake-id generator (tests).
func (e *Engine) SetIDFunc(f func() string) { e.newID = f }

// refusal remembers an older-process registration that lost to a live newer
// row, so its repeat events skip the /proc and store reads for refuseTTL.
type refusal struct {
	t  mailbox.WakeTarget
	at time.Time
}

const refuseTTL = 30 * time.Second

// Engine decides, claims and delivers wakes.
type Engine struct {
	st       mailbox.MailboxStore
	dir      Directory
	cfg      Config
	wakers   map[string]Waker
	now      func() time.Time
	mu       sync.Mutex
	presence map[string]*presenceEntry
	last     map[string]mailbox.WakeTarget
	refused  map[string]refusal
	lastLine map[string]writtenLine
	newID    func() string
}

// New builds an engine over the store, roster directory and channel wakers.
func New(st mailbox.MailboxStore, dir Directory, cfg Config, wakers ...Waker) *Engine {
	e := &Engine{st: st, dir: dir, cfg: cfg, wakers: map[string]Waker{}, now: time.Now,
		presence: map[string]*presenceEntry{}, last: map[string]mailbox.WakeTarget{}, refused: map[string]refusal{}, lastLine: map[string]writtenLine{}, newID: randomID}
	for _, w := range wakers {
		e.wakers[w.Reach()] = w
	}
	return e
}

// SetClock overrides the clock (tests).
func (e *Engine) SetClock(now func() time.Time) { e.now = now }
