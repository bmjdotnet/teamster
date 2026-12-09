package breakdown

import (
	"encoding/json"
	"strings"
	"testing"
)

const engineFixture = `{"source":"engine","measured_at":"2026-11-22T10:00:00Z","window":1000000,"total_tokens":65229,"future_key":{"a":[1,2]},` +
	`"categories":[{"name":"system_prompt","tokens":2643,"kind":"used","extra":"keep&<me>"},` +
	`{"name":"messages","tokens":9573,"kind":"used","note":7},{"name":"free","tokens":934771,"kind":"free"}]}`

func TestParseEngine(t *testing.T) {
	v, ok := ParseEngine(engineFixture)
	if !ok || v.TotalTokens != 65229 || v.MessagesTokens != 9573 || v.MeasuredAt.IsZero() {
		t.Fatalf("ParseEngine = %+v %v", v, ok)
	}
	for _, bad := range []string{"", "{", `{"source":"transcript","categories":[{"name":"messages","tokens":1}]}`,
		`{"source":"engine","categories":[{"name":"free","tokens":1}]}`} {
		if _, ok := ParseEngine(bad); ok {
			t.Errorf("ParseEngine(%q) ok, want not", bad)
		}
	}
}

func TestSetMessageChildren_PreservesEverythingElse(t *testing.T) {
	kids := []Child{{"tool_results", 6000, "used"}, {"assistant_text", 3573, "used"}}
	out, ok := SetMessageChildren(engineFixture, kids, "2026-11-22T10:00:05Z")
	if !ok {
		t.Fatal("not ok")
	}
	var got, want map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	json.Unmarshal([]byte(engineFixture), &want)
	cats := got["categories"].([]any)
	msg := cats[1].(map[string]any)
	if msg["children_source"] != "transcript" || msg["children_measured_at"] != "2026-11-22T10:00:05Z" || len(msg["children"].([]any)) != 2 {
		t.Fatalf("children not attached: %v", msg)
	}
	if msg["tokens"].(float64) != 9573 || msg["note"].(float64) != 7 {
		t.Errorf("messages row changed: %v", msg)
	}
	// Strip the children and the result is semantically the original.
	delete(msg, "children")
	delete(msg, "children_source")
	delete(msg, "children_measured_at")
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("rest of the envelope changed:\n got %s\nwant %s", a, b)
	}
	if !strings.Contains(out, `"extra":"keep&<me>"`) {
		t.Errorf("HTML escaping rewrote an engine string: %s", out)
	}
}

func TestSetMessageChildren_ReplaceAndRemove(t *testing.T) {
	first, _ := SetMessageChildren(engineFixture, []Child{{"tool_results", 9573, "used"}}, "t1")
	second, ok := SetMessageChildren(first, []Child{{"thinking", 9573, "used"}}, "t2")
	if !ok || strings.Contains(second, "tool_results") || !strings.Contains(second, `"children_measured_at":"t2"`) {
		t.Fatalf("children not replaced: %s", second)
	}
	removed, ok := SetMessageChildren(second, nil, "")
	if !ok || strings.Contains(removed, "children") {
		t.Fatalf("children not removed: %s", removed)
	}
}

func TestSetMessageChildren_RefusesNonEngineAndOversize(t *testing.T) {
	if out, ok := SetMessageChildren(`{"source":"transcript","categories":[]}`, []Child{{"x", 1, "used"}}, "t"); ok || out != `{"source":"transcript","categories":[]}` {
		t.Errorf("attached to a non-engine breakdown")
	}
	big := make([]Child, 400)
	for i := range big {
		big[i] = Child{strings.Repeat("n", 30), i, "used"}
	}
	if out, ok := SetMessageChildren(engineFixture, big, "t"); ok || out != engineFixture {
		t.Errorf("oversize result was written")
	}
}

func TestRescaleSumsExactly(t *testing.T) {
	kids := []Child{{"a", 3, "used"}, {"b", 3, "used"}, {"c", 1, "used"}}
	for _, total := range []int{1, 7, 10, 100, 9573} {
		out := Rescale(kids, total)
		sum := 0
		for _, c := range out {
			sum += c.Tokens
			if c.Tokens <= 0 {
				t.Errorf("total %d: zero child kept: %+v", total, out)
			}
		}
		if sum != total {
			t.Errorf("total %d: sum %d", total, sum)
		}
	}
	if Rescale(kids, 0) != nil || Rescale(nil, 5) != nil {
		t.Errorf("non-positive total / empty kids must give nil")
	}
}

func TestMessageChildrenRoundTrip(t *testing.T) {
	kids := []Child{{"tool_results", 6000, "used"}, {"assistant_text", 3573, "used"}}
	raw, ok := SetMessageChildren(engineFixture, kids, "2026-11-22T10:00:05.123456789Z")
	if !ok {
		t.Fatal("attach")
	}
	got, at, ts, ok := MessageChildren(raw)
	if !ok || len(got) != 2 || got[0].Name != "tool_results" || at != "2026-11-22T10:00:05.123456789Z" || ts.IsZero() {
		t.Fatalf("MessageChildren = %v %q %v %v", got, at, ts, ok)
	}
	if _, _, _, ok := MessageChildren(engineFixture); ok {
		t.Errorf("children found on a breakdown without any")
	}
	if _, _, _, ok := MessageChildren(`{"source":"transcript"}`); ok {
		t.Errorf("children read from a non-engine breakdown")
	}
}
