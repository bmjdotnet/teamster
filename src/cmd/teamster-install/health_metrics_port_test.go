package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const hmTestBasedir = "/home/u/teamster"

// fakeHost: port -> listener ("?" name = bound by an unidentifiable process).
type fakeHost struct{ bound map[int]listener }

func (f fakeHost) probe() portProbe {
	return portProbe{
		bound: func(p int) bool { _, ok := f.bound[p]; return ok },
		owner: func(p int) listener {
			if l := f.bound[p]; l.Name != "?" {
				return l
			}
			return listener{}
		},
		free: func(start int) int {
			for p := start; ; p++ {
				if _, ok := f.bound[p]; !ok {
					return p
				}
			}
		},
		ours: func(l listener) bool { return isOurCollector(l, hmTestBasedir) },
	}
}

// ours is our own collector as ss and /proc really show it: comm truncated to 15
// characters, exe resolving to $BASEDIR/bin/health-collector.
var ourCollector = listener{Name: "health-collecto", PID: 42, Exe: hmTestBasedir + "/bin/health-collector"}

func TestResolveHealthMetricsPort(t *testing.T) {
	foreign := listener{Name: "tautulli-export", PID: 7, Exe: "/usr/bin/tautulli-exporter"}
	cases := []struct {
		name        string
		prior       int
		host        fakeHost
		wantPort    int
		wantWarning string // substring, "" = none
	}{
		{"fresh, default free", 0, fakeHost{}, 9126, ""},
		{"fresh, 9126 held by our own collector (truncated comm)", 0, fakeHost{bound: map[int]listener{9126: ourCollector}}, 9126, ""},
		{"fresh, 9126 held by tautulli-exporter: next free port", 0, fakeHost{bound: map[int]listener{9126: foreign}}, 9127, "tautulli-exporter"},
		{"fresh, 9126 and 9127 held: skip both", 0, fakeHost{bound: map[int]listener{9126: foreign, 9127: {Name: "y", PID: 1}}}, 9128, "port 9126 is in use by"},
		{"fresh, owner unknown: keep default, warn", 0, fakeHost{bound: map[int]listener{9126: {Name: "?"}}}, 9126, "could not be identified"},
		{"operator value, free", 9300, fakeHost{}, 9300, ""},
		{"operator value, our own collector", 9300, fakeHost{bound: map[int]listener{9300: ourCollector}}, 9300, ""},
		{"operator value held by another: kept, loud warning with a suggestion", 9300, fakeHost{bound: map[int]listener{9300: foreign}}, 9300, "free port such as 9301"},
		// The regression: a collector from ANOTHER basedir (or any binary that merely shares the name) is foreign.
		{"another install's health-collector is foreign", 0, fakeHost{bound: map[int]listener{9126: {Name: "health-collecto", PID: 9, Exe: "/srv/other/bin/health-collector"}}}, 9127, "/srv/other/bin/health-collector"},
		{"our binary replaced by the upgrade reads (deleted)", 0, fakeHost{bound: map[int]listener{9126: {Name: "health-collecto", PID: 42, Exe: hmTestBasedir + "/bin/health-collector (deleted)"}}}, 9126, ""},
		{"unreadable /proc (other user): long comm prefix is the last resort", 0, fakeHost{bound: map[int]listener{9126: {Name: "health-collecto", PID: 42}}}, 9126, ""},
		{"unreadable /proc, unrelated short name is foreign", 0, fakeHost{bound: map[int]listener{9126: {Name: "health-check", PID: 42}}}, 9127, "health-check"},
	}
	for _, c := range cases {
		port, warn := resolveHealthMetricsPort(c.prior, c.host.probe())
		if port != c.wantPort {
			t.Errorf("%s: port = %d, want %d", c.name, port, c.wantPort)
		}
		if (c.wantWarning == "") != (warn == "") || !strings.Contains(warn, c.wantWarning) {
			t.Errorf("%s: warning = %q, want containing %q", c.name, warn, c.wantWarning)
		}
	}
}

func TestParseSSOwner(t *testing.T) {
	out := `LISTEN 0 4096 *:9126 *:* users:(("tautulli-export",pid=1234,fd=7))` + "\n"
	if name, pid := parseSSOwner(out); name != "tautulli-export" || pid != 1234 {
		t.Errorf("parseSSOwner = %q %d", name, pid)
	}
	// The kernel truncates comm to 15 characters: this is what ss prints for ours.
	trunc := `LISTEN 0 4096 *:9126 *:* users:(("health-collecto",pid=555,fd=3))`
	if name, pid := parseSSOwner(trunc); name != "health-collecto" || pid != 555 {
		t.Errorf("truncated comm: %q %d", name, pid)
	}
	if name, pid := parseSSOwner("LISTEN 0 4096 *:9126 *:*"); name != "" || pid != 0 {
		t.Errorf("no users column: %q %d", name, pid)
	}
}

// isOurCollector against real files: a symlinked basedir still matches.
func TestIsOurCollector_ResolvesSymlinks(t *testing.T) {
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(real, "bin", "health-collector")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "teamster")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if !isOurCollector(listener{Name: "health-collecto", PID: 1, Exe: bin}, link) {
		t.Errorf("exe under the real path should match a symlinked basedir")
	}
	if isOurCollector(listener{Name: "health-collecto", PID: 1, Exe: "/usr/bin/other"}, link) {
		t.Errorf("a different executable matched")
	}
}

func TestWithMetricsAddr(t *testing.T) {
	unit := "[Service]\nExecStart=/home/u/teamster/bin/health-collector\nRestart=always\n"
	got := withMetricsAddr(unit, 9127)
	if !strings.Contains(got, "ExecStart=/home/u/teamster/bin/health-collector --metrics-addr=:9127\n") {
		t.Errorf("unit = %q", got)
	}
	if withMetricsAddr(unit, 0) != unit {
		t.Errorf("port 0 must leave the unit alone")
	}
}

// The chosen port is recorded in teamster.yaml, an operator-set one round-trips,
// and an upgrade that resolves nothing new keeps what the file holds.
func TestBuildYAMLConfig_HealthMetricsPort(t *testing.T) {
	dir := t.TempDir()
	cfg := buildYAMLConfig(yamlParams{basedir: dir, ports: portConfig{healthMetrics: 9127}})
	if cfg.HealthCollector.MetricsPort != 9127 {
		t.Fatalf("fresh install port = %d, want the resolved 9127", cfg.HealthCollector.MetricsPort)
	}
	writeYAMLConfig(yamlParams{basedir: dir, ports: portConfig{healthMetrics: 9127}})
	if got := buildYAMLConfig(yamlParams{basedir: dir}).HealthCollector.MetricsPort; got != 9127 {
		t.Errorf("upgrade lost the recorded port: %d", got)
	}
	// An operator edit survives a re-install (the resolver returns it unchanged).
	if got := buildYAMLConfig(yamlParams{basedir: dir, ports: portConfig{healthMetrics: 9300}}).HealthCollector.MetricsPort; got != 9300 {
		t.Errorf("resolved operator value not written: %d", got)
	}
}

// After a clash the picked port is what teamster.yaml records (the file the
// prometheus.yaml renderer reads), so the scrape target and the unit agree.
func TestConflictPickedPortIsRecordedInYAML(t *testing.T) {
	dir := t.TempDir()
	port, _ := resolveHealthMetricsPort(0, fakeHost{bound: map[int]listener{9126: {Name: "tautulli-export", PID: 7, Exe: "/usr/bin/tautulli-exporter"}}}.probe())
	writeYAMLConfig(yamlParams{basedir: dir, ports: portConfig{healthMetrics: port}})
	data, err := os.ReadFile(filepath.Join(dir, "etc", "teamster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "health-collector:") || !strings.Contains(string(data), "metrics_port: 9127") {
		t.Errorf("teamster.yaml does not record the picked port:\n%s", data)
	}
}
