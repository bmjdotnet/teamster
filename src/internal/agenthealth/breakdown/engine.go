// Package breakdown is the shared surgery on stored context breakdown JSON
// (Phase 2 CONTRACT §2/§3b): attaching transcript children to an engine
// breakdown's "messages" category. Used by health-collector and hookd.
//
// The lead's context_breakdown_json is written by hookd from the mod with
// source "engine" and is exact. The collector never replaces it: it only adds
// transcript-estimated children to its "messages" category. Everything else is
// carried as raw JSON so unknown keys and every other category survive intact.
package breakdown

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"time"
)

// MaxBytes is hookd's cap for a stored breakdown (8 KiB); the
// collector honours the same ceiling on what it writes.
const MaxBytes = 8 << 10

const (
	EngineSource       = "engine"
	messagesCategory   = "messages"
	childrenKey        = "children"
	childrenSourceKey  = "children_source"
	childrenMeasuredAt = "children_measured_at"
)

// Child is one messages sub-category.
type Child struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
	Kind   string `json:"kind"`
}

// EngineView is what the collector needs to read from an engine breakdown.
type EngineView struct {
	TotalTokens    int
	MessagesTokens int
	MeasuredAt     time.Time // zero when absent/unparseable
}

// ParseEngine reports ok only for a source:"engine" object that has a
// "messages" category; anything else (empty, transcript, malformed) is not
// something to attach children to.
func ParseEngine(raw string) (EngineView, bool) {
	if raw == "" {
		return EngineView{}, false
	}
	var top struct {
		Source      string `json:"source"`
		MeasuredAt  string `json:"measured_at"`
		TotalTokens int    `json:"total_tokens"`
		Categories  []struct {
			Name   string `json:"name"`
			Tokens int    `json:"tokens"`
		} `json:"categories"`
	}
	if json.Unmarshal([]byte(raw), &top) != nil || top.Source != EngineSource {
		return EngineView{}, false
	}
	for _, c := range top.Categories {
		if c.Name == messagesCategory {
			v := EngineView{TotalTokens: top.TotalTokens, MessagesTokens: c.Tokens}
			if t, err := time.Parse(time.RFC3339, top.MeasuredAt); err == nil {
				v.MeasuredAt = t
			}
			return v, true
		}
	}
	return EngineView{}, false
}

// SetMessageChildren returns raw with children attached to the "messages"
// category (children_source "transcript", children_measured_at measuredAt), or
// with any existing children removed when children is nil. ok is false when raw
// is not an engine breakdown with a messages category, or the result would
// exceed MaxBytes; the caller then keeps raw unchanged.
func SetMessageChildren(raw string, children []Child, measuredAt string) (string, bool) {
	if _, ok := ParseEngine(raw); !ok {
		return raw, false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &top) != nil {
		return raw, false
	}
	var cats []json.RawMessage
	if json.Unmarshal(top["categories"], &cats) != nil {
		return raw, false
	}
	for i, c := range cats {
		var probe struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(c, &probe) != nil || probe.Name != messagesCategory {
			continue
		}
		var msg map[string]json.RawMessage
		if json.Unmarshal(c, &msg) != nil {
			return raw, false
		}
		delete(msg, childrenKey)
		delete(msg, childrenSourceKey)
		delete(msg, childrenMeasuredAt)
		if len(children) > 0 {
			kids, _ := json.Marshal(children)
			msg[childrenKey] = kids
			msg[childrenSourceKey] = json.RawMessage(`"transcript"`)
			at, _ := json.Marshal(measuredAt)
			msg[childrenMeasuredAt] = at
		}
		nc, err := MarshalNoEscape(msg)
		if err != nil {
			return raw, false
		}
		cats[i] = nc
		break
	}
	nc, err := MarshalNoEscape(cats)
	if err != nil {
		return raw, false
	}
	top["categories"] = nc
	out, err := MarshalNoEscape(top)
	if err != nil || len(out) > MaxBytes {
		return raw, false
	}
	return string(out), true
}

// MarshalNoEscape is json.Marshal without HTML escaping, so category names and
// the engine's own strings are not rewritten (&, <, > stay as they were).
func MarshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Source returns a stored breakdown's own "source", "" when absent or invalid.
func Source(raw string) string {
	var probe struct {
		Source string `json:"source"`
	}
	_ = json.Unmarshal([]byte(raw), &probe)
	return probe.Source
}

// ChildrenCarryMaxAge bounds how old stored message children may be when they
// are carried onto a newer engine envelope. The collector refreshes children
// every 15 s tick and the remote scraper posts about every 60 s, so 120 s
// covers one missed scraper post or several missed ticks while a stale
// estimate (a long idle gap, a stopped collector) is not dressed up as current.
const ChildrenCarryMaxAge = 120 * time.Second

// MessageChildren extracts the transcript children stored on an engine
// breakdown's "messages" category, with the time of the estimate they came
// from (children_measured_at, as written). ok is false when raw is not an
// engine breakdown, has no messages row, or its children are absent, not
// children_source "transcript", or have no parseable measured-at.
func MessageChildren(raw string) (kids []Child, measuredAt string, at time.Time, ok bool) {
	if _, isEngine := ParseEngine(raw); !isEngine {
		return nil, "", time.Time{}, false
	}
	var top struct {
		Categories []struct {
			Name           string  `json:"name"`
			Children       []Child `json:"children"`
			ChildrenSource string  `json:"children_source"`
			MeasuredAt     string  `json:"children_measured_at"`
		} `json:"categories"`
	}
	if json.Unmarshal([]byte(raw), &top) != nil {
		return nil, "", time.Time{}, false
	}
	for _, c := range top.Categories {
		if c.Name != messagesCategory {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, c.MeasuredAt)
		if len(c.Children) == 0 || c.ChildrenSource != "transcript" || err != nil {
			return nil, "", time.Time{}, false
		}
		return c.Children, c.MeasuredAt, t, true
	}
	return nil, "", time.Time{}, false
}

// Rescale returns kids scaled to sum exactly to total (largest remainder,
// ties by input order), dropping children that round to zero. nil when total
// is not positive or kids carry no tokens.
func Rescale(kids []Child, total int) []Child {
	sum := 0
	for _, k := range kids {
		if k.Tokens > 0 {
			sum += k.Tokens
		}
	}
	if total <= 0 || sum <= 0 {
		return nil
	}
	out := make([]Child, len(kids))
	type rem struct {
		i int
		f float64
	}
	var rems []rem
	given := 0
	for i, k := range kids {
		out[i] = k
		if k.Tokens <= 0 {
			out[i].Tokens = 0
			continue
		}
		exact := float64(k.Tokens) * float64(total) / float64(sum)
		out[i].Tokens = int(exact)
		given += out[i].Tokens
		rems = append(rems, rem{i, exact - float64(out[i].Tokens)})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].f > rems[b].f })
	for k := 0; given < total && len(rems) > 0; k = (k + 1) % len(rems) {
		out[rems[k].i].Tokens++
		given++
	}
	kept := out[:0]
	for _, c := range out {
		if c.Tokens > 0 {
			kept = append(kept, c)
		}
	}
	return kept
}

// WithWindow returns a breakdown envelope with its "window" set to window and
// its "free" category (kind "free") recomputed as window - total_tokens (>= 0),
// keeping every other key and category as raw JSON, so the envelope stays
// self-consistent when the context window turns out to differ from what its
// producer assumed. A "free" row is added when window > total_tokens and there
// was none. ok is false (raw unchanged) when raw is not a JSON object, window
// is not positive, or the result would exceed MaxBytes.
func WithWindow(raw string, window int) (string, bool) {
	if window <= 0 {
		return raw, false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &top) != nil {
		return raw, false
	}
	var total int
	_ = json.Unmarshal(top["total_tokens"], &total)
	free := window - total
	if free < 0 {
		free = 0
	}
	var cats []json.RawMessage
	if c, ok := top["categories"]; ok && json.Unmarshal(c, &cats) != nil {
		return raw, false
	}
	found := false
	for i, c := range cats {
		var probe struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
		}
		if json.Unmarshal(c, &probe) != nil || probe.Kind != "free" {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(c, &m) != nil {
			return raw, false
		}
		m["tokens"] = json.RawMessage(strconv.Itoa(free))
		nc, err := MarshalNoEscape(m)
		if err != nil {
			return raw, false
		}
		cats[i], found = nc, true
		break
	}
	if !found && free > 0 {
		cats = append(cats, json.RawMessage(`{"name":"free","tokens":`+strconv.Itoa(free)+`,"kind":"free"}`))
	}
	nc, err := MarshalNoEscape(cats)
	if err != nil {
		return raw, false
	}
	top["categories"] = nc
	top["window"] = json.RawMessage(strconv.Itoa(window))
	out, err := MarshalNoEscape(top)
	if err != nil || len(out) > MaxBytes {
		return raw, false
	}
	return string(out), true
}
