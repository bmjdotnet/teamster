package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/wms"
)

const (
	healthFocusLookupTimeout = 2 * time.Second
	healthGoalCacheTTL       = 10 * time.Second
	healthGoalErrorTTL       = 2 * time.Second // negative cache: a failing store isn't re-queried per request
)

// goalTitleCache memoises a session's resolved outcome title for
// healthGoalCacheTTL, so ctop's poll loop costs one lookup per session per
// TTL rather than one per request. Zero value is ready to use.
type goalTitleCache struct {
	mu sync.Mutex
	m  map[string]goalTitleEntry
}

type goalTitleEntry struct {
	title string
	at    time.Time
	ttl   time.Duration
}

func (c *goalTitleCache) get(sid string, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[sid]
	if !ok || now.Sub(e.at) > e.ttl {
		return "", false
	}
	return e.title, true
}

func (c *goalTitleCache) put(sid, title string, now time.Time) {
	c.putTTL(sid, title, now, healthGoalCacheTTL)
}

// putTTL stores an entry and evicts every expired one, so the map is bounded
// by the sessions seen within one TTL window rather than the process lifetime.
func (c *goalTitleCache) putTTL(sid, title string, now time.Time, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]goalTitleEntry{}
	}
	for k, e := range c.m {
		if now.Sub(e.at) > e.ttl {
			delete(c.m, k)
		}
	}
	c.m[sid] = goalTitleEntry{title: title, at: now, ttl: ttl}
}

// withTeamGoal adds session_goal to every lead row of a health_listAgents
// payload: the TITLE of the session's strategic outcome (and nothing else —
// current_focus is deliberately left untouched, since the Grafana Fleet View
// and ctop's teamless session labels read it as free focus text): the outcome the
// lead's open focus interval points at (FocusEntityInSession prefers
// outcome/goal/project), or, when that entity is a work unit, its parent
// outcome. ctop shows it as the session header's goal column. Resolved once
// per session id per call; any lookup that fails or yields nothing leaves
// the row without the field. Non-lead rows are never
// touched. On any decode failure the payload is returned unchanged.
func (s *Server) withTeamGoal(ctx context.Context, payload []byte) []byte {
	if s.obsStore == nil {
		return payload
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var rows []map[string]interface{}
	if err := dec.Decode(&rows); err != nil || len(rows) == 0 {
		return payload
	}

	titles := map[string]string{}
	looked := map[string]bool{}
	changed := false
	for _, row := range rows {
		name, _ := row["agent_name"].(string)
		rel, _ := row["relationship"].(string)
		if rel != "lead" && name != "" {
			continue
		}
		sid, _ := row["session_id"].(string)
		if sid == "" {
			continue
		}
		if !looked[sid] {
			looked[sid] = true
			now := time.Now()
			t, ok := s.goalCache.get(sid, now)
			if !ok {
				var err error
				if t, err = s.sessionOutcomeTitle(ctx, sid); err != nil {
					slog.Warn("health goal focus lookup", "session", sid, "error", err)
					s.goalCache.putTTL(sid, "", now, healthGoalErrorTTL)
				} else {
					s.goalCache.put(sid, t, now)
				}
			}
			titles[sid] = t
		}
		if t := titles[sid]; t != "" {
			row["session_goal"] = t
			changed = true
		}
	}
	if !changed {
		return payload
	}
	out, err := json.Marshal(rows)
	if err != nil {
		return payload
	}
	return out
}

// sessionOutcomeTitle resolves a session's strategic outcome title, or ""
// when it has no focus or the focus entity has no outcome; a store error
// is returned so the caller doesn't cache it.
func (s *Server) sessionOutcomeTitle(parent context.Context, sessionID string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, healthFocusLookupTimeout)
	defer cancel()
	ref, ok, err := s.obsStore.FocusEntityInSession(ctx, sessionID, time.Now())
	if err != nil || !ok {
		return "", err
	}
	outcomeID := ""
	switch ref.EntityType {
	case wms.EntityOutcome:
		outcomeID = ref.EntityID
	case wms.EntityWorkUnit:
		wu, err := s.obsStore.GetWorkUnit(ctx, ref.EntityID)
		if err != nil || wu == nil {
			return "", nil
		}
		outcomeID = wu.OutcomeID
	default:
		return "", nil
	}
	if outcomeID == "" {
		return "", nil
	}
	o, err := s.obsStore.GetOutcome(ctx, outcomeID)
	if err != nil || o == nil {
		return "", nil
	}
	return o.Title, nil
}
