package transcript

import "math"

// priorCharsPerToken are the per-category chars/token priors from the NNLS fit
// on 804 per-step deltas over 13 transcripts (reports/ctx-breakdown-transcript.md).
// Categories the fit did not resolve use the first-request ratio, 2.7.
var priorCharsPerToken = [NumCategories]float64{
	SystemPrompt:    2.7,
	BuiltinTools:    2.7,
	MCPTools:        2.7,
	MemoryReminders: 2.7,
	InjectedSystem:  2.7,
	UserInput:       2.75,
	AssistantText:   2.6,
	Thinking:        7.0,
	ToolCalls:       2.0,
	ToolResults:     2.3,
	ToolAdditions:   2.7,
	Images:          2.7,
	Other:           2.7,
}

const (
	calibForget                = 0.97
	accuracyWindow             = 20
	accuracyMinSamples         = 3
	divergenceMinSamples       = 5
	divergenceMeanAbsPct       = 15.0
	DefaultDivergenceThreshold = 0.15
)

type calState struct {
	num, den float64
	n        int
	errs     []float64
}

// Calibrator fits one per-agent scale factor over the fixed per-category priors
// by weighted least squares on relative error, with exponential forgetting.
type Calibrator struct {
	st     calState
	lastID string
	snap   calState
}

func NewCalibrator() *Calibrator { return &Calibrator{} }

func priorTokens(ch *Chars) float64 {
	t := 0.0
	for i, v := range ch {
		t += float64(v) / priorCharsPerToken[i]
	}
	return t
}

func (s *calState) scale() float64 {
	if s.den <= 0 {
		return 1
	}
	return s.num / s.den
}

func (s calState) clone() calState {
	s.errs = append([]float64(nil), s.errs...)
	return s
}

// Observe folds a trusted sample with exact usage into the fit. Re-observing
// the most recent ID replaces its earlier contribution.
func (c *Calibrator) Observe(s RequestSample) {
	if !s.Trusted || s.Exact <= 0 {
		return
	}
	if s.ID != "" && s.ID == c.lastID {
		c.st = c.snap.clone()
	} else {
		c.snap = c.st.clone()
		c.lastID = s.ID
	}
	p := priorTokens(&s.Chars)
	if p <= 0 {
		return
	}
	exact := float64(s.Exact)
	// Direct token estimates (images, documents) are part of the exact total
	// but not of the chars/token fit: fit only the character-derived share.
	direct := float64(s.Tokens.Total())
	if c.st.n > 0 {
		e := 100 * math.Abs(c.st.scale()*p+direct-exact) / exact
		c.st.errs = append(c.st.errs, e)
		if len(c.st.errs) > accuracyWindow {
			c.st.errs = c.st.errs[len(c.st.errs)-accuracyWindow:]
		}
	}
	if exact-direct <= 0 {
		c.st.n++
		return
	}
	r := p / (exact - direct)
	c.st.num = calibForget*c.st.num + r
	c.st.den = calibForget*c.st.den + r*r
	c.st.n++
}

func (c *Calibrator) Samples() int {
	if c == nil {
		return 0
	}
	return c.st.n
}

func (c *Calibrator) scale() float64 {
	if c == nil {
		return 1
	}
	return c.st.scale()
}

// EstimateTokens converts chars to calibrated (unscaled) tokens per category.
func (c *Calibrator) EstimateTokens(ch Chars) (perCat [NumCategories]float64, total float64) {
	k := c.scale()
	for i, v := range ch {
		perCat[i] = k * float64(v) / priorCharsPerToken[i]
		total += perCat[i]
	}
	return perCat, total
}

// estimateSample is EstimateTokens plus the sample's direct token estimates.
func (c *Calibrator) estimateSample(s *RequestSample) (perCat [NumCategories]float64, total float64) {
	perCat, total = c.EstimateTokens(s.Chars)
	for i, t := range s.Tokens {
		perCat[i] += float64(t)
		total += float64(t)
	}
	return perCat, total
}

// CharsPerToken is the effective ratio for this category mix.
func (c *Calibrator) CharsPerToken(ch Chars) float64 {
	_, t := c.EstimateTokens(ch)
	if t <= 0 {
		return 0
	}
	return float64(ch.Total()) / t
}

// AccuracyPct is the mean |error| (%) of the last one-step-ahead predictions
// against exact usage; ok is false with fewer than 3.
func (c *Calibrator) AccuracyPct() (float64, bool) {
	if c == nil || len(c.st.errs) < accuracyMinSamples {
		return 0, false
	}
	t := 0.0
	for _, e := range c.st.errs {
		t += e
	}
	return t / float64(len(c.st.errs)), true
}

// Diverged reports a format or calibration drift: the recent mean |error|
// exceeds 15% over at least 5 predictions.
func (c *Calibrator) Diverged() bool {
	if c == nil || len(c.st.errs) < divergenceMinSamples {
		return false
	}
	a, _ := c.AccuracyPct()
	return a > divergenceMeanAbsPct
}

// DivergedFrom is the lead's engine cross-check (CONTRACT §3).
func DivergedFrom(estimate, reference int, threshold float64) bool {
	if reference <= 0 {
		return estimate > 0
	}
	return math.Abs(float64(estimate-reference))/float64(reference) > threshold
}
