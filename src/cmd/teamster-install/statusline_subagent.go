package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const subagentChainVar = "TEAMSTER_SUBAGENT_STATUSLINE_CHAIN"

// modAvailable reports whether the staged plugin ships its mod, per the marker
// applyModFloor wrote. A missing or unreadable marker counts as unavailable, so
// the deprecated channel stays wired whenever the mod cannot be confirmed.
func modAvailable(basedir string) bool {
	data, err := os.ReadFile(filepath.Join(basedir, modStatusRel))
	if err != nil {
		return false
	}
	var m struct {
		Mod string `json:"mod"`
	}
	if json.Unmarshal(data, &m) != nil {
		return false
	}
	return m.Mod == "shipped"
}

// applySubagentStatusLine wires subagentStatusLine only while the mod is
// unavailable. With the mod available it heals an earlier install: our own
// entry is removed and the operator's saved command is restored. A command
// that is not ours is never touched.
func applySubagentStatusLine(settings, env map[string]interface{}, statuslineBin string, modAvail bool) {
	if !modAvail {
		applyStatusLine(settings, env, "subagentStatusLine", statuslineBin, subagentChainVar)
		return
	}
	existing, _ := settings["subagentStatusLine"].(map[string]interface{})
	cmd, _ := existing["command"].(string)
	if cmd != "" && isTeamsterStatusline(cmd, statuslineBin) {
		delete(settings, "subagentStatusLine")
	}
	chain, _ := env[subagentChainVar].(string)
	if chain == "" {
		return
	}
	if _, present := settings["subagentStatusLine"]; present {
		return
	}
	settings["subagentStatusLine"] = map[string]interface{}{"type": "command", "command": chain}
	delete(env, subagentChainVar)
}

// applyHostName writes TEAMSTER_HOST (short hostname) when absent; an existing
// value is the operator's and is kept.
func applyHostName(env map[string]interface{}) {
	if v, _ := env["TEAMSTER_HOST"].(string); v != "" {
		return
	}
	if h, err := os.Hostname(); err == nil {
		if short := shortHost(h); short != "" {
			env["TEAMSTER_HOST"] = short
		}
	}
}

func shortHost(h string) string {
	if i := strings.IndexByte(h, '.'); i >= 0 {
		h = h[:i]
	}
	return h
}
