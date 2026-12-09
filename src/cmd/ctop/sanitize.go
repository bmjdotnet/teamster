package main

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bmjdotnet/teamster/internal/render"
)

// stripControl removes C0/C1 control characters (ESC, BEL, CSI/OSC
// introducers, DEL, ...) from hub-supplied text. Some feeds into the hub,
// such as /context, are unauthenticated, so any string ctop prints that did
// not originate locally may carry terminal escape sequences. Dropping the
// control runes defangs them: the rest of a sequence is left as inert text.
func stripControl(s string) string {
	// Invalid UTF-8 is dropped too: a lone 0x90 / 0x9b byte is a C1 control to
	// a terminal and to the ANSI width parser, though it is not a valid rune.
	if utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
}

// sanitize strips control characters from every string the Agent carries
// (including the identity strings the detail pane shows). Called at the HTTP
// decode boundary so every renderer is covered.
func (a *Agent) sanitize() {
	for _, p := range []*string{
		&a.Host, &a.Username, &a.SessionID, &a.AgentName, &a.Runtime, &a.Model, &a.TeamName,
		&a.Relationship, &a.AgentID, &a.Description, &a.Liveness, &a.PressureLevel,
		&a.CollectorStatus, &a.LastActivityDisplay, &a.LastActivityTag, &a.CurrentFocus,
		&a.ContextSource, &a.SessionGoal,
	} {
		*p = stripControl(*p)
	}
	for _, pp := range []**string{
		&a.RosterID, &a.ParentRef, &a.LastActivityTs, &a.SessionFirstSeen, &a.GaugeUpdatedAt, &a.ContextReportedAt,
	} {
		*pp = cleanStrPtr(*pp)
	}
}

// cleanStrPtr returns a pointer to a control-stripped copy; the original is
// never written through.
func cleanStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	c := stripControl(*p)
	return &c
}

// sanitizedSnapshot returns a deep-enough copy of s with every string cleaned,
// the one gate the detail pane's renderers draw from.
func sanitizedSnapshot(s *Snapshot) *Snapshot {
	if s == nil {
		return nil
	}
	c := *s
	c.Agent.sanitize()
	c.ToolCountsScope = stripControl(c.ToolCountsScope)
	c.FidelityNotes = cleanStrPtr(c.FidelityNotes)
	return &c
}

func sanitizedAgent(a *Agent) *Agent {
	if a == nil {
		return nil
	}
	c := *a
	c.sanitize()
	return &c
}

// cleanLine and sanitizeRecord are the shared internal/render sanitiser, the
// same gate feed uses for records.
func cleanLine(s string) string { return render.CleanLine(s) }

func sanitizeRecord(r render.Record) render.Record { return render.SanitizeRecord(r) }

// stripMailControl cleans an untrusted mail body: ESC, the other C0 controls,
// DEL, C1 and invalid UTF-8 are dropped; newline and tab survive, and a CR is
// dropped so a bare "\r" cannot overwrite a rendered line.
func stripMailControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || r == utf8.RuneError || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, s)
}

// stripMailField cleans a one-line mail field (sender, class, WU): control
// characters plus the format characters (bidi overrides, zero-width) that
// stripControl leaves.
func stripMailField(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(stripMailControl(stripControl(s)), "\n", ""), "\t", "")
}

// sanitize cleans every string of the mail payload at the decode boundary.
func (a *AgentMail) sanitize() {
	a.Agent = stripMailField(a.Agent)
	for i := range a.Mail {
		it := &a.Mail[i]
		it.From = stripMailField(it.From)
		it.At = stripMailField(it.At)
		it.Class = stripMailField(it.Class)
		if it.WuID != nil {
			w := stripMailField(*it.WuID)
			it.WuID = &w
		}
		if it.Body != nil {
			b := stripMailControl(*it.Body)
			it.Body = &b
		}
	}
}
