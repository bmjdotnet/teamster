// Package teamsteryaml is the shared schema for teamster.yaml — the
// service-topology receipt teamster-install writes at install time and
// internal/clonetopology reads at clone time. Extracted from
// cmd/teamster-install/yaml_config.go (WP2) so both sides compile against
// the same real types instead of a hand-duplicated, drift-prone copy.
package teamsteryaml

// Hookd is the hookd service's teamster.yaml section.
type Hookd struct {
	Mode string `yaml:"mode"`
	Port int    `yaml:"port"`
}

// Store is the MySQL/MariaDB store's teamster.yaml section.
type Store struct {
	Mode string `yaml:"mode"`
	DSN  string `yaml:"dsn"`
}

// Service is the shared shape for prometheus/grafana's teamster.yaml sections.
type Service struct {
	Mode   string `yaml:"mode"`
	Port   int    `yaml:"port"`
	Health string `yaml:"health,omitempty"`
}

// Otelcol is the otelcol service's teamster.yaml section.
type Otelcol struct {
	Mode     string `yaml:"mode"`
	GRPCPort int    `yaml:"grpc_port"`
	HTTPPort int    `yaml:"http_port"`
	// CodexHTTPPort is the dedicated otlp/http receiver instance Codex's
	// [otel] export points at — never shared with HTTPPort, see
	// internal/codexconfig/otel.go's OtelSpec.MetricsEndpoint doc comment.
	CodexHTTPPort int `yaml:"codex_http_port"`
}

// TokenScraper is the token-scraper's teamster.yaml section.
type TokenScraper struct {
	Mode string `yaml:"mode"`
}

// Relay is the hub→replica relay's teamster.yaml section — dropped
// unconditionally by clonetopology.Translate (R1/I2), never remapped.
type Relay struct {
	Mode           string `yaml:"mode"`
	Target         string `yaml:"target,omitempty"`
	ReplPushRemote string `yaml:"repl_push_remote,omitempty"`
}

// ReviewSweep is the nightly WMS review-sweep's teamster.yaml section
// (WP3-DESIGN.md §8/§9, Operator Decision 4). Written inert on a fresh
// install (Enabled false) so the operator's later burn-in flip is a
// one-line edit of an already-documented, already-commented block instead
// of a hand-written one — Durations are strings ("168h"/"720h"), matching
// the CLI flags' own syntax, not raw nanoseconds.
type ReviewSweep struct {
	Enabled      bool   `yaml:"enabled"`
	OlderThan    string `yaml:"older_than"`
	AbandonAfter string `yaml:"abandon_after"`
	Confirm      bool   `yaml:"confirm"`
	// NotifyHookd was omitted from this struct entirely in the original
	// delivery (a deliberate but wrong call — @parker's reasoning was that
	// Enabled:false already makes a fresh install inert, so the field
	// wasn't needed in the auto-written block). The real bug that omission
	// caused: this struct is also what an UPGRADE install parses back off
	// disk (cmd/teamster-install/yaml_config.go's buildYAMLConfig,
	// `reviewSweep := prior.ReviewSweep`) to preserve an operator's prior
	// edits — with the field entirely absent from the Go type, a human who
	// hand-set `notify_hookd: false` in teamster.yaml had that edit
	// silently dropped on the next upgrade, since nothing in this package
	// could parse or carry it forward (lead's finding, 2026-09-02). A
	// pointer, matching internal/config/yaml.go's ReviewSweepFileConfig
	// exactly, so nil (absent, the fresh-install default) round-trips
	// distinguishably from an explicit false — omitempty keeps a fresh
	// install's file free of a redundant `notify_hookd: null` line.
	NotifyHookd *bool `yaml:"notify_hookd,omitempty"`
}

// MCPScraper is the mcp-scraper tailer's teamster.yaml section
// (WP11-TAILER-DESIGN.md §7). One field, unlike ReviewSweep: mcp-scraper
// only ever appends ledger rows on a fixed systemd-timer cadence, with no
// destructive mode or dry-run distinction to gate a second way.
type MCPScraper struct {
	Enabled bool `yaml:"enabled"`
}

// Mailbox is the agent mailbox's teamster.yaml section. Field names and yaml
// tags MUST stay identical to config.MailboxFileConfig
// (src/internal/config/yaml.go) or an installer upgrade drops the operator's
// value: this struct is what the installer parses back off disk and
// re-marshals.
type Mailbox struct {
	PurgeGraceSeconds int               `yaml:"purge_grace_seconds"`
	Enforce           string            `yaml:"enforce"`
	Wake              *MailboxWake      `yaml:"wake,omitempty"`
	Subscribe         *MailboxSubscribe `yaml:"subscribe,omitempty"`
}

// MailboxWake models only the one key the installer owns, mailbox.wake.mod
// (the other mailbox.wake keys are the operator's and are left where they are
// by MergePreserving). A nil pointer means the file had no wake: block, and
// none is written. The names and tags match config.MailboxWakeFileConfig.
type MailboxWake struct {
	Mod *bool `yaml:"mod,omitempty"`
}

// MailboxSubscribe models only mailbox.subscribe.enabled, for the same
// reason. The names and tags match config.MailboxSubscribeFileConfig.
type MailboxSubscribe struct {
	Enabled *bool `yaml:"enabled,omitempty"`
}

// Clone is the `teamster clone`'s teamster.yaml section — I5's forbidden
// basedir prefixes, operator-configured rather than hardcoded, since which
// mounts are shared between a source and its clone targets is a deployment
// fact, not a constant.
// HealthCollector is the health-collector service's installer-chosen settings.
// MetricsPort is the Prometheus /metrics port the unit serves (--metrics-addr)
// and the scrape target prometheus.yaml points at; 0/absent means "not chosen
// yet" (the installer then picks and records one).
type HealthCollector struct {
	MetricsPort int `yaml:"metrics_port,omitempty"`
}

type Clone struct {
	ForbiddenBasedirs []string `yaml:"forbidden_basedirs,omitempty"`
}

// TagConfig declares one key in the work-item tag vocabulary. Field names
// and yaml tags MUST stay identical to config.TagConfig
// (src/internal/config/yaml.go) or the installer round-trip drifts lossy:
// the runtime read-side reconciles from config.TagConfig, the installer
// preserves it through this struct. Keep the two in lock-step.
type TagConfig struct {
	Category       string   `yaml:"category"`    // "context" | "lifecycle"
	Cardinality    string   `yaml:"cardinality"` // "single" | "multi"
	Values         []string `yaml:"values"`      // explicit value list; empty for create-on-apply keys
	Description    string   `yaml:"description"`
	Scope          string   `yaml:"scope"`           // "outcome" | "workunit" | ""
	ExclusionGroup string   `yaml:"exclusion_group"` // mutual exclusion group slug
	AutoExtract    string   `yaml:"auto_extract"`    // "git" | "env" | ""
	Interview      string   `yaml:"interview"`       // "propose" | "auto" | "skip"
}

// Config is the full teamster.yaml schema — the source instance's
// service-topology receipt clonetopology.Translate reads to produce a
// target flag set.
type Config struct {
	Hookd           Hookd                `yaml:"hookd"`
	Store           Store                `yaml:"store"`
	Prometheus      Service              `yaml:"prometheus"`
	Grafana         Service              `yaml:"grafana"`
	Otelcol         Otelcol              `yaml:"otelcol"`
	TokenScraper    TokenScraper         `yaml:"token-scraper"`
	Relay           Relay                `yaml:"relay,omitempty"`
	Env             string               `yaml:"env"`
	Tags            map[string]TagConfig `yaml:"tags,omitempty"`
	Clone           Clone                `yaml:"clone,omitempty"`
	ReviewSweep     ReviewSweep          `yaml:"review-sweep"`
	MCPScraper      MCPScraper           `yaml:"mcp-scraper"`
	Mailbox         Mailbox              `yaml:"mailbox"`
	HealthCollector HealthCollector      `yaml:"health-collector"`
}
