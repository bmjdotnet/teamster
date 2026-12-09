package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneExtraneousMirrorsPluginTree(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	refs := filepath.Join("skills", "bootstrap", "references")

	mustMkdir(t, filepath.Join(src, refs, "dispatch-pack"))
	mustWrite(t, filepath.Join(src, refs, "dispatch-pack", "eight-rules.md"), "new")
	mustWrite(t, filepath.Join(src, "skills", "bootstrap", "SKILL.md"), "skill")

	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dst, refs, "eight-rules.md"), "stale")
	mustMkdir(t, filepath.Join(dst, "skills", "init", "nested"))
	mustWrite(t, filepath.Join(dst, "skills", "init", "nested", "SKILL.md"), "stale")

	n, err := pruneExtraneous(src, dst)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 2 {
		t.Errorf("removed %d, want 2", n)
	}
	for _, gone := range []string{filepath.Join(refs, "eight-rules.md"), filepath.Join("skills", "init")} {
		if _, err := os.Lstat(filepath.Join(dst, gone)); !os.IsNotExist(err) {
			t.Errorf("%s survived the prune", gone)
		}
	}
	for _, kept := range []string{filepath.Join(refs, "dispatch-pack", "eight-rules.md"), filepath.Join("skills", "bootstrap", "SKILL.md")} {
		if _, err := os.Stat(filepath.Join(dst, kept)); err != nil {
			t.Errorf("%s missing after prune: %v", kept, err)
		}
	}
}

func TestPruneExtraneousGuards(t *testing.T) {
	dst := t.TempDir()
	mustWrite(t, filepath.Join(dst, "keep.md"), "x")

	if _, err := pruneExtraneous(filepath.Join(t.TempDir(), "missing"), dst); err == nil {
		t.Error("missing src must be an error, not prune-everything")
	}
	if _, err := pruneExtraneous("", dst); err == nil {
		t.Error("empty src must be refused")
	}
	if _, err := pruneExtraneous(t.TempDir(), ""); err == nil {
		t.Error("empty dst must be refused")
	}
	if _, err := pruneExtraneous(t.TempDir(), "/"); err == nil {
		t.Error("dst=/ must be refused")
	}
	if _, err := os.Stat(filepath.Join(dst, "keep.md")); err != nil {
		t.Errorf("guarded calls touched dst: %v", err)
	}
	if n, err := pruneExtraneous(t.TempDir(), filepath.Join(t.TempDir(), "absent")); err != nil || n != 0 {
		t.Errorf("missing dst: n=%d err=%v, want 0,nil", n, err)
	}
}

func TestInstallPluginPrunesStaleCacheEntries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	base := t.TempDir()
	pluginDir := filepath.Join(base, "lib", "plugin")
	mustMkdir(t, filepath.Join(pluginDir, ".claude-plugin"))
	mustWrite(t, filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), `{"name":"teamster"}`)
	mustMkdir(t, filepath.Join(pluginDir, "skills", "bootstrap"))
	mustWrite(t, filepath.Join(pluginDir, "skills", "bootstrap", "SKILL.md"), "skill")

	cache := filepath.Join(home, ".claude", "plugins", "cache", "teamster", "teamster", "unknown")
	mustMkdir(t, filepath.Join(cache, "skills", "init"))
	mustMkdir(t, filepath.Join(cache, "skills", "bootstrap"))
	mustWrite(t, filepath.Join(cache, "skills", "init", "SKILL.md"), "stale")
	mustWrite(t, filepath.Join(cache, "skills", "bootstrap", "rubrics.md"), "stale")

	installPlugin(pluginDir, filepath.Join(home, ".claude", "settings.json"))

	for _, gone := range []string{filepath.Join("skills", "init"), filepath.Join("skills", "bootstrap", "rubrics.md")} {
		if _, err := os.Lstat(filepath.Join(cache, gone)); !os.IsNotExist(err) {
			t.Errorf("stale cache entry %s survived install", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(cache, "skills", "bootstrap", "SKILL.md")); err != nil {
		t.Errorf("shipped skill missing from cache: %v", err)
	}
}

func TestOwnedPluginTreesExistInSkel(t *testing.T) {
	skel := filepath.Join("..", "..", "..", "skel")
	for _, rel := range ownedPluginTrees {
		if info, err := os.Stat(filepath.Join(skel, rel)); err != nil || !info.IsDir() {
			t.Errorf("owned tree %s not shipped in skel (err=%v) — prune would refuse it every install", rel, err)
		}
	}
}
