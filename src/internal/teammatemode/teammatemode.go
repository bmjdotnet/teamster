// Package teammatemode reports which Claude Code Agent Teams backend a host
// will use, so the installer summary and `teamster status` can say it out
// loud. It never writes the setting: RECOMMENDATION.md §3.1-C rules that
// teamster supports every teammateMode and only reports the effective one.
//
// The resolution mirrors Claude Code 2.1.317–2.1.319 (RECOMMENDATION.md
// §1.1): the setting defaults to in-process; "auto" means a pane backend
// when the lead runs inside tmux or iTerm2 and in-process otherwise; explicit
// tmux/iterm2 always mean panes. Panes give every teammate its own session
// (the separate-session shape, test tier 2); in-process teammates share the
// lead's session (shared-session shape, tier 1). A CLI --teammate-mode flag
// on a future session can still override what is read here, so the result
// is a prediction from the host's configuration, not an observation; the
// per-teammate roster backend column is the observation. For "auto" the
// prediction also depends on the environment of the process asking, not of
// the operator's eventual claude session: under sudo without -E, TMUX and
// TERM_PROGRAM are stripped and the installer reports in-process even when
// the operator runs claude inside tmux.
package teammatemode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Shapes and tiers, as RECOMMENDATION.md names them.
const (
	ShapeShared = "shared-session"
	ShapePane   = "pane"

	TierReference = 1
	TierSmoke     = 2
)

// Resolution is the outcome of reading one host's teammateMode.
type Resolution struct {
	Configured string // the raw settings.json value; "" when unset
	Effective  string // in-process | tmux | iterm2 | pane (auto inside a pane terminal) | the unknown raw value
	Shape      string // ShapeShared or ShapePane; "" when Known is false
	Tier       int    // TierReference or TierSmoke; 0 when Known is false
	Known      bool   // false for a value this teamster does not recognise
}

// Resolve applies Claude Code's selection rules to a configured value. env
// is consulted only for "auto" (TMUX, TERM_PROGRAM, LC_TERMINAL); pass
// os.Getenv for the real environment.
func Resolve(configured string, env func(string) string) Resolution {
	r := Resolution{Configured: configured, Known: true}
	switch configured {
	case "", "in-process":
		r.Effective, r.Shape, r.Tier = "in-process", ShapeShared, TierReference
	case "tmux", "iterm2":
		r.Effective, r.Shape, r.Tier = configured, ShapePane, TierSmoke
	case "auto":
		if insidePaneTerminal(env) {
			r.Effective, r.Shape, r.Tier = "pane", ShapePane, TierSmoke
		} else {
			r.Effective, r.Shape, r.Tier = "in-process", ShapeShared, TierReference
		}
	default:
		r.Effective, r.Known = configured, false
	}
	return r
}

func insidePaneTerminal(env func(string) string) bool {
	if env == nil {
		return false
	}
	return env("TMUX") != "" || env("TERM_PROGRAM") == "iTerm.app" || env("LC_TERMINAL") == "iTerm2"
}

// ReadConfigured returns the teammateMode value from a Claude Code
// settings.json. A missing file or key yields "" (the default) and no error;
// only an unreadable or malformed file is an error, and callers should still
// report the default in that case so the line never goes missing.
func ReadConfigured(settingsPath string) (string, error) {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var settings struct {
		TeammateMode string `json:"teammateMode"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return "", fmt.Errorf("parse %s: %w", settingsPath, err)
	}
	return settings.TeammateMode, nil
}

// Describe renders a Resolution the way the installer summary and `teamster
// status` print it, e.g. "tmux (pane shape; tier 2)".
func Describe(r Resolution) string {
	if !r.Known {
		return fmt.Sprintf("%s (unrecognised value; teammates will be reported as unclassified)", r.Configured)
	}
	switch {
	case r.Configured == "":
		return fmt.Sprintf("in-process (default; %s shape; tier %d)", r.Shape, r.Tier)
	case r.Configured == "auto":
		return fmt.Sprintf("auto → %s (%s shape; tier %d)", r.Effective, r.Shape, r.Tier)
	default:
		return fmt.Sprintf("%s (%s shape; tier %d)", r.Effective, r.Shape, r.Tier)
	}
}

// Short is Describe squeezed into the 16 columns `teamster status` gives a
// status cell: the effective mode, the shape when it is not implied by the
// mode word, and the test tier as T1/T2.
func Short(r Resolution) string {
	if !r.Known {
		return r.Configured + " (unknown)"
	}
	switch r.Configured {
	case "auto":
		if r.Shape == ShapePane {
			return "auto→pane · T2"
		}
		return "auto→in-proc T1"
	case "tmux", "iterm2":
		return fmt.Sprintf("%s · pane T%d", r.Effective, r.Tier)
	default:
		return fmt.Sprintf("in-process · T%d", r.Tier)
	}
}

// SettingsPath is the user-scope Claude Code settings file under home.
func SettingsPath(home string) string {
	return filepath.Join(home, ".claude", "settings.json")
}

// Report reads home's settings.json and returns the resolution plus its
// description. A read error is folded into the description rather than
// returned, so a caller printing a one-line summary always has a line.
func Report(home string, env func(string) string) (Resolution, string) {
	configured, err := ReadConfigured(SettingsPath(home))
	r := Resolve(configured, env)
	desc := Describe(r)
	if err != nil {
		desc += fmt.Sprintf(" — could not read settings: %v", err)
	}
	return r, desc
}
