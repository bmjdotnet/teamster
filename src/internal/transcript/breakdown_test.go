package transcript

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCanonMatchesPython(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "breakdown", "canon.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Input   string `json:"input"`
		Canon   string `json:"canon"`
		DumpLen int    `json:"dump_len"`
		L       int    `json:"L"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		v, err := parseJSON([]byte(c.Input))
		if err != nil {
			t.Fatalf("parse %s: %v", c.Input, err)
		}
		if got := string(appendCanon(nil, &v)); got != c.Canon {
			t.Errorf("canon\n got %s\nwant %s", got, c.Canon)
		}
		if got := canonLen(&v); got != c.DumpLen {
			t.Errorf("canonLen(%s) = %d, want %d", c.Input, got, c.DumpLen)
		}
		if got := pyL(&v); got != c.L {
			t.Errorf("pyL(%s) = %d, want %d", c.Input, got, c.L)
		}
	}
}

func TestPyFloatRepr(t *testing.T) {
	for in, want := range map[float64]string{
		1: "1.0", 1e16: "1e+16", 1e15: "1000000000000000.0", 1e-5: "1e-05", 1e-4: "0.0001",
		0.1: "0.1", -2.5: "-2.5", 123.456: "123.456", 1.5e300: "1.5e+300", 5e-324: "5e-324",
		math.Inf(1): "Infinity",
	} {
		if got := pyFloatRepr(in); got != want {
			t.Errorf("pyFloatRepr(%v) = %q, want %q", in, got, want)
		}
	}
}

// synthetic transcript helpers

func hashOf(msg string) string {
	v, err := parseJSON([]byte(msg))
	if err != nil {
		panic(err)
	}
	s := sha256.Sum256(appendCanon(nil, &v))
	return hex.EncodeToString(s[:])
}

func shapeLine(hash string) string {
	return `{"type":"api-request-shape","shapeHash":"` + hash + `","shape":{"system":[{"type":"text","text":"You are a test."}],"tools":[{"name":"Read","description":"read a file"},{"name":"mcp__wms__x","description":"wms"}]}}`
}

func requestLine(id, base string, keep int, version string, tail ...string) string {
	q := map[string]any{"type": "api-request", "id": id, "keep": keep, "tail": tail, "shapeHash": "s1",
		"version": version, "timestamp": "2026-11-22T10:00:00.000Z", "querySource": "agent:custom",
		"params": map[string]any{"model": "claude-test"}}
	if base != "" {
		q["base"] = base
	}
	b, _ := json.Marshal(q)
	return string(b)
}

func usageLine(id string, total int) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"id":%q,"role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":%d,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`, id, total)
}

func feedAll(r *Reconstructor, lines ...string) []RequestSample {
	var out []RequestSample
	for _, l := range lines {
		if s, ok := r.Feed([]byte(l)); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestReconstructorSynthetic(t *testing.T) {
	user := `{"type":"user","message":{"role":"user","content":"hello world"}}`
	userMsg := `{"role":"user","content":"hello world"}`
	reminder := `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"\n<system-reminder>memo</system-reminder>"}]}}`
	reminderMsg := `{"role":"user","content":[{"type":"text","text":"\n<system-reminder>memo</system-reminder>"}]}`
	a1 := `{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abcd"}]}}`
	a2 := `{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"p":1.0}}],"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":0}}}`
	merged := `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abcd"},{"type":"tool_use","id":"t1","name":"Read","input":{"p":1.0}}]}`
	tr1 := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"r1"}]}}`
	tr2 := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"r22"}]}}`
	trMerged := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"r1"},{"type":"tool_result","tool_use_id":"t2","content":"r22"}]}`
	sys := `{"role":"system","content":[{"type":"text","text":"# Environment"}]}`
	blob := `{"type":"api-request-blob","hash":"` + hashOf(sys) + `","message":` + sys + `}`

	r := NewReconstructor()
	got := feedAll(r,
		shapeLine("s1"), user, reminder,
		requestLine("q1", "", 0, "2.1.330", hashOf(userMsg), hashOf(reminderMsg)),
		a1, a2,
		tr1, tr2, blob,
		requestLine("q2", "q1", 2, "2.1.330", hashOf(merged), hashOf(trMerged), hashOf(sys)),
		usageLine("m2", 500),
	)
	if len(got) != 2 {
		t.Fatalf("samples = %d, want 2: %+v", len(got), got)
	}
	q2 := got[1]
	if q2.ID != "q2" || q2.Exact != 500 || q2.Messages != 5 || q2.MissingBlobs != 0 || !q2.Trusted {
		t.Fatalf("q2 = %+v", q2)
	}
	want := map[Category]int{
		UserInput:       len("hello world"),
		MemoryReminders: len("\n<system-reminder>memo</system-reminder>"),
		Thinking:        4,
		ToolCalls:       len(`{"p":1.0}`) + len("Read") + 40,
		ToolResults:     len("r1") + len("r22"),
		InjectedSystem:  len("# Environment"),
		SystemPrompt:    len(`[{"type":"text","text":"You are a test."}]`),
		MCPTools:        len(`{"name":"mcp__wms__x","description":"wms"}`),
		BuiltinTools: len(`[{"name":"Read","description":"read a file"},{"name":"mcp__wms__x","description":"wms"}]`) -
			len(`{"name":"mcp__wms__x","description":"wms"}`),
	}
	for c := Category(0); c < NumCategories; c++ {
		if q2.Chars[c] != want[c] {
			t.Errorf("%s = %d, want %d", c, q2.Chars[c], want[c])
		}
	}
	if q1 := got[0]; q1.Exact != 100 || q1.Messages != 2 || !q1.FreshChain {
		t.Errorf("q1 = %+v", q1)
	}
}

func TestGate(t *testing.T) {
	u := `{"type":"user","message":{"role":"user","content":"hi"}}`
	h := hashOf(`{"role":"user","content":"hi"}`)

	r := NewReconstructor()
	s := feedAll(r, shapeLine("s1"), u, requestLine("q1", "", 0, "2.2.1", h), usageLine("m", 10))
	if len(s) != 1 || s[0].Trusted || !strings.Contains(s[0].Untrusted, "unsupported version") || r.Status().OK {
		t.Fatalf("unsupported version not gated: %+v %+v", s, r.Status())
	}
	if _, err := Breakdown(s[0], nil, 1000, 0); err != ErrUntrusted {
		t.Fatalf("Breakdown on untrusted = %v", err)
	}

	r = NewReconstructor()
	s = feedAll(r, shapeLine("s1"), u, requestLine("q2", "nope", 3, "2.1.330", h), usageLine("m", 10))
	if len(s) != 1 || s[0].Trusted || s[0].Untrusted != "api-request base not found" {
		t.Fatalf("broken chain not gated: %+v", s)
	}

	r = NewReconstructor()
	s = feedAll(r, shapeLine("s1"), requestLine("q3", "", 0, "2.1.330", h, strings.Repeat("ab", 32)), usageLine("m", 10))
	if len(s) != 1 || s[0].Trusted || s[0].MissingBlobs != 2 {
		t.Fatalf("missing blobs not gated: %+v", s)
	}

	r = NewReconstructor()
	feedAll(r, `{"type":"api-request","id":"x","tail":"notalist","shapeHash":"s1","version":"2.1.330"}`)
	if st := r.Status(); st.OK || st.Rejected != 1 || st.Reason != "malformed api-request" {
		t.Fatalf("malformed request: %+v", st)
	}
	// A later valid fresh chain clears the gate.
	feedAll(r, shapeLine("s1"), u, requestLine("q4", "", 0, "2.1.330", h))
	if st := r.Status(); !st.OK {
		t.Fatalf("gate did not recover on a fresh valid chain: %+v", st)
	}

	for v, ok := range map[string]bool{"2.1.300": true, "2.1.330": true, "2.1.999-beta": true, "2.1.299": false, "2.2.0": false, "3.0.0": false, "": false} {
		if versionSupported(v) != ok {
			t.Errorf("versionSupported(%q) != %v", v, ok)
		}
	}
}

func TestFeedReaderCursor(t *testing.T) {
	u := `{"type":"user","message":{"role":"user","content":"hi"}}`
	h := hashOf(`{"role":"user","content":"hi"}`)
	full := strings.Join([]string{shapeLine("s1"), u, requestLine("q1", "", 0, "2.1.330", h), usageLine("m", 42)}, "\n") + "\n"
	cut := len(full) - 20
	r := NewReconstructor()
	n, _, ok, err := r.FeedReader(strings.NewReader(full[:cut]))
	if err != nil || ok {
		t.Fatalf("partial: n=%d ok=%v err=%v", n, ok, err)
	}
	if full[n-1] != '\n' {
		t.Fatalf("cursor %d not at a line boundary", n)
	}
	n2, s, ok, err := r.FeedReader(strings.NewReader(full[n:]))
	if err != nil || !ok || s.Exact != 42 || n+n2 != int64(len(full)) {
		t.Fatalf("resume: n2=%d ok=%v s=%+v err=%v", n2, ok, s, err)
	}
}

func TestLargestRemainderSumsExactly(t *testing.T) {
	for _, total := range []int{1, 7, 999, 123457} {
		got := largestRemainder([]float64{1, 1, 1, 0, 2.5, 0.001}, total)
		sum := 0
		for _, v := range got {
			sum += v
		}
		if sum != total || got[3] != 0 {
			t.Errorf("total %d: %v", total, got)
		}
	}
}

func fixtureSamples(t *testing.T, name string) []RequestSample {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "breakdown", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var out []RequestSample
	if _, err := NewReconstructor().FeedReaderFunc(gz, func(s RequestSample) { out = append(out, s) }); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestFixtureAccuracy asserts the report's accuracy bounds on the sanitised
// fixtures (counts are the real ones): priors alone within ±12% of exact usage
// for every request, the online-calibrated prediction within the report's
// per-request bounds, and envelopes/splits summing exactly.
func TestFixtureAccuracy(t *testing.T) {
	for name, maxCal := range map[string]float64{"lead.jsonl.gz": 3, "subagent.jsonl.gz": 8, "compacted.jsonl.gz": 8, "image.jsonl.gz": 8} {
		samples := fixtureSamples(t, name)
		cal := NewCalibrator()
		for i, s := range samples {
			if !s.Trusted {
				t.Fatalf("%s #%d untrusted: %s", name, i, s.Untrusted)
			}
			_, prior := (*Calibrator)(nil).estimateSample(&s)
			if e := 100 * (prior - float64(s.Exact)) / float64(s.Exact); math.Abs(e) > 12 {
				t.Errorf("%s #%d priors-only error %+.1f%%", name, i, e)
			}
			if cal.Samples() > 0 {
				_, est := cal.estimateSample(&s)
				if e := 100 * (est - float64(s.Exact)) / float64(s.Exact); math.Abs(e) > maxCal {
					t.Errorf("%s #%d calibrated error %+.1f%% > %.0f%%", name, i, e, maxCal)
				}
			}
			cal.Observe(s)
			env, err := Breakdown(s, cal, 1_000_000, 0)
			if err != nil {
				t.Fatal(err)
			}
			used := 0
			for _, c := range env.Categories {
				if c.Kind == "used" {
					used += c.Tokens
				}
			}
			if used != s.Exact || env.TotalTokens != s.Exact {
				t.Errorf("%s #%d used %d != exact %d", name, i, used, s.Exact)
			}
			if b, _ := json.Marshal(env); len(b) > 1536 {
				t.Errorf("%s envelope %d bytes > 1.5 KiB", name, len(b))
			}
			split, err := MessagesSplit(s, cal, 9573)
			if err != nil {
				t.Fatal(err)
			}
			sum := 0
			for _, c := range split {
				sum += c.Tokens
				if k, _ := CategoryByName(c.Name); !k.IsMessage() {
					t.Errorf("non-message child %s", c.Name)
				}
			}
			if s.Chars.MessageTotal() > 0 && sum != 9573 {
				t.Errorf("%s split sums to %d", name, sum)
			}
		}
		if a, ok := cal.AccuracyPct(); !ok || a > maxCal || cal.Diverged() {
			t.Errorf("%s accuracy %.2f ok=%v diverged=%v", name, a, ok, cal.Diverged())
		}
	}
}

func TestBreakdownModBasisAndFree(t *testing.T) {
	s := RequestSample{ID: "x", Trusted: true, Exact: 1000, Version: "2.1.330"}
	s.Chars[SystemPrompt] = 2700
	s.Chars[ToolResults] = 230
	env, err := Breakdown(s, nil, 5000, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if env.TotalBasis != BasisMod || env.TotalTokens != 1200 || env.AccuracyPct != nil {
		t.Fatalf("%+v", env)
	}
	last := env.Categories[len(env.Categories)-1]
	if last.Name != "free" || last.Tokens != 3800 || last.Kind != "free" {
		t.Fatalf("free = %+v", last)
	}
	if _, err := Breakdown(RequestSample{Trusted: true}, nil, 10, 0); err != ErrNoTotal {
		t.Fatalf("no total: %v", err)
	}
}

func TestCalibratorReobserveReplaces(t *testing.T) {
	mk := func(id string, exact int) RequestSample {
		s := RequestSample{ID: id, Trusted: true, Exact: exact}
		s.Chars[UserInput] = 2750
		return s
	}
	a, b := NewCalibrator(), NewCalibrator()
	a.Observe(mk("1", 1000))
	a.Observe(mk("2", 900))
	a.Observe(mk("2", 1100))
	b.Observe(mk("1", 1000))
	b.Observe(mk("2", 1100))
	if a.Samples() != b.Samples() || a.scale() != b.scale() {
		t.Fatalf("re-observe did not replace: %d/%v vs %d/%v", a.Samples(), a.scale(), b.Samples(), b.scale())
	}
	d := NewCalibrator()
	for i := 0; i < 8; i++ {
		ex := 1000
		if i%2 == 1 {
			ex = 2000
		}
		d.Observe(mk(fmt.Sprint(i), ex))
	}
	if !d.Diverged() {
		t.Fatal("alternating 2x error should diverge")
	}
	if !DivergedFrom(1200, 1000, DefaultDivergenceThreshold) || DivergedFrom(1100, 1000, DefaultDivergenceThreshold) {
		t.Fatal("DivergedFrom threshold")
	}
}

func BenchmarkReconstructLargest(b *testing.B) {
	p := os.Getenv("TEAMSTER_TRANSCRIPT_BENCH_FILE")
	if p == "" {
		b.Skip("TEAMSTER_TRANSCRIPT_BENCH_FILE not set")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r := NewReconstructor()
		n := 0
		if _, err := r.FeedReaderFunc(bytes.NewReader(data), func(RequestSample) { n++ }); err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(n), "samples")
		b.ReportMetric(float64(len(r.msgChars)), "messages")
	}
}

func TestMessagesSplitFromEnvelope(t *testing.T) {
	env := Envelope{Source: "transcript", Categories: []EnvCategory{
		{Name: "system_prompt", Tokens: 5000, Kind: "used"},
		{Name: "tool_results", Tokens: 3000, Kind: "used"},
		{Name: "thinking", Tokens: 1000, Kind: "used"},
		{Name: "assistant_text", Tokens: 1, Kind: "used"},
		{Name: "mystery", Tokens: 9999, Kind: "used"},
		{Name: "free", Tokens: 50000, Kind: "free"},
	}}
	for _, target := range []int{1, 3, 9573, 100000} {
		got := MessagesSplitFromEnvelope(env, target)
		sum := 0
		for _, c := range got {
			sum += c.Tokens
			if k, ok := CategoryByName(c.Name); !ok || !k.IsMessage() {
				t.Errorf("unexpected child %q", c.Name)
			}
		}
		if sum != target {
			t.Errorf("target %d: sum %d %v", target, sum, got)
		}
	}
	got := MessagesSplitFromEnvelope(env, 4001)
	if len(got) != 3 || got[0].Name != "assistant_text" || got[0].Tokens != 1 || got[1].Name != "thinking" || got[1].Tokens != 1000 || got[2].Name != "tool_results" || got[2].Tokens != 3000 {
		t.Errorf("proportions/order: %v", got)
	}
	if MessagesSplitFromEnvelope(env, 0) != nil || MessagesSplitFromEnvelope(env, -5) != nil {
		t.Error("non-positive target must give nil")
	}
	noMsg := Envelope{Source: "transcript", Categories: []EnvCategory{{Name: "system_prompt", Tokens: 10, Kind: "used"}}}
	if MessagesSplitFromEnvelope(noMsg, 100) != nil || MessagesSplitFromEnvelope(Envelope{}, 100) != nil {
		t.Error("no message tokens must give nil")
	}
}

func TestParseEnvelope(t *testing.T) {
	s := RequestSample{ID: "x", Trusted: true, Exact: 1000, Version: "2.1.330"}
	s.Chars[SystemPrompt] = 2700
	s.Chars[ToolResults] = 230
	env, _ := Breakdown(s, nil, 200000, 0)
	b, _ := json.Marshal(env)
	got, err := ParseEnvelope(b)
	if err != nil {
		t.Fatal(err)
	}
	if gb, _ := json.Marshal(got); string(gb) != string(b) {
		t.Errorf("round trip\n got %s\nwant %s", gb, b)
	}
	for _, bad := range []string{`{"source":"engine","categories":[]}`, `{"source":"transcript","categories":[{"name":"x","tokens":-1,"kind":"used"}]}`, `not json`} {
		if _, err := ParseEnvelope([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	split := MessagesSplitFromEnvelope(got, 9573)
	if len(split) != 1 || split[0].Name != "tool_results" || split[0].Tokens != 9573 {
		t.Errorf("split from parsed envelope: %v", split)
	}
}

func TestImageTokensMatchDocsTable(t *testing.T) {
	// https://platform.claude.com/docs/en/build-with-claude/vision, "Resolution and token cost".
	for _, c := range []struct{ w, h, std, high int }{
		{200, 200, 64, 64}, {1000, 1000, 1296, 1296}, {1092, 1092, 1521, 1521},
		{1920, 1080, 1560, 2691}, {2000, 1500, 1564, 3888}, {3840, 2160, 1560, 4784},
	} {
		if got := ImageTokens(c.w, c.h, false); got != c.std {
			t.Errorf("standard %dx%d = %d, want %d", c.w, c.h, got, c.std)
		}
		if got := ImageTokens(c.w, c.h, true); got != c.high {
			t.Errorf("high-res %dx%d = %d, want %d", c.w, c.h, got, c.high)
		}
	}
	for _, c := range []struct{ w, h, me, mt, rw, rh int }{
		{1075, 1520, 1568, 1568, 924, 1307}, {1920, 1080, 1568, 1568, 1456, 819},
		// The docs' table prints 1269x952; their own reference implementation
		// (which this ports) gives 1270x952. Same token cost either way (1,564).
		{2000, 1500, 1568, 1568, 1270, 952}, {3840, 2160, 2576, 4784, 2576, 1449},
	} {
		if rw, rh := resizedSize(c.w, c.h, c.me, c.mt); rw != c.rw || rh != c.rh {
			t.Errorf("resizedSize(%d,%d) = %dx%d, want %dx%d", c.w, c.h, rw, rh, c.rw, c.rh)
		}
	}
}

func TestImageDims(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x00\x06\x67\x00\x00\x03\xc2\x08\x02\x00\x00\x00")
	gif := []byte("GIF89a\x40\x01\xf0\x00\x00")
	jpeg := []byte("\xff\xd8\xff\xe0\x00\x04JF\xff\xe1\x00\x06Exif\xff\xc2\x00\x11\x08\x05\xe2\x07\xd0\x03")
	vp8x := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00"), 0x1f, 0x03, 0x00, 0xdf, 0x01, 0x00)
	vp8l := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00\x2f"), 0x3f, 0xc0, 0x77, 0x00, 0, 0, 0, 0, 0)
	vp8 := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 \x00\x00\x00\x00\x00\x00\x00\x9d\x01\x2a"), 0x80, 0x02, 0xe0, 0x01)
	for name, c := range map[string]struct {
		b    []byte
		w, h int
	}{"png": {png, 1639, 962}, "gif": {gif, 320, 240}, "jpeg": {jpeg, 2000, 1506},
		"webp-vp8x": {vp8x, 800, 480}, "webp-vp8l": {vp8l, 64, 480}, "webp-vp8": {vp8, 640, 480}} {
		w, h, ok := imageDims(c.b)
		if !ok || w != c.w || h != c.h {
			t.Errorf("%s: %d x %d ok=%v, want %d x %d", name, w, h, ok, c.w, c.h)
		}
	}
	for name, b := range map[string][]byte{"truncated jpeg": jpeg[:12], "garbage": []byte("hello world, not an image"), "empty": nil} {
		if _, _, ok := imageDims(b); ok {
			t.Errorf("%s decoded", name)
		}
	}
}

func TestHighResModel(t *testing.T) {
	for m, want := range map[string]bool{
		"claude-opus-5": true, "claude-fable-5-2": true, "claude-haiku-5-5": true, "claude-opus-4-7": true,
		"claude-opus-4-8[1m]": true, "claude-opus-5-5": true,
		"claude-sonnet-4-6": false, "claude-haiku-4-5-20251001": false, "claude-3-5-sonnet-20241022": false,
		"claude-opus-4-1": false,
		// Bedrock / Vertex / cross-region ids
		"anthropic.claude-opus-4-1-20250805-v1:0":      false,
		"us.anthropic.claude-3-5-sonnet-20241022-v2:0": false,
		"global.anthropic.claude-opus-4-8-v1:0":        true,
		"anthropic.claude-opus-5-5":                    true,
		"claude-opus-4-5@20251101":                     false,
		"claude-opus-4-7@20260401":                     true,
		"claude-sonnet-5@20260601":                     true,
		// unparseable -> standard
		"": false, "something-else": false, "claude-": false, "claude-opus": false, "anthropic.claude-latest": false,
	} {
		if got := highResModel(m); got != want {
			t.Errorf("highResModel(%q) = %v, want %v", m, got, want)
		}
	}
}

func TestToolResultImagesAreTokensNotChars(t *testing.T) {
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x00\x07\xd0\x00\x00\x05\xdc\x08\x02\x00\x00\x00")) + strings.Repeat("A", 400000)
	content := `[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}},{"type":"image","source":{"type":"url","url":"https://example.invalid/x.png"}}]`
	row := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + content + `}]}}`
	msg := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + content + `}]}`
	for model, want := range map[string]int{"claude-opus-5": 3888 + highMaxTokens, "claude-sonnet-4-6": 1564 + stdMaxTokens} {
		r := NewReconstructor()
		q := strings.Replace(requestLine("q1", "", 0, "2.1.330", hashOf(msg)), `"claude-test"`, strconv.Quote(model), 1)
		s := feedAll(r, shapeLine("s1"), row, q, usageLine("m", 9000))
		if len(s) != 1 {
			t.Fatalf("%s: no sample", model)
		}
		if got := s[0].Chars[ToolResults]; got != len(`[{"type":"text","text":"ok"}]`) {
			t.Errorf("%s: tool_results chars = %d, image bytes leaked into chars", model, got)
		}
		if s[0].Tokens[Images] != want || s[0].Chars[Images] != 0 {
			t.Errorf("%s: image tokens = %d (chars %d), want %d", model, s[0].Tokens[Images], s[0].Chars[Images], want)
		}
		_, est := (*Calibrator)(nil).estimateSample(&s[0])
		env, err := Breakdown(s[0], nil, 200000, int(math.Round(est)))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range env.Categories {
			if c.Name == "images" && (c.Tokens < want-2 || c.Tokens > want+2) {
				t.Errorf("%s: envelope images = %d, want ~%d", model, c.Tokens, want)
			}
		}
	}
}

func TestB64StreamRules(t *testing.T) {
	for in, want := range map[string]string{
		base64.StdEncoding.EncodeToString([]byte("hello world!")): "hello world!",
		"aGVsbG8=xyz":    "hello", // '=' ends the stream
		"aGVsbA==":       "hell",
		"aGVs\nbG8*zzzz": "hel", // whitespace skipped; '*' stops, partial quantum dropped
		"aG Vs\r\nbG8=":  "hello",
		"":               "",
		"****":           "",
	} {
		if got := string(decodePrefix(in, 1<<20)); got != want {
			t.Errorf("decodePrefix(%q) = %q, want %q", in, got, want)
		}
	}
	if got := decodePrefix(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 100)), 10); len(got) != 10 {
		t.Errorf("budget: got %d bytes", len(got))
	}
	var chunks []int
	b64Stream(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("y"), 25)), 1<<20, 10, func(b []byte) { chunks = append(chunks, len(b)) })
	if fmt.Sprint(chunks) != "[10 10 5]" {
		t.Errorf("chunks = %v", chunks)
	}
}

func TestImageDimsRejectsZeroAndHuge(t *testing.T) {
	png := func(w, h uint32) []byte {
		b := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x00\x00\x00\x00\x00\x00\x00\x08\x02\x00\x00\x00")
		binary.BigEndian.PutUint32(b[16:], w)
		binary.BigEndian.PutUint32(b[20:], h)
		return b
	}
	for _, c := range []struct {
		b  []byte
		ok bool
	}{{png(0, 10), false}, {png(10, 0), false}, {png(1<<31+5, 10), false}, {png(1<<20+1, 10), false}, {png(1<<20, 10), true},
		{[]byte("GIF89a\x00\x00\xf0\x00\x00"), false}} {
		if _, _, ok := imageDims(c.b); ok != c.ok {
			t.Errorf("imageDims(%x) ok=%v, want %v", c.b[:min(len(c.b), 24)], ok, c.ok)
		}
	}
	var out counts
	img := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64.StdEncoding.EncodeToString(png(0, 10)) + `"}}`
	v, _ := parseJSON([]byte(img))
	addImage(&v, &out)
	if out[slotImgStd] != stdMaxTokens || out[slotImgHigh] != highMaxTokens {
		t.Errorf("zero-dim image costs %d/%d, want the tier maxima", out[slotImgStd], out[slotImgHigh])
	}
}

func TestPDFPages(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	objs := strings.Repeat("1 0 obj << /Type /Page /Parent 2 0 R >> endobj\n", 3)
	for name, c := range map[string]struct {
		pdf  string
		want int
	}{
		"objects":           {"%PDF-1.4\n" + objs, 3},
		"objstm with count": {"%PDF-1.7\n2 0 obj << /Type /Pages /Kids [3 0 R] /Count 42 >> endobj\n4 0 obj << /Type /ObjStm /N 42 >> stream\nxx\nendstream", 42},
		"count beats objs":  {objs + "<< /Type /Pages /Count 7 >>", 7},
		"absurd count":      {objs + "/Count 999999", 3},
		"nothing":           {"%PDF-1.7 compressed", 1},
		"pages not page":    {"<< /Type /Pages >>", 1},
	} {
		if got := pdfPages(enc(c.pdf)); got != c.want {
			t.Errorf("%s: pages = %d, want %d", name, got, c.want)
		}
	}
	// A page object straddling a 1 MiB chunk boundary is counted exactly once.
	pad := strings.Repeat(" ", pdfChunk-10)
	if got := pdfPages(enc(pad + "/Type /Page /X" + strings.Repeat(" ", 100))); got != 1 {
		t.Errorf("straddling page object counted %d times", got)
	}
	pad2 := strings.Repeat(" ", pdfChunk-30)
	if got := pdfPages(enc(pad2 + "/Type /Page /X /Type /Page /Y" + strings.Repeat(" ", 100) + "/Type /Page /Z ")); got != 3 {
		t.Errorf("page objects around a chunk boundary = %d, want 3", got)
	}
}

func TestJSNumber(t *testing.T) {
	for in, want := range map[string]string{
		"1e-7": "1e-7", "1e-07": "1e-7", "0.00001": "0.00001", "1e-05": "0.00001", "0.0001": "0.0001",
		"1e16": "10000000000000000", "1e21": "1e+21", "1.5e300": "1.5e+300", "123.456": "123.456",
		"100": "100", "1.0": "1", "-2.5": "-2.5", "-0.0": "0", "5e-324": "5e-324", "0.000001234": "0.000001234",
		"10000000000000000000000": "1e+22",
	} {
		if got := jsNumber(in); got != want {
			t.Errorf("jsNumber(%s) = %s, want %s", in, got, want)
		}
	}
}

// Claude Code hashes messages in JS: a transcript row holding 0.00001 (JS
// rendering; Python repr is 1e-05) must still resolve an omitted blob.
func TestJSFormatHashResolves(t *testing.T) {
	user := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"},{"type":"text","text":"v","n":0.00001}]}}`
	jsMsg := `{"content":[{"content":"x","tool_use_id":"t1","type":"tool_result"},{"n":0.00001,"text":"v","type":"text"}],"role":"user"}`
	sum := sha256.Sum256([]byte(jsMsg))
	jsHash := hex.EncodeToString(sum[:])
	a1 := `{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"x":1e-7}}]}}`
	jsA := `{"content":[{"id":"t1","input":{"x":1e-7},"name":"Read","type":"tool_use"}],"role":"assistant"}`
	sa := sha256.Sum256([]byte(jsA))
	r := NewReconstructor()
	s := feedAll(r, shapeLine("s1"), a1, user, requestLine("q1", "", 0, "2.1.330", hex.EncodeToString(sa[:]), jsHash), usageLine("m", 100))
	if len(s) != 1 || s[0].MissingBlobs != 0 || s[0].Messages != 2 {
		t.Fatalf("JS-format hashes not resolved: %+v", s)
	}
}

func TestPruneKeepsChainAndNewest(t *testing.T) {
	r := NewReconstructor()
	lines := []string{shapeLine("s1")}
	var tail []string
	for i := 0; i < maxMessages+50; i++ {
		c := fmt.Sprintf("msg %d", i)
		lines = append(lines, `{"type":"user","message":{"role":"user","content":"`+c+`"}}`)
		if i < 3 {
			tail = append(tail, hashOf(`{"role":"user","content":"`+c+`"}`))
		}
	}
	feedAll(r, lines...)
	s := feedAll(r, requestLine("q1", "", 0, "2.1.330", tail...), usageLine("m", 100))
	if len(r.msgIndex) > keepRecent*2+len(tail)*2+16 {
		t.Fatalf("not pruned: %d index entries, %d slots", len(r.msgIndex), len(r.msgChars))
	}
	if len(s) != 1 || s[0].Messages != 3 || s[0].Chars[UserInput] != len("msg 0")*3 {
		t.Fatalf("pre-prune sample wrong: %+v", s)
	}
	// The pruned chain still serves as a base, and its counts survived the remap.
	newest := hashOf(fmt.Sprintf(`{"role":"user","content":"msg %d"}`, maxMessages+49))
	s = feedAll(r, requestLine("q2", "q1", 3, "2.1.330", newest), usageLine("m", 200))
	if len(s) != 1 || s[0].Messages != 4 || s[0].MissingBlobs != 0 || s[0].Chars[UserInput] != len("msg 0")*3+len(fmt.Sprintf("msg %d", maxMessages+49)) {
		t.Fatalf("after prune: %+v", s)
	}
	old := hashOf(`{"role":"user","content":"msg 100"}`)
	s = feedAll(r, requestLine("q3", "q2", 4, "2.1.330", old), usageLine("m", 300))
	if len(s) != 1 || s[0].MissingBlobs != 1 {
		t.Fatalf("pruned message still resolvable: %+v", s)
	}
}

func TestPruneNotEveryRequestWithHugeChain(t *testing.T) {
	if got := pruneThreshold(100); got != maxMessages {
		t.Fatalf("threshold(100) = %d", got)
	}
	r := NewReconstructor()
	lines := []string{shapeLine("s1")}
	var tail []string
	n := maxMessages + 500
	for i := 0; i < n; i++ {
		c := fmt.Sprintf("m%d", i)
		lines = append(lines, `{"type":"user","message":{"role":"user","content":"`+c+`"}}`)
		tail = append(tail, hashOf(`{"role":"user","content":"`+c+`"}`))
	}
	feedAll(r, lines...)
	feedAll(r, requestLine("q1", "", 0, "2.1.330", tail...))
	if len(r.prevChain) != n {
		t.Fatalf("chain = %d", len(r.prevChain))
	}
	// The whole chain is live, so the table stays above maxMessages after the
	// first prune; with the chain-relative threshold later requests don't prune.
	before := r.prunes
	for i := 0; i < 20; i++ {
		c := fmt.Sprintf("new%d", i)
		prev := fmt.Sprintf("q%d", i+1)
		feedAll(r, `{"type":"assistant","message":{"id":"a`+c+`","role":"assistant","content":"ok"}}`,
			`{"type":"user","message":{"role":"user","content":"`+c+`"}}`,
			requestLine(fmt.Sprintf("q%d", i+2), prev, len(r.prevChain), "2.1.330", hashOf(`{"role":"user","content":"`+c+`"}`)))
	}
	if r.prunes != before || len(r.msgChars) <= maxMessages || len(r.prevChain) != n+20 {
		t.Fatalf("prunes %d -> %d, slots %d, chain %d", before, r.prunes, len(r.msgChars), len(r.prevChain))
	}
}
