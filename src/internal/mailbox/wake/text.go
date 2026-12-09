// Package wake is the mailbox wake engine: presence tracking, wake planning,
// the re-wake sweep and the content-free wake text.
package wake

import (
	"fmt"
	"regexp"
)

// NameRe is the pattern a stored mailbox name must match to be wakeable.
var NameRe = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// WakeText returns the one-line, content-free wake text. name must be the
// stored normalized name; ok=false when it fails NameRe.
func WakeText(depth int, hasStop bool, name string) (string, bool) {
	if !NameRe.MatchString(name) {
		return "", false
	}
	stop := ""
	if hasStop {
		stop = ", including a STOP request"
	}
	return fmt.Sprintf("mailbox: %d item(s) waiting%s — call mailbox_checkin(agent=%q)", depth, stop, name), true
}

// WakeLine is the text a Waker writes: WakeText plus a unique " [wake <id>]"
// suffix. Claude Code silently drops an inbox message whose text is identical
// to one it delivered within ~30 s (02-claude-code-wake.md, "Lost wake after
// Stop"), so a repeat wake must never be byte-identical. WakeText itself is
// unchanged: the PreToolUse nudge and the Stop-block reason keep the old text.
func WakeLine(depth int, hasStop bool, name, id string) (string, bool) {
	text, ok := WakeText(depth, hasStop, name)
	if !ok {
		return "", false
	}
	return text + " [wake " + id + "]", true
}
