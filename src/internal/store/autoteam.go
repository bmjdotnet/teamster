package store

import (
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
)

var autoTeamName = regexp.MustCompile(`^session-[0-9a-f]{8}$`)

// IsAutoTeamName reports whether name has the shape of the implicit team Claude
// Code assigns to a session ("session-" plus the first 8 hex digits of the
// lead's session id). That name comes from the harness, not from registerPeer,
// and is never a team the operator chose.
func IsAutoTeamName(name string) bool {
	return autoTeamName.MatchString(name)
}

// autoTeamNormalized counts non-blank auto-shaped names NormalizeTeamName has
// coerced to blank in this process. The producer is closed, so the correct value
// is zero: a non-zero value means a client started sending the harness's
// --team-name again. hookd exposes it as a Prometheus counter.
var autoTeamNormalized atomic.Int64

// AutoTeamNormalizedTotal returns the process-wide count of coerced names.
func AutoTeamNormalizedTotal() int64 { return autoTeamNormalized.Load() }

const autoTeamWarnEvery = 10 * time.Minute

var (
	autoTeamWarnMu   sync.Mutex
	autoTeamLastWarn time.Time
)

// NormalizeTeamName returns name, or "" when it has the harness auto shape. Bulk
// writers (UpsertRosterEntry, CreateRosterEntry, UpsertSession) apply it to the
// team_name they are handed: a whole-row write can echo back a value read from a
// legacy row, so failing the write would break an unrelated metadata update,
// while a blank value never overwrites an existing name (COALESCE(NULLIF(...))).
//
// op and sessionID identify the write for the log. A coerced name is a detector,
// not a normal event: the producer is closed, so it counts the occurrence
// (AutoTeamNormalizedTotal) and logs a WARN, throttled to one per
// autoTeamWarnEvery so a returned producer cannot flood the log. The blank path,
// by far the common case, does neither.
func NormalizeTeamName(op, sessionID, name string) string {
	if !IsAutoTeamName(name) {
		return name
	}
	autoTeamNormalized.Add(1)
	autoTeamWarnMu.Lock()
	warn := time.Since(autoTeamLastWarn) >= autoTeamWarnEvery
	if warn {
		autoTeamLastWarn = time.Now()
	}
	autoTeamWarnMu.Unlock()
	if warn {
		slog.Warn("store: coerced a harness auto team name to blank; a client is sending Claude Code's implicit session-<prefix> team as a team name (this should not happen: see teamster_store_auto_team_name_normalized_total)",
			"op", op, "session_id", sessionID, "team_name", name)
	}
	return ""
}

// RejectAutoTeamName returns an ErrPrecondition-wrapped error when name has the
// harness auto shape, else nil. The single-purpose team setters (SetRosterTeamName,
// SetSessionTeam) use it: their only job is to write a team name, so being handed
// an auto one is a caller bug that must be told, not silently absorbed.
func RejectAutoTeamName(op, name string) error {
	if IsAutoTeamName(name) {
		return fmt.Errorf("%s: team name %q is the harness's implicit session-<prefix> namespace, not a registered team: %w",
			op, name, ErrPrecondition)
	}
	return nil
}
