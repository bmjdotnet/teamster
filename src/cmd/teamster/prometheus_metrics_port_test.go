package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/config"
)

// renderedHealthTarget renders prometheus.yaml with the real shipped template
// for a basedir whose teamster.yaml holds yamlBody ("" = no file) and returns
// the teamster_health_collector scrape target.
func renderedHealthTarget(t *testing.T, yamlBody string) string {
	t.Helper()
	basedir := t.TempDir()
	stageSupervisorTemplates(t, basedir)
	if yamlBody != "" {
		if err := os.WriteFile(filepath.Join(basedir, "etc", "teamster.yaml"), []byte(yamlBody), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.DataDir = filepath.Join(basedir, "var")
	if _, err := preparePrometheusConfig(cfg); err != nil {
		t.Fatalf("render: %v", err)
	}
	out, err := os.ReadFile(filepath.Join(basedir, "etc", "prometheus.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	i := strings.Index(s, "teamster_health_collector")
	if i < 0 {
		t.Fatalf("no health collector job in:\n%s", s)
	}
	for _, line := range strings.Split(s[i:], "\n") {
		if strings.Contains(line, "targets:") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("no target line after the job:\n%s", s[i:])
	return ""
}

// The scrape target follows the installer-resolved teamster.yaml value on every
// path: fresh (default), conflict-picked, operator-set, and an explicit env.
func TestPrometheusConfig_HealthTargetFollowsResolvedPort(t *testing.T) {
	t.Setenv("TEAMSTER_HEALTH_METRICS_PORT", "")
	cases := []struct{ name, yaml, want string }{
		{"no teamster.yaml: default", "", "localhost:9126"},
		{"yaml without the key: default", "env: production\n", "localhost:9126"},
		{"installer moved the port off a clash", "env: production\nhealth-collector:\n  metrics_port: 9127\n", "localhost:9127"},
		{"operator-set value", "health-collector:\n  metrics_port: 9300\n", "localhost:9300"},
		{"zero is not a choice", "health-collector:\n  metrics_port: 0\n", "localhost:9126"},
	}
	for _, c := range cases {
		if got := renderedHealthTarget(t, c.yaml); !strings.Contains(got, c.want) {
			t.Errorf("%s: target line %q, want %s", c.name, got, c.want)
		}
	}
	t.Setenv("TEAMSTER_HEALTH_METRICS_PORT", "9400")
	basedir := t.TempDir()
	stageSupervisorTemplates(t, basedir)
	os.WriteFile(filepath.Join(basedir, "etc", "teamster.yaml"), []byte("health-collector:\n  metrics_port: 9127\n"), 0o644)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(basedir, "var")
	if got := resolveHealthMetricsPort(cfg); got != 9400 {
		t.Errorf("explicit env must win over the yaml: %d", got)
	}
}
