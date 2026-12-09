package render

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// CleanLine makes one hub-supplied text field safe for a single terminal line:
// newlines and tabs become spaces, every other control character (C0, DEL, C1)
// and any invalid UTF-8 is dropped. Invalid bytes go too because a lone 0x90 or
// 0x9b is a C1 control to a terminal even though it is not a valid rune.
func CleanLine(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
}

// SanitizeRecord cleans every string an event record carries, and the keys and
// string values of its usage map. Records come from hookd's JSONL, which holds
// whatever a hook client posted, so anything that prints one must pass it
// through here first (feed, ctop). Idempotent.
func SanitizeRecord(r Record) Record {
	for _, p := range []*string{
		&r.TS, &r.Session, &r.SessionFull, &r.SessionRoot, &r.Tag, &r.Display, &r.Focus,
		&r.BashCmd, &r.WarnMsg, &r.AgentName, &r.AgentID, &r.Event, &r.Tool, &r.Team,
	} {
		*p = CleanLine(*p)
	}
	if r.Usage != nil {
		r.Usage = cleanMap(r.Usage, 0)
	}
	return r
}

// maxCleanDepth bounds the recursion over a hostile, deeply nested usage value;
// anything nested deeper than this is dropped rather than left unclean.
const maxCleanDepth = 8

func cleanMap(m map[string]interface{}, depth int) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if cv, ok := cleanValue(v, depth+1); ok {
			out[CleanLine(k)] = cv
		}
	}
	return out
}

// cleanValue cleans strings inside maps and slices; ok is false for a value
// nested past maxCleanDepth.
func cleanValue(v interface{}, depth int) (interface{}, bool) {
	switch t := v.(type) {
	case string:
		return CleanLine(t), true
	case map[string]interface{}:
		if depth > maxCleanDepth {
			return nil, false
		}
		return cleanMap(t, depth), true
	case []interface{}:
		if depth > maxCleanDepth {
			return nil, false
		}
		out := make([]interface{}, 0, len(t))
		for _, e := range t {
			if ce, ok := cleanValue(e, depth+1); ok {
				out = append(out, ce)
			}
		}
		return out, true
	}
	return v, true
}
