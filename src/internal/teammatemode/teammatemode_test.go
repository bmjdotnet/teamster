package teammatemode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolve(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		env        map[string]string
		effective  string
		shape      string
		tier       int
		known      bool
	}{
		{"unset defaults to in-process", "", nil, "in-process", ShapeShared, TierReference, true},
		{"explicit in-process", "in-process", map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0"}, "in-process", ShapeShared, TierReference, true},
		{"explicit tmux outside tmux is still panes", "tmux", nil, "tmux", ShapePane, TierSmoke, true},
		{"explicit iterm2", "iterm2", nil, "iterm2", ShapePane, TierSmoke, true},
		{"auto outside any pane terminal", "auto", map[string]string{"TERM_PROGRAM": "vscode"}, "in-process", ShapeShared, TierReference, true},
		{"auto inside tmux", "auto", map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0"}, "pane", ShapePane, TierSmoke, true},
		{"auto in iTerm2 via TERM_PROGRAM", "auto", map[string]string{"TERM_PROGRAM": "iTerm.app"}, "pane", ShapePane, TierSmoke, true},
		{"auto in iTerm2 via LC_TERMINAL", "auto", map[string]string{"LC_TERMINAL": "iTerm2"}, "pane", ShapePane, TierSmoke, true},
		{"auto with nil env", "auto", nil, "in-process", ShapeShared, TierReference, true},
		{"unknown value", "screen", nil, "screen", "", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(tc.configured, envOf(tc.env))
			if got.Effective != tc.effective || got.Shape != tc.shape || got.Tier != tc.tier || got.Known != tc.known {
				t.Errorf("Resolve(%q) = %+v, want effective=%q shape=%q tier=%d known=%v",
					tc.configured, got, tc.effective, tc.shape, tc.tier, tc.known)
			}
			if got.Configured != tc.configured {
				t.Errorf("Configured not echoed: %q", got.Configured)
			}
		})
	}
}

func TestDescribe(t *testing.T) {
	cases := []struct {
		configured string
		env        map[string]string
		want       string
	}{
		{"tmux", nil, "tmux (pane shape; tier 2)"},
		{"iterm2", nil, "iterm2 (pane shape; tier 2)"},
		{"in-process", nil, "in-process (shared-session shape; tier 1)"},
		{"", nil, "in-process (default; shared-session shape; tier 1)"},
		{"auto", map[string]string{"TMUX": "x"}, "auto → pane (pane shape; tier 2)"},
		{"auto", nil, "auto → in-process (shared-session shape; tier 1)"},
		{"screen", nil, "screen (unrecognised value; teammates will be reported as unclassified)"},
	}
	for _, tc := range cases {
		if got := Describe(Resolve(tc.configured, envOf(tc.env))); got != tc.want {
			t.Errorf("Describe(%q) = %q, want %q", tc.configured, got, tc.want)
		}
	}
}

func TestReadConfigured(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")

	if got, err := ReadConfigured(path); err != nil || got != "" {
		t.Errorf("missing file: got %q, %v; want \"\", nil", got, err)
	}

	if err := os.WriteFile(path, []byte(`{"env":{"X":"1"},"teammateMode":"tmux","hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadConfigured(path); err != nil || got != "tmux" {
		t.Errorf("tmux file: got %q, %v", got, err)
	}

	if err := os.WriteFile(path, []byte(`{"env":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadConfigured(path); err != nil || got != "" {
		t.Errorf("file without the key: got %q, %v", got, err)
	}

	if err := os.WriteFile(path, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfigured(path); err == nil {
		t.Error("malformed file should error")
	}
}

func TestReportNeverModifiesSettingsAndAlwaysDescribes(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(claudeDir, "settings.json")
	const body = `{"teammateMode": "auto", "env": {"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS": "1"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	r, desc := Report(home, envOf(map[string]string{"TMUX": "x"}))
	if r.Effective != "pane" || desc != "auto → pane (pane shape; tier 2)" {
		t.Errorf("Report = %+v, %q", r, desc)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != body {
		t.Errorf("settings.json was modified or unreadable: %q, %v", after, err)
	}

	if err := os.WriteFile(path, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, desc = Report(home, nil)
	if r.Effective != "in-process" || !strings.HasPrefix(desc, "in-process (default; shared-session shape; tier 1) — could not read settings:") {
		t.Errorf("broken settings should still describe the default and name the error: %+v, %q", r, desc)
	}

	if _, desc := Report(filepath.Join(home, "nohome"), nil); desc != "in-process (default; shared-session shape; tier 1)" {
		t.Errorf("no settings file: %q", desc)
	}
}

func TestShortFitsStatusCell(t *testing.T) {
	cases := map[string]string{
		"":           "in-process · T1",
		"in-process": "in-process · T1",
		"tmux":       "tmux · pane T2",
		"iterm2":     "iterm2 · pane T2",
		"auto":       "auto→in-proc T1",
		"screen":     "screen (unknown)",
	}
	for configured, want := range cases {
		got := Short(Resolve(configured, nil))
		if got != want {
			t.Errorf("Short(%q) = %q, want %q", configured, got, want)
		}
		if n := len([]rune(got)); n > 16 {
			t.Errorf("Short(%q) = %q is %d runes; the status cell truncates past 16", configured, got, n)
		}
	}
	if got := Short(Resolve("auto", envOf(map[string]string{"TMUX": "x"}))); got != "auto→pane · T2" {
		t.Errorf("Short(auto inside tmux) = %q", got)
	}
}
