package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const (
	modFloorScriptRel = "lib/scripts/mod-floor.py"
	modFloorFileRel   = "lib/claude-mod-floor"
	modStatusRel      = "lib/mod-status.json"
)

// applyModFloor runs the same mod-floor.py the remote installer runs, so the
// hub and the remotes cannot disagree about the floor. It withholds
// <basedir>/lib/plugin/hooks when Claude Code is below the floor, and it must
// run before installPlugin copies the plugin into the cache. A failure to
// decide is reported and leaves the plugin as shipped; it never fails the install.
func applyModFloor(basedir string) string {
	args := []string{
		filepath.Join(basedir, modFloorScriptRel),
		"--plugin-dir", filepath.Join(basedir, "lib", "plugin"),
		"--floor-file", filepath.Join(basedir, modFloorFileRel),
		"--marker", filepath.Join(basedir, modStatusRel),
	}
	out, err := exec.Command("python3", args...).CombinedOutput()
	fmt.Print(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: mod floor could not be decided: %v\n", err)
		return "undecided"
	}
	return "decided"
}
