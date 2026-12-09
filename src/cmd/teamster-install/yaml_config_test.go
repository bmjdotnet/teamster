package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/teamsteryaml"
	"gopkg.in/yaml.v3"
)

// writePriorYAML writes a teamster.yaml into basedir/etc so buildYAMLConfig's
// readExistingYAML picks it up as the prior config.
func writePriorYAML(t *testing.T, basedir string, prior teamsterYAML) {
	t.Helper()
	etcDir := filepath.Join(basedir, "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		t.Fatalf("mkdir etc: %v", err)
	}
	out, err := yaml.Marshal(prior)
	if err != nil {
		t.Fatalf("marshal prior: %v", err)
	}
	if err := os.WriteFile(filepath.Join(etcDir, "teamster.yaml"), out, 0o644); err != nil {
		t.Fatalf("write prior: %v", err)
	}
}

// TestBuildYAMLConfig_PreservesOperatorTags is the golden round-trip test
// (Stream A test #9, red-team S1/S2). A prior tags: block with FULLY POPULATED
// fields must survive buildYAMLConfig UNCHANGED — the installer must never
// clobber the operator's vocabulary on an upgrade install.
func TestBuildYAMLConfig_PreservesOperatorTags(t *testing.T) {
	basedir := t.TempDir()

	// A fully-populated, hand-edited operator vocabulary: every yamlTagConfig
	// field exercised, plus a custom key the installer has no built-in notion
	// of. If any field drifts or is dropped, the assertion below fails.
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		Tags: map[string]yamlTagConfig{
			"project": {
				Category:    "context",
				Cardinality: "single",
				Values:      []string{}, // create-on-apply: explicit empty, no values
				Description: "operator-edited project description",
			},
			"priority": {
				Category:    "context",
				Cardinality: "single",
				Values:      []string{"p0", "p1", "p2", "p3", "p4"}, // operator added p4
				Description: "operator-edited priority",
			},
			"customkey": {
				Category:    "context",
				Cardinality: "multi",
				Values:      []string{"alpha", "beta"},
				Description: "a key the installer does not ship by default",
			},
		},
	})

	// The faithful round-trip invariant: buildYAMLConfig must return exactly what
	// re-reading the prior file yields. We compare against readExistingYAML (not
	// the in-memory literal) so the test asserts true preservation and is not
	// tripped by yaml.v3's nil-vs-empty-slice normalization on the disk hop.
	priorTags := readExistingYAML(basedir).Tags
	if len(priorTags) != 3 {
		t.Fatalf("prior fixture did not round-trip to disk: got %d keys", len(priorTags))
	}

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if !reflect.DeepEqual(got.Tags, priorTags) {
		t.Errorf("buildYAMLConfig clobbered operator tags:\n got  %#v\n want %#v", got.Tags, priorTags)
	}

	// Assert FULL per-field equality (not merely "non-empty survives"): every
	// field of every key must round-trip, including the custom key.
	for key, want := range priorTags {
		g, ok := got.Tags[key]
		if !ok {
			t.Errorf("tag key %q dropped", key)
			continue
		}
		if g.Category != want.Category {
			t.Errorf("tag %q category = %q; want %q", key, g.Category, want.Category)
		}
		if g.Cardinality != want.Cardinality {
			t.Errorf("tag %q cardinality = %q; want %q", key, g.Cardinality, want.Cardinality)
		}
		if !reflect.DeepEqual(g.Values, want.Values) {
			t.Errorf("tag %q values = %v; want %v", key, g.Values, want.Values)
		}
		if g.Description != want.Description {
			t.Errorf("tag %q description = %q; want %q", key, g.Description, want.Description)
		}
	}
}

// TestBuildYAMLConfig_FirstInstallInjectsDefaultVocab verifies that a fresh
// install (no prior tags:) gets the shipped defaultTagVocab() block.
func TestBuildYAMLConfig_FirstInstallInjectsDefaultVocab(t *testing.T) {
	basedir := t.TempDir() // no teamster.yaml exists

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	want := defaultTagVocab()
	if !reflect.DeepEqual(got.Tags, want) {
		t.Errorf("first install did not inject default vocab:\n got  %#v\n want %#v", got.Tags, want)
	}
	// Sanity: the declared starter keys are present and single-value.
	for _, key := range []string{"project", "priority"} {
		tc, ok := got.Tags[key]
		if !ok {
			t.Fatalf("default vocab missing key %q", key)
		}
		if tc.Cardinality != "single" {
			t.Errorf("default %q cardinality = %q; want single", key, tc.Cardinality)
		}
	}
}

// TestBuildYAMLConfig_EmptyPriorTagsGetsDefault verifies that a prior config
// present but with an EMPTY tags: block (e.g. operator deleted every key, or a
// pre-tags-era yaml) is treated as first-install for vocabulary: the default
// block is injected rather than persisting an empty map.
func TestBuildYAMLConfig_EmptyPriorTagsGetsDefault(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		// Tags: nil — simulates a pre-tags-era teamster.yaml.
	})

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if !reflect.DeepEqual(got.Tags, defaultTagVocab()) {
		t.Errorf("empty prior tags not backfilled with default vocab:\n got  %#v", got.Tags)
	}
}

// TestWriteReadRoundTrip is the end-to-end silent-data-loss guard (S1): it
// drives the real writeYAMLConfig (marshal → WriteFile, truncating) and then
// re-reads, proving an operator's custom tags: block survives a full
// write→read cycle. This is the cycle that an upgrade install performs.
func TestWriteReadRoundTrip(t *testing.T) {
	basedir := t.TempDir()

	writePriorYAML(t, basedir, teamsterYAML{Tags: map[string]yamlTagConfig{
		"project": {Category: "context", Cardinality: "single", Values: []string{}, Description: "p"},
		"customkey": {
			Category:    "context",
			Cardinality: "multi",
			Values:      []string{"alpha", "beta"},
			Description: "operator key",
		},
	}})

	// The disk-normalized prior is the invariant we must preserve across the
	// upgrade-install write→read cycle.
	priorTags := readExistingYAML(basedir).Tags

	// Simulate the upgrade install: re-marshal and overwrite teamster.yaml.
	writeYAMLConfig(yamlParams{basedir: basedir})

	got := readExistingYAML(basedir)
	if !reflect.DeepEqual(got.Tags, priorTags) {
		t.Errorf("write→read cycle clobbered operator tags:\n got  %#v\n want %#v", got.Tags, priorTags)
	}
}

// TestBuildYAMLConfig_PreservesRelayOnUpgrade verifies that relay config
// persists across upgrade installs when no relay flags are re-specified.
func TestBuildYAMLConfig_PreservesRelayOnUpgrade(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		Relay: yamlRelay{
			Mode:           "install",
			Target:         "http://replica:9125/event",
			ReplPushRemote: "user@replica",
		},
	})

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if got.Relay.Mode != "install" {
		t.Errorf("relay mode = %q; want install", got.Relay.Mode)
	}
	if got.Relay.Target != "http://replica:9125/event" {
		t.Errorf("relay target = %q; want http://replica:9125/event", got.Relay.Target)
	}
	if got.Relay.ReplPushRemote != "user@replica" {
		t.Errorf("repl_push_remote = %q; want user@replica", got.Relay.ReplPushRemote)
	}
}

// TestBuildYAMLConfig_RelayFlagsOverridePrior verifies that explicit relay
// flags take precedence over prior yaml values.
func TestBuildYAMLConfig_RelayFlagsOverridePrior(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		Relay: yamlRelay{
			Mode:           "install",
			Target:         "http://old-host:9125/event",
			ReplPushRemote: "user@old-host",
		},
	})

	got := buildYAMLConfig(yamlParams{
		basedir:        basedir,
		relayMode:      "install",
		relayTarget:    "http://new-host:9125/event",
		replPushRemote: "user@new-host",
	})

	if got.Relay.Target != "http://new-host:9125/event" {
		t.Errorf("relay target = %q; want http://new-host:9125/event", got.Relay.Target)
	}
	if got.Relay.ReplPushRemote != "user@new-host" {
		t.Errorf("repl_push_remote = %q; want user@new-host", got.Relay.ReplPushRemote)
	}
}

// TestBuildYAMLConfig_PreservesReviewSweepNotifyHookdOnUpgrade guards the
// gap the lead's finding named (2026-09-02): NotifyHookd was originally
// omitted from teamsteryaml.ReviewSweep entirely, so an operator's explicit
// `notify_hookd: false` hand-edit was silently dropped on the very next
// upgrade install — buildYAMLConfig's `reviewSweep := prior.ReviewSweep`
// line can only preserve a field the Go struct actually has.
func TestBuildYAMLConfig_PreservesReviewSweepNotifyHookdOnUpgrade(t *testing.T) {
	basedir := t.TempDir()
	notifyOff := false
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		ReviewSweep: yamlReviewSweep{
			Enabled:      true,
			OlderThan:    "168h",
			AbandonAfter: "720h",
			Confirm:      true,
			NotifyHookd:  &notifyOff,
		},
	})

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if got.ReviewSweep.NotifyHookd == nil {
		t.Fatal("ReviewSweep.NotifyHookd = nil after upgrade; want the prior explicit false to survive")
	}
	if *got.ReviewSweep.NotifyHookd != false {
		t.Errorf("ReviewSweep.NotifyHookd = %v; want false (preserved from prior yaml)", *got.ReviewSweep.NotifyHookd)
	}
	// The other three fields must survive the same upgrade untouched —
	// proves this is a whole-struct preserve, not a field picked out
	// specially for NotifyHookd alone.
	if !got.ReviewSweep.Enabled || !got.ReviewSweep.Confirm {
		t.Errorf("ReviewSweep = %+v; want Enabled/Confirm both preserved true", got.ReviewSweep)
	}
}

// TestBuildYAMLConfig_FreshInstallReviewSweepNotifyHookdAbsent verifies a
// fresh install (no prior teamster.yaml) leaves NotifyHookd nil — absent,
// not an explicit true — matching config.Default()'s "true when the key is
// absent" semantics and keeping the written file free of a redundant
// `notify_hookd: null` line (omitempty).
func TestBuildYAMLConfig_FreshInstallReviewSweepNotifyHookdAbsent(t *testing.T) {
	basedir := t.TempDir()

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if got.ReviewSweep.NotifyHookd != nil {
		t.Errorf("fresh install ReviewSweep.NotifyHookd = %v; want nil (absent)", *got.ReviewSweep.NotifyHookd)
	}
}

// TestBuildYAMLConfig_PreservesMCPScraperEnabledOnUpgrade verifies that an
// operator's mcp-scraper.enabled: true survives an upgrade install with no
// flags re-specified — same preserve-on-upgrade contract as ReviewSweep.
func TestBuildYAMLConfig_PreservesMCPScraperEnabledOnUpgrade(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd:      yamlHookd{Mode: "systemd", Port: 9125},
		MCPScraper: yamlMCPScraper{Enabled: true},
	})

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if !got.MCPScraper.Enabled {
		t.Errorf("MCPScraper.Enabled = %v after upgrade; want true (preserved from prior yaml)", got.MCPScraper.Enabled)
	}
}

// TestBuildYAMLConfig_FreshInstallMCPScraperDisabled verifies a fresh
// install (no prior teamster.yaml) writes the inert mcp-scraper: block
// (Enabled false) — a fresh install must never enable a timer without the
// operator opting in first.
func TestBuildYAMLConfig_FreshInstallMCPScraperDisabled(t *testing.T) {
	basedir := t.TempDir()

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if got.MCPScraper.Enabled {
		t.Errorf("fresh install MCPScraper.Enabled = %v; want false", got.MCPScraper.Enabled)
	}
}

// TestBuildYAMLConfig_PreservesHealthHostnameOnUpgrade verifies that an upgrade
// install without --prometheus-endpoint / --grafana-endpoint preserves the
// hostname from the prior yaml's health URLs, not regressing to "localhost".
func TestBuildYAMLConfig_PreservesHealthHostnameOnUpgrade(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		Prometheus: yamlService{
			Mode:   "external",
			Port:   9090,
			Health: "http://hub-host:9090/-/healthy",
		},
		Grafana: yamlService{
			Mode:   "external",
			Port:   3000,
			Health: "http://hub-host:3000/api/health",
		},
	})

	got := buildYAMLConfig(yamlParams{basedir: basedir})

	if got.Prometheus.Health != "http://hub-host:9090/-/healthy" {
		t.Errorf("prometheus health = %q; want http://hub-host:9090/-/healthy", got.Prometheus.Health)
	}
	if got.Grafana.Health != "http://hub-host:3000/api/health" {
		t.Errorf("grafana health = %q; want http://hub-host:3000/api/health", got.Grafana.Health)
	}
}

// TestBuildYAMLConfig_ExplicitEndpointOverridesHostname verifies that when
// --prometheus-endpoint or --grafana-endpoint is explicitly provided, its
// hostname takes precedence over any prior yaml health URL.
func TestBuildYAMLConfig_ExplicitEndpointOverridesHostname(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		Prometheus: yamlService{
			Mode:   "external",
			Port:   9090,
			Health: "http://old-host:9090/-/healthy",
		},
	})

	got := buildYAMLConfig(yamlParams{
		basedir:            basedir,
		prometheusEndpoint: "http://new-host:9090",
	})

	if got.Prometheus.Health != "http://new-host:9090/-/healthy" {
		t.Errorf("prometheus health = %q; want http://new-host:9090/-/healthy", got.Prometheus.Health)
	}
}

// TestWriteYAMLConfigPerms0600 proves teamster.yaml is written owner-only (0600)
// — it carries the store DSN inline as a CLI fallback, same credential-hygiene
// class as the secrets EnvironmentFile. Also proves a re-install narrows a
// pre-existing world-readable (0644) file back to 0600.
func TestWriteYAMLConfigPerms0600(t *testing.T) {
	basedir := t.TempDir()
	dest := filepath.Join(basedir, "etc", "teamster.yaml")

	// Fresh write.
	writeYAMLConfig(yamlParams{basedir: basedir, storeDSN: fakeDSN})
	if mode := fileMode(t, dest); mode != 0o600 {
		t.Fatalf("fresh teamster.yaml perms = %o, want 600", mode)
	}

	// writePriorYAML writes at 0644; the re-install must narrow it to 0600.
	if err := os.Chmod(dest, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	writeYAMLConfig(yamlParams{basedir: basedir, storeDSN: fakeDSN})
	if mode := fileMode(t, dest); mode != 0o600 {
		t.Fatalf("re-install teamster.yaml perms = %o, want 600 (must narrow, not widen)", mode)
	}
}

// TestWriteYAMLConfig_UpgradePreservesMailboxSection is the round trip through
// the real on-disk path: an operator-edited `mailbox:` block (appended by hand
// to teamster.yaml) must survive writeYAMLConfig's read-merge-marshal, which
// used to drop it because the schema had no Mailbox field.
func TestWriteYAMLConfig_UpgradePreservesMailboxSection(t *testing.T) {
	basedir := t.TempDir()
	etc := filepath.Join(basedir, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	prior := "hookd:\n  mode: systemd\n  port: 9125\nenv: production\nmailbox:\n  purge_grace_seconds: 20\n"
	if err := os.WriteFile(filepath.Join(etc, "teamster.yaml"), []byte(prior), 0o600); err != nil {
		t.Fatal(err)
	}

	writeYAMLConfig(yamlParams{basedir: basedir})

	raw, err := os.ReadFile(filepath.Join(etc, "teamster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var got teamsterYAML
	if err := yaml.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Mailbox.PurgeGraceSeconds != 20 {
		t.Fatalf("mailbox.purge_grace_seconds = %d after upgrade, want 20\n%s", got.Mailbox.PurgeGraceSeconds, raw)
	}
}

// TestBuildYAMLConfig_FreshInstallMailboxDefaults verifies a fresh install
// writes the default 600 s grace, matching config.Default().
func TestBuildYAMLConfig_FreshInstallMailboxDefaults(t *testing.T) {
	got := buildYAMLConfig(yamlParams{basedir: t.TempDir()})
	if got.Mailbox.PurgeGraceSeconds != config.Default().Mailbox.PurgeGraceSeconds {
		t.Errorf("fresh install mailbox.purge_grace_seconds = %d, want %d",
			got.Mailbox.PurgeGraceSeconds, config.Default().Mailbox.PurgeGraceSeconds)
	}
}

// TestWriteYAMLConfig_MailboxEnforce: a fresh install writes enforce: warn; an
// operator's enforce: off survives an upgrade even when the block lacks
// purge_grace_seconds, and a block that predates enforce gains the default
// without losing its purge value.
func TestWriteYAMLConfig_MailboxEnforce(t *testing.T) {
	if got := buildYAMLConfig(yamlParams{basedir: t.TempDir()}); got.Mailbox.Enforce != config.MailboxEnforceWarn {
		t.Errorf("fresh install mailbox.enforce = %q, want warn", got.Mailbox.Enforce)
	}
	for _, c := range []struct {
		prior   string
		purge   int
		enforce string
	}{
		{"mailbox:\n  enforce: \"off\"\n", 600, "off"},
		{"mailbox:\n  purge_grace_seconds: 20\n", 20, "warn"},
	} {
		basedir := t.TempDir()
		etc := filepath.Join(basedir, "etc")
		if err := os.MkdirAll(etc, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(etc, "teamster.yaml"), []byte("env: production\n"+c.prior), 0o600); err != nil {
			t.Fatal(err)
		}
		writeYAMLConfig(yamlParams{basedir: basedir})
		raw, err := os.ReadFile(filepath.Join(etc, "teamster.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var got teamsterYAML
		if err := yaml.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Mailbox.PurgeGraceSeconds != c.purge || got.Mailbox.Enforce != c.enforce {
			t.Errorf("prior %q: mailbox = %+v, want purge %d enforce %q\n%s", c.prior, got.Mailbox, c.purge, c.enforce, raw)
		}
	}
}

// TestWriteYAMLConfig_UpgradePreservesUnknownKeysAndComments is the general
// form of the mailbox-section test above: anything the teamsteryaml schema
// does not model — an unknown top-level key, an unknown nested key under a
// known section, an appended backup: block, and the operator's comments —
// must survive an upgrade install, while the known values the installer
// computes still land.
func TestWriteYAMLConfig_UpgradePreservesUnknownKeysAndComments(t *testing.T) {
	basedir := t.TempDir()
	etc := filepath.Join(basedir, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	prior := `# tuned by hand on this host
hookd:
    mode: systemd
    port: 9125 # keep: other hosts point here
    trace_requests: true
store:
    mode: managed
    dsn: u:p@tcp(db:3306)/teamster
env: production
log_level: debug
mailbox:
    purge_grace_seconds: 20
backup:
    backup_dir: /srv/backups
    schedule: 6h
`
	path := filepath.Join(etc, "teamster.yaml")
	if err := os.WriteFile(path, []byte(prior), 0o600); err != nil {
		t.Fatal(err)
	}

	writeYAMLConfig(yamlParams{basedir: basedir, hookdPort: 9200, env: "staging"})

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	var doc map[string]interface{}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("rewritten teamster.yaml is not valid yaml: %v\n%s", err, out)
	}

	if doc["log_level"] != "debug" {
		t.Errorf("unknown top-level key log_level dropped: %v\n%s", doc["log_level"], out)
	}
	if backup, _ := doc["backup"].(map[string]interface{}); backup["schedule"] != "6h" {
		t.Errorf("appended backup: block dropped or altered: %v\n%s", doc["backup"], out)
	}
	hookd := doc["hookd"].(map[string]interface{})
	if hookd["trace_requests"] != true {
		t.Errorf("unknown nested key hookd.trace_requests dropped: %v\n%s", hookd, out)
	}
	if hookd["port"] != 9200 {
		t.Errorf("hookd.port = %v, want the flag value 9200\n%s", hookd["port"], out)
	}
	if doc["env"] != "staging" {
		t.Errorf("env = %v, want the flag value staging\n%s", doc["env"], out)
	}
	if mb, _ := doc["mailbox"].(map[string]interface{}); mb["purge_grace_seconds"] != 20 {
		t.Errorf("mailbox.purge_grace_seconds = %v, want 20 (8e8cf92 behaviour)\n%s", mb["purge_grace_seconds"], out)
	}
	for _, c := range []string{"# tuned by hand on this host", "# keep: other hosts point here"} {
		if !strings.Contains(out, c) {
			t.Errorf("comment %q lost\n%s", c, out)
		}
	}
	if strings.Index(out, "hookd:") > strings.Index(out, "store:") {
		t.Errorf("prior section order not kept\n%s", out)
	}

	// The runtime loader must still read the result.
	var typed teamsterYAML
	if err := yaml.Unmarshal(raw, &typed); err != nil {
		t.Fatalf("typed re-read failed: %v\n%s", err, out)
	}
	if typed.Hookd.Port != 9200 || typed.Env != "staging" || typed.Store.DSN != "u:p@tcp(db:3306)/teamster" {
		t.Errorf("typed re-read = %+v", typed)
	}
}

// TestWriteYAMLConfig_FreshInstallStillWritesFullSchema guards the fresh path:
// with no prior file the merge degenerates to the plain marshal.
func TestWriteYAMLConfig_FreshInstallStillWritesFullSchema(t *testing.T) {
	basedir := t.TempDir()
	writeYAMLConfig(yamlParams{basedir: basedir})
	raw, err := os.ReadFile(filepath.Join(basedir, "etc", "teamster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var typed teamsterYAML
	if err := yaml.Unmarshal(raw, &typed); err != nil {
		t.Fatal(err)
	}
	if typed.Hookd.Port != 9125 || typed.Mailbox.PurgeGraceSeconds != 600 || len(typed.Tags) == 0 {
		t.Errorf("fresh install schema incomplete: %+v", typed)
	}
}

// TestWriteYAMLConfig_UpgradeKeepsHandSetKnownKeys: known keys are
// authoritative from the struct the installer builds, so a known value the
// operator set by hand and no flag touches must be carried forward by
// buildYAMLConfig or the merge would delete it. clone.forbidden_basedirs is
// the one section that was previously read but never written back.
func TestWriteYAMLConfig_UpgradeKeepsHandSetKnownKeys(t *testing.T) {
	basedir := t.TempDir()
	etc := filepath.Join(basedir, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	prior := `hookd:
    mode: supervisor
    port: 9311
store:
    mode: external
    dsn: u:p@tcp(db:3306)/teamster
relay:
    mode: install
    target: http://hub:9125/event
    repl_push_remote: admin@replica
env: staging
clone:
    forbidden_basedirs:
        - /mnt/shared
        - /srv/shared
review-sweep:
    enabled: true
    older_than: 24h
    abandon_after: 48h
    confirm: true
    notify_hookd: false
mailbox:
    purge_grace_seconds: 20
`
	path := filepath.Join(etc, "teamster.yaml")
	if err := os.WriteFile(path, []byte(prior), 0o600); err != nil {
		t.Fatal(err)
	}

	writeYAMLConfig(yamlParams{basedir: basedir})

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got teamsterYAML
	if err := yaml.Unmarshal(raw, &got); err != nil {
		t.Fatalf("re-read: %v\n%s", err, raw)
	}
	if !reflect.DeepEqual(got.Clone.ForbiddenBasedirs, []string{"/mnt/shared", "/srv/shared"}) {
		t.Errorf("clone.forbidden_basedirs = %v, want the hand-set list\n%s", got.Clone.ForbiddenBasedirs, raw)
	}
	if got.Relay != (yamlRelay{Mode: "install", Target: "http://hub:9125/event", ReplPushRemote: "admin@replica"}) {
		t.Errorf("relay = %+v, want the prior values\n%s", got.Relay, raw)
	}
	if got.Hookd != (yamlHookd{Mode: "supervisor", Port: 9311}) || got.Store.Mode != "external" || got.Env != "staging" {
		t.Errorf("hand-set service values not carried: hookd=%+v store=%+v env=%q", got.Hookd, got.Store, got.Env)
	}
	if got.ReviewSweep.NotifyHookd == nil || *got.ReviewSweep.NotifyHookd || !got.ReviewSweep.Confirm {
		t.Errorf("review-sweep = %+v, want the hand-set values incl. notify_hookd: false", got.ReviewSweep)
	}
	if got.Mailbox.PurgeGraceSeconds != 20 {
		t.Errorf("mailbox.purge_grace_seconds = %d", got.Mailbox.PurgeGraceSeconds)
	}
}

// TestWriteYAMLConfig_FlagOverridesHandSetKnownKey: when a flag IS passed the
// typed value wins over the prior file, which is the authority rule from the
// other side.
func TestWriteYAMLConfig_FlagOverridesHandSetKnownKey(t *testing.T) {
	basedir := t.TempDir()
	etc := filepath.Join(basedir, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	prior := "hookd:\n    mode: supervisor\n    port: 9311\nrelay:\n    mode: install\n    target: http://old:9125/event\n"
	path := filepath.Join(etc, "teamster.yaml")
	if err := os.WriteFile(path, []byte(prior), 0o600); err != nil {
		t.Fatal(err)
	}

	writeYAMLConfig(yamlParams{basedir: basedir, hookdMode: "systemd", relayTarget: "http://new:9125/event"})

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got teamsterYAML
	if err := yaml.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Hookd.Mode != "systemd" || got.Hookd.Port != 9311 {
		t.Errorf("hookd = %+v, want mode from the flag and port from the prior file", got.Hookd)
	}
	if got.Relay.Target != "http://new:9125/event" {
		t.Errorf("relay.target = %q, want the flag value", got.Relay.Target)
	}
}

// TestBuildYAMLConfig_CarriesCloneForbiddenBasedirsOnUpgrade names the bug the
// known-key rule exposed: buildYAMLConfig read clone.forbidden_basedirs into
// prior but never wrote it back, so every upgrade dropped the operator's
// list. It must round-trip like every other known section.
func TestBuildYAMLConfig_CarriesCloneForbiddenBasedirsOnUpgrade(t *testing.T) {
	basedir := t.TempDir()
	writePriorYAML(t, basedir, teamsterYAML{
		Hookd: yamlHookd{Mode: "systemd", Port: 9125},
		Clone: teamsteryaml.Clone{ForbiddenBasedirs: []string{"/mnt/shared", "/srv/shared"}},
	})
	got := buildYAMLConfig(yamlParams{basedir: basedir})
	if !reflect.DeepEqual(got.Clone.ForbiddenBasedirs, []string{"/mnt/shared", "/srv/shared"}) {
		t.Fatalf("clone.forbidden_basedirs = %v after upgrade, want the prior list", got.Clone.ForbiddenBasedirs)
	}
	if fresh := buildYAMLConfig(yamlParams{basedir: t.TempDir()}); len(fresh.Clone.ForbiddenBasedirs) != 0 {
		t.Errorf("fresh install should not invent forbidden_basedirs: %v", fresh.Clone.ForbiddenBasedirs)
	}
}
