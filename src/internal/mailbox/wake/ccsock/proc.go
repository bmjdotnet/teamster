package ccsock

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// startTime reads /proc/<pid>/stat field 22 (parsed after the last ')').
func startTime(procRoot string, pid int) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, fmt.Errorf("malformed stat")
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return 0, fmt.Errorf("short stat")
	}
	return strconv.ParseUint(f[19], 10, 64)
}

func cmdline(procRoot string, pid int) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, err
	}
	s := strings.TrimRight(string(b), "\x00")
	if s == "" {
		return nil, fmt.Errorf("empty cmdline")
	}
	return strings.Split(s, "\x00"), nil
}

// isClaudeProcess mirrors hook.isClaudeProcess (copied, not imported).
func isClaudeProcess(argv0 string) bool {
	return filepath.Base(argv0) == "claude" || strings.Contains(argv0, "/claude/versions/")
}

// flagValue returns the value of --name (space or = form).
func flagValue(argv []string, name string) (string, bool) {
	for i := 0; i < len(argv); i++ {
		f, v, eq := strings.Cut(argv[i], "=")
		if f != name {
			continue
		}
		if eq {
			return v, true
		}
		if i+1 < len(argv) {
			return argv[i+1], true
		}
	}
	return "", false
}
