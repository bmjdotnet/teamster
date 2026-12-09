package hook

import (
	"encoding/json"
	"os"
	"testing"
)

// TestContextOutputParity pins contextOutput's exact bytes. The same fixture
// drives skel/lib/scripts/test_teamster_context_output.py, so the Python hook
// client relays hookd's additionalContext byte-for-byte like this one.
func TestContextOutputParity(t *testing.T) {
	raw, err := os.ReadFile("testdata/context_output_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Event, Context, Want string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty fixture")
	}
	for _, c := range cases {
		if got := contextOutput(c.Event, c.Context); got != c.Want {
			t.Errorf("%s:\n got %s\nwant %s", c.Name, got, c.Want)
		}
	}
}
