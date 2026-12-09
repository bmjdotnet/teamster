package wake

import (
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

// Config holds the wake tunables (teamster.yaml mailbox.wake.*).
type Config struct {
	Enabled, CCSocket, Codex bool

	// Mod registers in-process teammates on the subscription channel (ReachMod)
	// and lets the engine wake them through it. Default false: with it off an
	// in-process teammate keeps registering as unreachable/in_process and the
	// channelOn arm refuses any ReachMod row left over from a previous run.
	Mod bool

	InFlightTTL, StaleTurn, SweepInterval, SweepMinIdle, PokeTTL, CodexLive time.Duration

	MaxRewakes, MaxPerHour int
	CodexHome              string
}

// DefaultConfig returns the spec §1.1 defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:       true,
		CCSocket:      true,
		Codex:         true,
		InFlightTTL:   mailbox.DefaultInFlightTTL,
		StaleTurn:     300 * time.Second,
		SweepInterval: 60 * time.Second,
		SweepMinIdle:  15 * time.Second,
		PokeTTL:       600 * time.Second,
		CodexLive:     1800 * time.Second,
		MaxRewakes:    2,
		MaxPerHour:    20,
	}
}
