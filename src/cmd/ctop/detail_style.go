package main

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// Fixed dark roles for the `d` detail pane. ctop is a fixed-dark UI, so these
// are plain colours, not adaptive pairs. lipgloss drops them under the Ascii
// profile / --no-color, so the pane loses no information (every colour is a
// second channel, see detail_view.go).
var (
	roleLabel    = lipgloss.NewStyle().Foreground(lipgloss.Color("#8b949e"))
	roleValue    = lipgloss.NewStyle().Foreground(lipgloss.Color("#c9d1d9"))
	roleValueDim = lipgloss.NewStyle().Foreground(lipgloss.Color("#8b949e"))
	roleNum      = lipgloss.NewStyle().Foreground(lipgloss.Color("#f0f6fc")).Bold(true)
	roleUnit     = lipgloss.NewStyle().Foreground(lipgloss.Color("#6e7681"))
	roleTrack    = lipgloss.NewStyle().Foreground(lipgloss.Color("#30363d"))
	roleRule     = lipgloss.NewStyle().Foreground(lipgloss.Color("#30363d"))
	roleHeading  = lipgloss.NewStyle().Foreground(lipgloss.Color("#58a6ff")).Bold(true)
	roleColhead  = lipgloss.NewStyle().Foreground(lipgloss.Color("#6e7681"))
	roleAccent   = lipgloss.NewStyle().Foreground(lipgloss.Color("#58a6ff"))
	roleEst      = lipgloss.NewStyle().Foreground(lipgloss.Color("#bc8cff"))
	roleEstBold  = lipgloss.NewStyle().Foreground(lipgloss.Color("#bc8cff")).Bold(true)
	roleExact    = lipgloss.NewStyle().Foreground(lipgloss.Color("#3fb950")).Bold(true)
	roleChip     = lipgloss.NewStyle().Foreground(lipgloss.Color("#bc8cff"))
	roleBuffer   = lipgloss.NewStyle().Foreground(lipgloss.Color("#6e7681"))
	roleWarn     = lipgloss.NewStyle().Foreground(lipgloss.Color("#d29922"))
	roleWarnBold = lipgloss.NewStyle().Foreground(lipgloss.Color("#d29922")).Bold(true)
	roleError    = lipgloss.NewStyle().Foreground(lipgloss.Color("#f85149"))
)

// paint renders s in st, leaving "" untouched so empty cells never emit a
// stray escape pair.
func paint(st lipgloss.Style, s string) string {
	if s == "" {
		return ""
	}
	return st.Render(s)
}

// Gradient stops (dark values): green, yellow, red.
var (
	gradG0 = [3]int{0x3f, 0xb9, 0x50}
	gradG1 = [3]int{0xe3, 0xb3, 0x41}
	gradG2 = [3]int{0xf8, 0x51, 0x49}
)

func lerpRGB(a, b [3]int, f float64) [3]int {
	var out [3]int
	for i := range out {
		out[i] = int(math.Round(float64(a[i]) + (float64(b[i])-float64(a[i]))*f))
	}
	return out
}

// grad maps t in [0,1] to green -> yellow (0..0.5) -> red (0.5..1), linear in
// RGB.
func grad(t float64) [3]int {
	t = clamp01(t)
	if t <= 0.5 {
		return lerpRGB(gradG0, gradG1, t/0.5)
	}
	return lerpRGB(gradG1, gradG2, (t-0.5)/0.5)
}

func clamp01(f float64) float64 {
	if f < 0 || math.IsNaN(f) {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

func rgbHex(c [3]int) string { return fmt.Sprintf("#%02x%02x%02x", c[0], c[1], c[2]) }

// ANSI256 and ANSI bands, quantised by us rather than left to termenv's
// nearest-palette guess for an arbitrary interpolated hex.
var (
	grad256Bands  = []string{"71", "149", "178", "172", "203"}
	grad256Limits = []float64{.2, .4, .6, .8, 1}
	grad16Bands   = []string{"2", "3", "1"}
	grad16Limits  = []float64{.4, .75, 1}
)

func band(t float64, limits []float64) int {
	t = clamp01(t)
	for i, l := range limits {
		if t < l {
			return i
		}
	}
	return len(limits) - 1
}

// gradColor is the colour for gradient position t under the given profile.
func gradColor(p termenv.Profile, t float64) lipgloss.Color {
	switch p {
	case termenv.ANSI256:
		return lipgloss.Color(grad256Bands[band(t, grad256Limits)])
	case termenv.ANSI:
		return lipgloss.Color(grad16Bands[band(t, grad16Limits)])
	}
	return lipgloss.Color(rgbHex(grad(t)))
}

// fillU maps context fill (0..1) to a gradient position through anchors tied
// to the thresholds ctop and the collector already use.
func fillU(fill float64) float64 {
	anchors := [][2]float64{{0, 0}, {0.40, 0}, {0.65, 0.5}, {0.75, 0.67}, {0.90, 1}, {1, 1}}
	fill = clamp01(fill)
	for i := 1; i < len(anchors); i++ {
		if fill <= anchors[i][0] {
			a, b := anchors[i-1], anchors[i]
			if b[0] == a[0] {
				return b[1]
			}
			return a[1] + (b[1]-a[1])*(fill-a[0])/(b[0]-a[0])
		}
	}
	return 1
}

func fillColor(p termenv.Profile, fill float64) lipgloss.Color {
	return gradColor(p, fillU(fill))
}

func fg(c lipgloss.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

// cellKey identifies one rendered bar cell: colour, glyph and the renderer's
// profile (so a profile change never serves a stale escape sequence).
type cellKey struct {
	c lipgloss.Color
	g string
	p termenv.Profile
}

var cellCache sync.Map

// paintCell renders glyph g in colour c, memoised: a bar repaints the same few
// hundred (colour, glyph) pairs on every frame.
func paintCell(c lipgloss.Color, g string) string {
	k := cellKey{c, g, lipgloss.ColorProfile()}
	if v, ok := cellCache.Load(k); ok {
		return v.(string)
	}
	out := fg(c).Render(g)
	cellCache.Store(k, out)
	return out
}

// --- numbers ---

// humanTok is the prose-line token format. Exact below 1,000; then a unit
// ladder k, M, G, T, each with one decimal below 100 of that unit and an
// integer up to 999 (a value that would round to 1000 moves up a unit). At or
// above 999.5T the number is out of any sensible range (the clamp for
// hub-supplied numbers is 1e15) and renders as the over-range marker ">999T"
// ("<-999T" for a negative), one consistent form for every number cell.
func humanTok(n int64) string {
	neg := n < 0
	var u uint64
	if neg {
		u = uint64(-(n + 1)) + 1 // total for math.MinInt64
	} else {
		u = uint64(n)
	}
	var s string
	if u < 1000 {
		s = fmt.Sprintf("%d", u)
	} else {
		s = scaleTok(float64(u))
	}
	if neg {
		if s == overRange {
			return "<-999T"
		}
		return "-" + s
	}
	return s
}

const overRange = ">999T"

var tokLadder = []struct {
	div float64
	suf string
}{{1e3, "k"}, {1e6, "M"}, {1e9, "G"}, {1e12, "T"}}

func scaleTok(f float64) string {
	for _, l := range tokLadder {
		v := f / l.div
		switch {
		case v < 99.95:
			return fmt.Sprintf("%.1f%s", v, l.suf)
		case v < 999.5:
			return fmt.Sprintf("%.0f%s", v, l.suf)
		}
	}
	return overRange
}

// maxCount bounds a number taken from hub-supplied JSON before it becomes an
// int64, so conversions and sums cannot overflow.
const maxCount = 1e15

func addSat(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// relAge renders an elapsed duration like relativeTime but against an
// injected clock.
func relAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

const (
	ageWarnAfter  = time.Minute
	ageStaleAfter = 10 * time.Minute
)

// ageText renders "4s ago" (unit), "11m ago" (warn) or "stale 14m" (error).
func ageText(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d >= ageStaleAfter:
		return roleError.Render("stale " + relAge(d))
	case d >= ageWarnAfter:
		return roleWarn.Render(relAge(d) + " ago")
	}
	return roleUnit.Render(relAge(d) + " ago")
}

func parseTS(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// --- bars ---

var leftEighths = []rune("▏▎▍▌▋▊▉")

// eighthCells splits frac of width cells into whole cells and a final partial
// glyph (0 when none), at 1/8 cell precision. Any non-zero value draws at
// least the smallest glyph; only an exact 100% fills the width.
func eighthCells(frac float64, width int) (full int, part rune) {
	if width <= 0 || frac <= 0 || math.IsNaN(frac) {
		return 0, 0
	}
	max := width * 8
	e := int(math.Round(frac * float64(max)))
	if e < 1 {
		e = 1
	}
	if frac < 1 && e >= max {
		e = max - 1
	}
	if e > max {
		e = max
	}
	full, rem := e/8, e%8
	if rem > 0 {
		part = leftEighths[rem-1]
	}
	return full, part
}

// halfCells is eighthCells for child bars: whole `▄` cells plus a `▖` half.
func halfCells(frac float64, width int) (full int, half bool) {
	if width <= 0 || frac <= 0 || math.IsNaN(frac) {
		return 0, false
	}
	max := width * 2
	e := int(math.Round(frac * float64(max)))
	if e < 1 {
		e = 1
	}
	if frac < 1 && e >= max {
		e = max - 1
	}
	if e > max {
		e = max
	}
	return e / 2, e%2 == 1
}

// usedBar draws frac of width cells, each cell painted by its position on the
// gradient, over a track.
func usedBar(p termenv.Profile, frac float64, width int) string {
	full, part := eighthCells(frac, width)
	var b strings.Builder
	n := 0
	for i := 0; i < full; i++ {
		b.WriteString(paintCell(gradColor(p, (float64(i)+0.5)/float64(width)), "█"))
		n++
	}
	if part != 0 {
		b.WriteString(paintCell(gradColor(p, (float64(n)+0.5)/float64(width)), string(part)))
		n++
	}
	if n < width {
		b.WriteString(roleTrack.Render(strings.Repeat("░", width-n)))
	}
	return b.String()
}

// flatBar draws frac of width cells in one colour over a track.
func flatBar(st lipgloss.Style, frac float64, width int) string {
	full, part := eighthCells(frac, width)
	cells := strings.Repeat("█", full)
	n := full
	if part != 0 {
		cells += string(part)
		n++
	}
	out := paint(st, cells)
	if n < width {
		out += roleTrack.Render(strings.Repeat("░", width-n))
	}
	return out
}

// childBar is the half-height `▄` bar in the parent's positional gradient, no
// track, padded with spaces to width.
func childBar(p termenv.Profile, frac float64, width int) string {
	full, half := halfCells(frac, width)
	var b strings.Builder
	n := 0
	for i := 0; i < full; i++ {
		b.WriteString(paintCell(gradColor(p, (float64(i)+0.5)/float64(width)), "▄"))
		n++
	}
	if half {
		b.WriteString(paintCell(gradColor(p, (float64(n)+0.5)/float64(width)), "▖"))
		n++
	}
	if n < width {
		b.WriteString(strings.Repeat(" ", width-n))
	}
	return b.String()
}

// bufferBar draws whole `▒` cells (minimum one for a non-zero value), no
// track, padded with spaces.
func bufferBar(frac float64, width int) string {
	n := int(math.Round(frac * float64(width)))
	if frac > 0 && n < 1 {
		n = 1
	}
	if n > width {
		n = width
	}
	return roleBuffer.Render(strings.Repeat("▒", n)) + strings.Repeat(" ", width-n)
}
