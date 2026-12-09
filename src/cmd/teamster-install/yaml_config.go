package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/teamsteryaml"
	"gopkg.in/yaml.v3"
)

// Local aliases onto the shared internal/teamsteryaml package (WP2 —
// extracted so internal/clonetopology can read the exact same schema this
// package writes, instead of a hand-duplicated, drift-prone copy). Aliases,
// not new types, so every existing usage below and in yaml_config_test.go
// compiles unchanged — this is a mechanical refactor, not a behavior change.
type (
	yamlHookd           = teamsteryaml.Hookd
	yamlStore           = teamsteryaml.Store
	yamlService         = teamsteryaml.Service
	yamlOtelcol         = teamsteryaml.Otelcol
	yamlTokenScraper    = teamsteryaml.TokenScraper
	yamlRelay           = teamsteryaml.Relay
	yamlTagConfig       = teamsteryaml.TagConfig
	yamlReviewSweep     = teamsteryaml.ReviewSweep
	yamlMCPScraper      = teamsteryaml.MCPScraper
	yamlMailbox         = teamsteryaml.Mailbox
	yamlHealthCollector = teamsteryaml.HealthCollector
	teamsterYAML        = teamsteryaml.Config
)

// defaultReviewSweepConfig is the inert review-sweep: block written into a
// fresh teamster.yaml (WP3-DESIGN.md §9): Enabled false so a fresh install
// stays a no-op even once the timer is wired, with the other three keys
// pre-populated at their real defaults so an operator's later burn-in flip
// is editing an already-present, already-correct block, not writing one
// from scratch. Matches config.Default().ReviewSweep exactly (internal/
// config/config.go) — keep the two in lock-step.
func defaultReviewSweepConfig() yamlReviewSweep {
	return yamlReviewSweep{
		Enabled:      false,
		OlderThan:    "168h",
		AbandonAfter: "720h",
		Confirm:      false,
	}
}

// defaultMCPScraperConfig is the inert mcp-scraper: block written into a
// fresh teamster.yaml (WP11-TAILER-DESIGN.md §7): Enabled false so a fresh
// install's timer (once wired) stays a no-op until the operator opts in.
// Matches config.Default().MCPScraper exactly — keep the two in lock-step.
func defaultMCPScraperConfig() yamlMCPScraper {
	return yamlMCPScraper{Enabled: false}
}

// defaultMailboxConfig is the mailbox: block written into a fresh
// teamster.yaml. Matches config.Default().Mailbox exactly (600 s, warn) — keep
// the two in lock-step.
func defaultMailboxConfig() yamlMailbox {
	d := config.Default().Mailbox
	return yamlMailbox{PurgeGraceSeconds: d.PurgeGraceSeconds, Enforce: d.Enforce}
}

// defaultTagVocab is the starter work-item tag vocabulary written into a fresh
// teamster.yaml. It is injected ONLY on first install (no prior tags: block);
// operator edits are preserved verbatim on every subsequent upgrade install.
// There is no shipped skel/etc/teamster.yaml — this is the source of the
// default tags: section. Keep field values consistent with the migration seed
// so config reconcile is a no-op, not a fight.
func defaultTagVocab() map[string]yamlTagConfig {
	return map[string]yamlTagConfig{
		"project": {
			Category:    "context",
			Cardinality: "single",
			Description: "The project a work item belongs to.",
		},
		"priority": {
			Category:    "context",
			Cardinality: "single",
			Values:      []string{"p0", "p1", "p2", "p3"},
			Description: "Work-item priority (p0 highest).",
		},
	}
}

// yamlParams bundles the values writeYAMLConfig needs from run().
type yamlParams struct {
	basedir            string
	hookdPort          int
	hookdMode          string
	storeDSN           string
	storeMode          string
	otelcolMode        string
	promMode           string
	grafanaMode        string
	prometheusEndpoint string // --prometheus-endpoint flag value; used to derive health URL hostname
	grafanaEndpoint    string // --grafana-endpoint flag value; used to derive health URL hostname
	relayMode          string
	relayTarget        string
	replPushRemote     string
	env                string
	ports              portConfig
	otelHTTP           int
	otelCodexHTTP      int
	mailboxChannel     string // "on" | "off" | "" (keep the prior mailbox.subscribe/wake values)
}

func writeYAMLConfig(p yamlParams) {
	cfg := buildYAMLConfig(p)

	etcDir := filepath.Join(p.basedir, "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "warning: creating etc dir for teamster.yaml: %v\n", err)
		return
	}

	dest := filepath.Join(etcDir, "teamster.yaml")
	// Merge onto the existing file rather than re-marshaling the struct over
	// it: keys this schema does not model (log_level, the appended backup:
	// block, anything an operator added) must survive an upgrade, while keys
	// it does model come from cfg alone — which is why buildYAMLConfig
	// carries every known prior value forward. A missing file reads as empty
	// and yields a plain fresh-install marshal.
	prior, _ := os.ReadFile(dest)
	out, err := teamsteryaml.MergePreserving(prior, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: marshaling teamster.yaml: %v\n", err)
		return
	}

	// 0600: teamster.yaml carries the store DSN (password) inline as a fallback
	// the CLIs read, so it must be owner-only — same credential-hygiene class as
	// the secrets EnvironmentFile. WriteFile honors the mode only on create, so
	// chmod narrows a pre-existing wider file (e.g. an older 0644 install) back
	// to 0600.
	if err := os.WriteFile(dest, out, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "warning: writing teamster.yaml: %v\n", err)
		return
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "warning: chmod teamster.yaml: %v\n", err)
		return
	}
	dlog("INFO", "teamster-install.yaml", "wrote teamster.yaml", "path", dest)
}

// readExistingYAML loads an already-written teamster.yaml from basedir/etc/teamster.yaml.
// Returns a zero-value struct when the file is absent or unparseable — callers
// treat zero as "no prior value" and fall back to their computed defaults.
func readExistingYAML(basedir string) teamsterYAML {
	dest := filepath.Join(basedir, "etc", "teamster.yaml")
	data, err := os.ReadFile(dest)
	if err != nil {
		return teamsterYAML{}
	}
	var existing teamsterYAML
	if err := yaml.Unmarshal(data, &existing); err != nil {
		return teamsterYAML{}
	}
	return existing
}

// endpointHost extracts the hostname from an endpoint value (http://host:port,
// http://host:port/path, or bare host:port). Returns "localhost" when empty.
func endpointHost(endpoint string) string {
	if endpoint == "" {
		return "localhost"
	}
	v := endpoint
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		v = "http://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" {
		return "localhost"
	}
	return u.Hostname()
}

// strOr returns a if non-empty, else b.
func strOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// intOr returns a if non-zero, else b.
func intOr(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

func buildYAMLConfig(p yamlParams) teamsterYAML {
	// Read the existing yaml so that upgrade installs don't clobber values that
	// weren't explicitly passed as flags (e.g. ports chosen by a prior findFreePort).
	prior := readExistingYAML(p.basedir)

	hookdMode := strOr(p.hookdMode, strOr(prior.Hookd.Mode, "systemd"))
	hookdPort := intOr(p.hookdPort, intOr(prior.Hookd.Port, 9125))

	storeMode := strOr(p.storeMode, strOr(prior.Store.Mode, "managed"))
	storeDSN := strOr(p.storeDSN, prior.Store.DSN)

	otelcolMode := strOr(p.otelcolMode, strOr(prior.Otelcol.Mode, "install"))
	otelGRPC := intOr(p.ports.otelGRPC, intOr(prior.Otelcol.GRPCPort, 4327))
	otelHTTP := intOr(p.otelHTTP, intOr(prior.Otelcol.HTTPPort, 4328))
	otelCodexHTTP := intOr(p.otelCodexHTTP, intOr(prior.Otelcol.CodexHTTPPort, 4329))

	promMode := strOr(p.promMode, strOr(prior.Prometheus.Mode, "install"))
	promPort := intOr(p.ports.prometheus, intOr(prior.Prometheus.Port, 9190))

	grafanaMode := strOr(p.grafanaMode, strOr(prior.Grafana.Mode, "install"))
	grafanaPort := intOr(p.ports.grafana, intOr(prior.Grafana.Port, 3100))

	ccusageMode := strOr(prior.TokenScraper.Mode, "install")

	envLabel := strOr(p.env, strOr(prior.Env, "production"))

	// Relay: preserve prior config on upgrades when flags are absent.
	relayMode := strOr(p.relayMode, prior.Relay.Mode)
	relayTarget := strOr(p.relayTarget, prior.Relay.Target)
	replPushRemote := strOr(p.replPushRemote, prior.Relay.ReplPushRemote)

	// Health URL hostname: when an endpoint flag was explicitly provided, use
	// it; otherwise preserve the hostname from the prior yaml's health URL so
	// an upgrade that doesn't re-specify the endpoint doesn't regress a
	// user-provided hostname to "localhost".
	promHost := endpointHost(p.prometheusEndpoint)
	if p.prometheusEndpoint == "" {
		promHost = strOr(endpointHost(prior.Prometheus.Health), "localhost")
	}
	grafHost := endpointHost(p.grafanaEndpoint)
	if p.grafanaEndpoint == "" {
		grafHost = strOr(endpointHost(prior.Grafana.Health), "localhost")
	}

	// Round-trip the operator's tag vocabulary. readExistingYAML preserves the
	// prior tags: block (the struct now carries it), so an upgrade install never
	// clobbers operator edits. Inject the default vocabulary ONLY on first
	// install (no prior tags:). Without this, every upgrade would silently
	// delete the operator's vocabulary.
	tags := prior.Tags
	if len(tags) == 0 {
		tags = defaultTagVocab()
	}

	// Same preserve-on-upgrade / default-on-first-install pattern as tags
	// above: prior.ReviewSweep is the zero value only when no review-sweep:
	// section has ever been written (defaultReviewSweepConfig's own
	// OlderThan is never empty, so any real prior install fails this check
	// and its values — including an operator's later Confirm:true flip —
	// round-trip untouched).
	reviewSweep := prior.ReviewSweep
	if reviewSweep == (yamlReviewSweep{}) {
		reviewSweep = defaultReviewSweepConfig()
	}

	// Same preserve-on-upgrade / default-on-first-install pattern as
	// reviewSweep above.
	mcpScraper := prior.MCPScraper
	if mcpScraper == (yamlMCPScraper{}) {
		mcpScraper = defaultMCPScraperConfig()
	}

	// Same preserve-on-upgrade / default-on-first-install pattern, per key: an
	// operator's purge_grace_seconds or enforce round-trips; an absent one gets
	// its default.
	mailbox := prior.Mailbox
	if mailbox.PurgeGraceSeconds <= 0 {
		mailbox.PurgeGraceSeconds = defaultMailboxConfig().PurgeGraceSeconds
	}
	if mailbox.Enforce == "" {
		mailbox.Enforce = defaultMailboxConfig().Enforce
	}
	applyMailboxChannel(&mailbox, p.mailboxChannel)

	// clone.forbidden_basedirs is only ever set by hand, so it is carried
	// forward verbatim. It has to be: MergePreserving treats every key the
	// schema knows as authoritative from this struct, so a known value left
	// out here is deleted from the file, not preserved.
	clone := prior.Clone

	// The health-collector's metrics port: the installer's resolved value
	// (which already honours a prior/operator-set one), else whatever the file
	// holds.
	healthCollector := yamlHealthCollector{MetricsPort: intOr(p.ports.healthMetrics, prior.HealthCollector.MetricsPort)}

	return teamsterYAML{
		Hookd: yamlHookd{
			Mode: hookdMode,
			Port: hookdPort,
		},
		Store: yamlStore{
			Mode: storeMode,
			DSN:  storeDSN,
		},
		Prometheus: yamlService{
			Mode:   promMode,
			Port:   promPort,
			Health: fmt.Sprintf("http://%s:%d/-/healthy", promHost, promPort),
		},
		Grafana: yamlService{
			Mode:   grafanaMode,
			Port:   grafanaPort,
			Health: fmt.Sprintf("http://%s:%d/api/health", grafHost, grafanaPort),
		},
		Otelcol: yamlOtelcol{
			Mode:          otelcolMode,
			GRPCPort:      otelGRPC,
			HTTPPort:      otelHTTP,
			CodexHTTPPort: otelCodexHTTP,
		},
		TokenScraper: yamlTokenScraper{
			Mode: ccusageMode,
		},
		Relay: yamlRelay{
			Mode:           relayMode,
			Target:         relayTarget,
			ReplPushRemote: replPushRemote,
		},
		Env:         envLabel,
		Tags:        tags,
		Clone:       clone,
		ReviewSweep: reviewSweep,
		MCPScraper:  mcpScraper,
		Mailbox:     mailbox,

		HealthCollector: healthCollector,
	}
}

// applyMailboxChannel materializes --mailbox-channel into the two keys hookd
// reads: mailbox.subscribe.enabled (the channel itself) and mailbox.wake.mod
// (routing mail through it). Unset keeps whatever the file already holds,
// including a hand-set value and the operator's other mailbox.wake keys, which
// ride along untouched because only these two are modeled. The blocks are
// created only when a value is being set, so a plain install does not grow
// empty wake:/subscribe: sections.
func applyMailboxChannel(m *yamlMailbox, choice string) {
	if choice == "" {
		return
	}
	on := choice == "on"
	if m.Subscribe == nil {
		m.Subscribe = &teamsteryaml.MailboxSubscribe{}
	}
	if m.Wake == nil {
		m.Wake = &teamsteryaml.MailboxWake{}
	}
	m.Subscribe.Enabled = &on
	wakeMod := on
	m.Wake.Mod = &wakeMod
}
