package wake

import (
	"context"
	"time"
)

type presenceEntry struct {
	processing bool
	lastSeen   time.Time
}

func key(root, name string) string { return root + "|" + name }

// Seen records a hook event for the key. It never marks a turn start or end.
func (e *Engine) Seen(root, name string, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.presence[key(root, name)]
	if p == nil {
		p = &presenceEntry{}
		e.presence[key(root, name)] = p
	}
	if at.After(p.lastSeen) {
		p.lastSeen = at
	}
}

// TurnStarted marks the key as processing and stamps the registry row.
// ORDER MATTERS: presence is set first, the store stamp second. Plan reads the
// target row, then Idle; with this order a plan that observed the stamp is
// always busy, and one that did not has its claim refused by the turn guard.
func (e *Engine) TurnStarted(root, name string, at time.Time) {
	e.mu.Lock()
	p := e.presence[key(root, name)]
	if p == nil {
		p = &presenceEntry{}
		e.presence[key(root, name)] = p
	}
	p.processing = true
	if at.After(p.lastSeen) {
		p.lastSeen = at
	}
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = e.st.SetTurnStarted(ctx, root, name, at)
}

// TurnEnded marks the key idle.
func (e *Engine) TurnEnded(root, name string, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.presence[key(root, name)]
	if p == nil {
		p = &presenceEntry{}
		e.presence[key(root, name)] = p
	}
	p.processing = false
	if at.After(p.lastSeen) {
		p.lastSeen = at
	}
}

// Idle reports whether the recipient may be woken: unknown, not processing,
// or processing but silent for longer than StaleTurn.
func (e *Engine) Idle(root, name string, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.presence[key(root, name)]
	if p == nil || !p.processing {
		return true
	}
	return now.Sub(p.lastSeen) > e.cfg.StaleTurn
}

// lastSeen returns the last hook event time, zero when unknown.
func (e *Engine) lastSeen(root, name string) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.presence[key(root, name)]; p != nil {
		return p.lastSeen
	}
	return time.Time{}
}
