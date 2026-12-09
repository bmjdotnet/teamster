package transcript

import (
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"
)

type EnvCategory struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
	Kind   string `json:"kind"`
}

// Envelope is the CONTRACT §1 context_breakdown_json for source "transcript".
type Envelope struct {
	Source        string        `json:"source"`
	Method        string        `json:"method"`
	MeasuredAt    string        `json:"measured_at"`
	Window        int           `json:"window"`
	TotalTokens   int           `json:"total_tokens"`
	TotalBasis    string        `json:"total_basis"`
	CharsPerToken float64       `json:"chars_per_token"`
	AccuracyPct   *float64      `json:"accuracy_pct,omitempty"`
	CCVersion     string        `json:"cc_version"`
	Categories    []EnvCategory `json:"categories"`
}

const (
	EnvelopeSource = "transcript"
	EnvelopeMethod = "transcript-v1"
	BasisUsage     = "usage"
	BasisMod       = "mod"
)

var (
	ErrUntrusted = errors.New("transcript: sample not trusted by the format gate")
	ErrDiverged  = errors.New("transcript: calibrated estimate diverges from exact usage")
	ErrNoTotal   = errors.New("transcript: no exact or mod total to anchor to")
)

func round2(x float64) float64 { return math.Round(x*100) / 100 }

// largestRemainder apportions total over weights (Hamilton method; ties go to
// the lower index). All-zero weights yield all zeros.
func largestRemainder(w []float64, total int) []int {
	out := make([]int, len(w))
	sum := 0.0
	for _, v := range w {
		sum += v
	}
	if sum <= 0 || total <= 0 {
		return out
	}
	type rem struct {
		i int
		f float64
	}
	rems := make([]rem, 0, len(w))
	given := 0
	for i, v := range w {
		q := v / sum * float64(total)
		f := math.Floor(q)
		out[i] = int(f)
		given += out[i]
		if v > 0 {
			rems = append(rems, rem{i, q - f})
		}
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].f > rems[b].f })
	for k := 0; given < total && len(rems) > 0; k = (k + 1) % len(rems) {
		out[rems[k].i]++
		given++
	}
	return out
}

func checkSample(s *RequestSample, cal *Calibrator) error {
	if !s.Trusted {
		return ErrUntrusted
	}
	if cal.Diverged() {
		return ErrDiverged
	}
	return nil
}

// Breakdown builds the CONTRACT §1 envelope for s. scaleTo>0 anchors to a
// fresher mod total; otherwise to s.Exact. cal may be nil.
func Breakdown(s RequestSample, cal *Calibrator, window, scaleTo int) (Envelope, error) {
	if err := checkSample(&s, cal); err != nil {
		return Envelope{}, err
	}
	total, basis := s.Exact, BasisUsage
	if scaleTo > 0 {
		total, basis = scaleTo, BasisMod
	}
	if total <= 0 || s.Chars.Total()+s.Tokens.Total() <= 0 {
		return Envelope{}, ErrNoTotal
	}
	per, _ := cal.estimateSample(&s)
	alloc := largestRemainder(per[:], total)
	env := Envelope{
		Source:        EnvelopeSource,
		Method:        EnvelopeMethod,
		MeasuredAt:    s.Timestamp.UTC().Format(time.RFC3339Nano),
		Window:        window,
		TotalTokens:   total,
		TotalBasis:    basis,
		CharsPerToken: round2(cal.CharsPerToken(s.Chars)),
		CCVersion:     s.Version,
		Categories:    make([]EnvCategory, 0, NumCategories+1),
	}
	if a, ok := cal.AccuracyPct(); ok {
		a = round2(a)
		env.AccuracyPct = &a
	}
	for i, n := range alloc {
		if n > 0 {
			env.Categories = append(env.Categories, EnvCategory{Name: Category(i).String(), Tokens: n, Kind: "used"})
		}
	}
	if window > 0 {
		env.Categories = append(env.Categories, EnvCategory{Name: "free", Tokens: max(window-total, 0), Kind: "free"})
	}
	return env, nil
}

// MessagesSplit returns the CONTRACT §2 children of the engine "messages" row:
// message-level categories scaled to sum exactly to engineMessagesTokens.
func MessagesSplit(s RequestSample, cal *Calibrator, engineMessagesTokens int) ([]EnvCategory, error) {
	if err := checkSample(&s, cal); err != nil {
		return nil, err
	}
	if engineMessagesTokens <= 0 || s.Chars.MessageTotal()+s.Tokens.MessageTotal() <= 0 {
		return nil, nil
	}
	per, _ := cal.estimateSample(&s)
	for i := range per {
		if !Category(i).IsMessage() {
			per[i] = 0
		}
	}
	alloc := largestRemainder(per[:], engineMessagesTokens)
	var out []EnvCategory
	for i, n := range alloc {
		if n > 0 {
			out = append(out, EnvCategory{Name: Category(i).String(), Tokens: n, Kind: "used"})
		}
	}
	return out, nil
}

var ErrNotTranscriptEnvelope = errors.New("transcript: not a transcript breakdown envelope")

// ParseEnvelope decodes a posted context_breakdown_json and accepts it only
// when source is "transcript" and no category carries negative tokens.
func ParseEnvelope(b []byte) (Envelope, error) {
	var env Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return Envelope{}, err
	}
	if env.Source != EnvelopeSource {
		return Envelope{}, ErrNotTranscriptEnvelope
	}
	for _, c := range env.Categories {
		if c.Tokens < 0 {
			return Envelope{}, ErrNotTranscriptEnvelope
		}
	}
	return env, nil
}

// MessagesSplitFromEnvelope rescales an envelope's message-level "used"
// categories (Category.IsMessage names) to sum exactly to
// engineMessagesTokens, with the same largest-remainder rule as
// MessagesSplit. Unknown names, "free" and non-message categories are
// ignored; a name repeated in the envelope is summed. Returns nil when the
// target is <= 0 or the envelope has no message tokens.
func MessagesSplitFromEnvelope(env Envelope, engineMessagesTokens int) []EnvCategory {
	if engineMessagesTokens <= 0 {
		return nil
	}
	var w [NumCategories]float64
	any := false
	for _, c := range env.Categories {
		k, ok := CategoryByName(c.Name)
		if !ok || !k.IsMessage() || c.Kind != "used" || c.Tokens <= 0 {
			continue
		}
		w[k] += float64(c.Tokens)
		any = true
	}
	if !any {
		return nil
	}
	alloc := largestRemainder(w[:], engineMessagesTokens)
	var out []EnvCategory
	for i, n := range alloc {
		if n > 0 {
			out = append(out, EnvCategory{Name: Category(i).String(), Tokens: n, Kind: "used"})
		}
	}
	return out
}
