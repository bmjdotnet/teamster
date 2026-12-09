package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// TestWriteDetailCaptures renders the pane for the reference scenarios and
// writes raw ANSI (.ans) and stripped (.txt) captures to $CTOP_CAPTURE_DIR.
// Skipped when the variable is unset.
func TestWriteDetailCaptures(t *testing.T) {
	dir := os.Getenv("CTOP_CAPTURE_DIR")
	if dir == "" {
		t.Skip("CTOP_CAPTURE_DIR not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(old)

	many := leadSnapshot()
	many.ContextBreakdown = nil
	many.ContextSource = "statusline"
	cases := []struct {
		name          string
		snap          *Snapshot
		width, height int
	}{
		{"lead-engine-children", leadSnapshot(), 120, 44},
		{"transcript-teammate", teammateSnapshot(), 120, 30},
		{"many-tools", many, 100, 40},
		{"narrow-80", leadSnapshot(), 80, 40},
		{"lead-wide-160", leadSnapshot(), 160, 34},
	}
	for _, c := range cases {
		res := renderDetail(inputFor(c.snap), c.width, c.height, fixtureCtx(termenv.TrueColor))
		var ans, txt string
		for _, l := range res.lines {
			ans += l + "\x1b[0m\n"
			txt += stripANSIForTest(l) + "\n"
		}
		if err := os.WriteFile(filepath.Join(dir, c.name+".ans"), []byte(ans), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, c.name+".txt"), []byte(txt), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
