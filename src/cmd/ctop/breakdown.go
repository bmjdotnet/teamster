package main

import (
	"encoding/json"

	"github.com/charmbracelet/x/ansi"
)

type breakdownCategory struct {
	Name   string `json:"name"`
	Tokens int64  `json:"tokens"`
	Kind   string `json:"kind,omitempty"`

	// Children is the transcript-estimated sub-split of an exact engine
	// category (the lead's "messages" row). Never summed into any total.
	Children           []breakdownCategory `json:"children,omitempty"`
	ChildrenSource     string              `json:"children_source,omitempty"`
	ChildrenMeasuredAt string              `json:"children_measured_at,omitempty"`
}

const kindDeferred = "deferred"

type contextBreakdown struct {
	Source        string              `json:"source"`
	MeasuredAt    string              `json:"measured_at,omitempty"`
	Window        int64               `json:"window"`
	Method        string              `json:"method,omitempty"`
	AccuracyPct   *float64            `json:"accuracy_pct,omitempty"`
	TotalBasis    string              `json:"total_basis,omitempty"`
	CharsPerToken float64             `json:"chars_per_token,omitempty"`
	CCVersion     string              `json:"cc_version,omitempty"`
	Categories    []breakdownCategory `json:"categories"`
}

// parseContextBreakdown decodes the health API's context_breakdown object.
// Unknown category names are preserved; empty or malformed input yields nil.
func parseContextBreakdown(raw json.RawMessage) *contextBreakdown {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var b contextBreakdown
	if json.Unmarshal(raw, &b) != nil || len(b.Categories) == 0 {
		return nil
	}
	b.Source = stripControl(b.Source)
	b.MeasuredAt = stripControl(b.MeasuredAt)
	b.Method = stripControl(b.Method)
	b.TotalBasis = stripControl(b.TotalBasis)
	b.CCVersion = stripControl(b.CCVersion)
	for i := range b.Categories {
		sanitizeCategory(&b.Categories[i])
	}
	return &b
}

func sanitizeCategory(c *breakdownCategory) {
	c.Name = stripControl(c.Name)
	c.Kind = stripControl(c.Kind)
	c.ChildrenSource = stripControl(c.ChildrenSource)
	c.ChildrenMeasuredAt = stripControl(c.ChildrenMeasuredAt)
	for i := range c.Children {
		sanitizeCategory(&c.Children[i])
	}
}

// ellipsize clips s to n display cells, ending in "…" when it is cut. It
// measures cells, not runes, so wide (CJK, emoji) characters cannot overflow.
func ellipsize(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= n {
		return s
	}
	return ansi.Truncate(s, n, "…")
}
