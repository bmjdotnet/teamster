// Package sanitize strips terminal control characters from the free-form text
// hookd accepts on /context (model, agent name, breakdown category names and
// strings, statusline_json values). ctop strips them again at render time, but
// feed, the web dashboard and Grafana read the stored values, so they are
// cleaned once, hub-side, here.
package sanitize

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Text removes C0 controls (including ESC and BEL, the carriers of terminal
// escape and OSC sequences), DEL and C1 controls. Printable text, including
// non-ASCII, is untouched.
func Text(s string) string {
	s = strings.ToValidUTF8(s, "")
	if !strings.ContainsFunc(s, isControl) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, s)
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) }

// JSON returns raw with every string value and object key passed through Text.
// raw is returned byte-for-byte when nothing needed cleaning (the common case),
// and unchanged with ok=false when it is not valid JSON. Numbers keep their
// literal text.
func JSON(raw string) (out string, ok bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw, false
	}
	cleaned, changed := walk(v)
	if !changed {
		return raw, true
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cleaned); err != nil {
		return raw, false
	}
	return strings.TrimRight(buf.String(), "\n"), true
}

func walk(v any) (any, bool) {
	switch t := v.(type) {
	case string:
		c := Text(t)
		return c, c != t
	case []any:
		changed := false
		for i, e := range t {
			ne, ch := walk(e)
			t[i] = ne
			changed = changed || ch
		}
		return t, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(t))
		for k, e := range t {
			nk := Text(k)
			ne, ch := walk(e)
			changed = changed || ch || nk != k
			out[nk] = ne
		}
		return out, changed
	}
	return v, false
}

// Clip returns s cut to at most max characters (runes, matching how the VARCHAR
// columns that store these values count; never splitting a rune). max <= 0 means
// no cap.
func Clip(s string, max int) string {
	if max <= 0 || len(s) <= max { // len(s) <= max bytes implies <= max runes
		return s
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}
