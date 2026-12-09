package roster

import "testing"

func TestIsAutoTeamName(t *testing.T) {
	for name, want := range map[string]bool{
		"session-ef421d59":    true,
		"session-EF421D59":    false,
		"session-ef421d5":     false,
		"session-ef421d59x":   false,
		"brainwright":         false,
		"":                    false,
		"my-session-ef421d59": false,
	} {
		if got := IsAutoTeamName(name); got != want {
			t.Errorf("IsAutoTeamName(%q) = %v, want %v", name, got, want)
		}
	}
}
