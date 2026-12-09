package transcript

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// parityRequest is one request of the shared Go/Python parity corpus
// (testdata/breakdown/parity.json), produced by the Python prototype.
type parityRequest struct {
	ID           string         `json:"id"`
	Exact        int            `json:"exact"`
	MissingBlobs int            `json:"missing_blobs"`
	Messages     int            `json:"messages"`
	Chars        map[string]int `json:"chars"`
	Tokens       map[string]int `json:"tokens,omitempty"`
}

type parityFile struct {
	Requests          []parityRequest `json:"requests"`
	EnvelopeLast      *Envelope       `json:"envelope_last,omitempty"`
	MessagesSplitLast []EnvCategory   `json:"messages_split_last,omitempty"`
}

// parityEngineMessages is the engine "messages" total the parity corpus
// splits for messages_split_last.
const parityEngineMessages = 10000

// parityDerived runs the calibrated envelope builders the way the collector
// does: Observe every emitted sample in order, then build from the last one.
func parityDerived(t testing.TB, order []RequestSample) (Envelope, []EnvCategory) {
	t.Helper()
	cal := NewCalibrator()
	for _, s := range order {
		cal.Observe(s)
	}
	last := order[len(order)-1]
	env, err := Breakdown(last, cal, 200000, 0)
	if err != nil {
		t.Fatal(err)
	}
	split, err := MessagesSplit(last, cal, parityEngineMessages)
	if err != nil {
		t.Fatal(err)
	}
	return env, split
}

func reconstructFile(t testing.TB, path string) (map[string]RequestSample, []RequestSample, *Reconstructor) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rd io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		defer gz.Close()
		rd = gz
	}
	r := NewReconstructor()
	byID := map[string]RequestSample{}
	var order []RequestSample
	if _, err := r.FeedReaderFunc(rd, func(s RequestSample) {
		byID[s.ID] = s
		order = append(order, s)
	}); err != nil {
		t.Fatal(err)
	}
	return byID, order, r
}

func compareParity(path string, want []parityRequest, got map[string]RequestSample) []string {
	var diffs []string
	if len(got) != len(uniqueIDs(want)) {
		diffs = append(diffs, fmt.Sprintf("%s: go emitted %d requests, python %d", filepath.Base(path), len(got), len(uniqueIDs(want))))
	}
	for _, w := range want {
		g, ok := got[w.ID]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("%s %s: missing in go", filepath.Base(path), w.ID))
			continue
		}
		var gc = map[string]int{}
		for i, v := range g.Chars {
			if v != 0 {
				gc[Category(i).String()] = v
			}
		}
		gt := map[string]int{}
		for i, v := range g.Tokens {
			if v != 0 {
				gt[Category(i).String()] = v
			}
		}
		wt := w.Tokens
		if wt == nil {
			wt = map[string]int{}
		}
		if g.Exact != w.Exact || g.MissingBlobs != w.MissingBlobs || g.Messages != w.Messages || fmt.Sprint(gc) != fmt.Sprint(w.Chars) || fmt.Sprint(gt) != fmt.Sprint(wt) {
			diffs = append(diffs, fmt.Sprintf("%s %s:\n  go exact=%d missing=%d msgs=%d %v tokens %v\n  py exact=%d missing=%d msgs=%d %v tokens %v",
				filepath.Base(path), w.ID, g.Exact, g.MissingBlobs, g.Messages, gc, gt, w.Exact, w.MissingBlobs, w.Messages, w.Chars, wt))
		}
	}
	return diffs
}

func uniqueIDs(rs []parityRequest) map[string]bool {
	m := map[string]bool{}
	for _, r := range rs {
		m[r.ID] = true
	}
	return m
}

func loadParity(t testing.TB) map[string]parityFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "breakdown", "parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]parityFile
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBreakdownParityFixtures(t *testing.T) {
	p := loadParity(t)
	if len(p) == 0 {
		t.Fatal("empty parity corpus")
	}
	if os.Getenv("TEAMSTER_UPDATE_PARITY") == "1" {
		defer func() {
			b, err := json.MarshalIndent(p, "", " ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join("testdata", "breakdown", "parity.json"), append(b, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
		}()
	}
	for name, pf := range p {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join("testdata", "breakdown", name)
			got, order, _ := reconstructFile(t, path)
			for _, d := range compareParity(path, pf.Requests, got) {
				t.Error(d)
			}
			env, split := parityDerived(t, order)
			if os.Getenv("TEAMSTER_UPDATE_PARITY") == "1" {
				pf.EnvelopeLast, pf.MessagesSplitLast = &env, split
				p[name] = pf
				return
			}
			gb, _ := json.Marshal(env)
			wb, _ := json.Marshal(pf.EnvelopeLast)
			if string(gb) != string(wb) {
				t.Errorf("envelope_last\n got %s\nwant %s", gb, wb)
			}
			gs, _ := json.Marshal(split)
			ws, _ := json.Marshal(pf.MessagesSplitLast)
			if string(gs) != string(ws) {
				t.Errorf("messages_split_last\n got %s\nwant %s", gs, ws)
			}
		})
	}
}

// TestBreakdownParityCorpus compares against Python expectations for real
// transcripts on a dev host. TEAMSTER_TRANSCRIPT_PARITY_LIST names a file of
// "<transcript.jsonl>\t<expected.json>" lines, each expected.json being
// testdata/breakdown/gen_parity.py output for that one transcript.
func TestBreakdownParityCorpus(t *testing.T) {
	list := os.Getenv("TEAMSTER_TRANSCRIPT_PARITY_LIST")
	if list == "" {
		t.Skip("TEAMSTER_TRANSCRIPT_PARITY_LIST not set")
	}
	f, err := os.Open(list)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	files, reqs, bad := 0, 0, 0
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 2)
		if len(parts) != 2 {
			continue
		}
		b, err := os.ReadFile(parts[1])
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]parityFile
		if err := json.Unmarshal(b, &m); err != nil || len(m) != 1 {
			t.Logf("skip %s: %v", parts[1], err)
			continue
		}
		var pf parityFile
		for _, v := range m {
			pf = v
		}
		got, _, _ := reconstructFile(t, parts[0])
		files++
		reqs += len(pf.Requests)
		d := compareParity(parts[0], pf.Requests, got)
		if len(d) > 0 {
			bad++
			for i, x := range d {
				if i >= 3 {
					break
				}
				t.Error(x)
			}
		}
	}
	t.Logf("corpus parity: %d files, %d requests, %d files with diffs", files, reqs, bad)
}
