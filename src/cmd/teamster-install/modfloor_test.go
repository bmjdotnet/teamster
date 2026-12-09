package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func repoSkelLib(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "skel", "lib"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func stageModBasedir(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Fatalf("python3 required: %v", err)
	}
	skel := repoSkelLib(t)
	base := t.TempDir()
	for _, rel := range []string{modFloorScriptRel, modFloorFileRel} {
		data, err := os.ReadFile(filepath.Join(skel, rel[len("lib/"):]))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyTree(filepath.Join(skel, "plugin"), filepath.Join(base, "lib", "plugin")); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(base, "lib", "plugin", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "hooks.json"), []byte(`{"modules": ["./register.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return base
}

func fakeClaudeVersion(t *testing.T, version string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\necho '" + version + " (Claude Code)'\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func readMarker(t *testing.T, base string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(base, modStatusRel))
	if err != nil {
		t.Fatalf("marker not written: %v", err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestApplyModFloor_BelowFloorWithholdsHooks(t *testing.T) {
	base := stageModBasedir(t)
	hooks := filepath.Join(base, "lib", "plugin", "hooks", "hooks.json")
	if _, err := os.Stat(hooks); err != nil {
		t.Fatalf("precondition: fixture must provide hooks/hooks.json: %v", err)
	}
	fakeClaudeVersion(t, "2.1.150")
	applyModFloor(base)
	if _, err := os.Stat(filepath.Join(base, "lib", "plugin", "hooks")); !os.IsNotExist(err) {
		t.Fatalf("hooks/ must be withheld below the floor, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "lib", "plugin", "skills")); err != nil {
		t.Fatalf("skills must survive: %v", err)
	}
	if m := readMarker(t, base); m["mod"] != "withheld" || m["verdict"] != "below" {
		t.Fatalf("marker = %v", m)
	}
}

func TestApplyModFloor_AtFloorKeepsHooks(t *testing.T) {
	base := stageModBasedir(t)
	fakeClaudeVersion(t, "2.1.321")
	applyModFloor(base)
	if _, err := os.Stat(filepath.Join(base, "lib", "plugin", "hooks", "hooks.json")); err != nil {
		t.Fatalf("hooks/ must stay at/above the floor: %v", err)
	}
	if m := readMarker(t, base); m["mod"] != "shipped" || m["verdict"] != "ok" {
		t.Fatalf("marker = %v", m)
	}
}

func TestApplyModFloor_Boundary(t *testing.T) {
	for _, tc := range []struct{ ver, mod string }{
		{"2.1.318", "withheld"},
		{"2.1.319", "shipped"},
		{"2.2.0", "shipped"},
		{"1.9.999", "withheld"},
		{"not a version", "withheld"},
	} {
		t.Run(tc.ver, func(t *testing.T) {
			base := stageModBasedir(t)
			fakeClaudeVersion(t, tc.ver)
			applyModFloor(base)
			if m := readMarker(t, base); m["mod"] != tc.mod {
				t.Fatalf("claude %q: mod=%q want %q (%v)", tc.ver, m["mod"], tc.mod, m)
			}
		})
	}
}

func TestApplyModFloor_NothingShippedIsNoop(t *testing.T) {
	base := stageModBasedir(t)
	if err := os.RemoveAll(filepath.Join(base, "lib", "plugin", "hooks")); err != nil {
		t.Fatal(err)
	}
	fakeClaudeVersion(t, "2.1.150")
	applyModFloor(base)
	if m := readMarker(t, base); m["mod"] != "not-shipped" {
		t.Fatalf("marker = %v", m)
	}
	if _, err := os.Stat(filepath.Join(base, "lib", "plugin", "skills")); err != nil {
		t.Fatalf("skills must survive: %v", err)
	}
}
