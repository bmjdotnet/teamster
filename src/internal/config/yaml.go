package config

import (
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// ServiceConfig describes a single service in the yaml config file.
type ServiceConfig struct {
	Mode   string `yaml:"mode"` // "systemd" | "supervisor" | "install" | "external" | "managed" | "none"
	Port   int    `yaml:"port"`
	Health string `yaml:"health"` // HTTP health URL (optional)
	DSN    string `yaml:"dsn"`    // for store only
}

// TagConfig declares one key in the work-item tag vocabulary. The yaml `tags:`
// section is a map of tag_key → TagConfig; it is reconciled into the WMS seed
// vocabulary at store open (see wms.TagSpec / ReconcileVocabulary). Field names
// and yaml tags MUST stay identical to the installer's yamlTagConfig
// (src/cmd/teamster-install/yaml_config.go) or the installer round-trip drifts.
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

// ReviewSweepFileConfig is the yaml `review-sweep:` section —
// WP3-DESIGN.md §8/§9, Operator Decision 4: read at the START of every
// `teamster wms review-sweep` run, not baked into the systemd unit at
// install time, so flipping Confirm after burn-in is a one-line edit that
// takes effect on the next scheduled run. Durations are strings (e.g.
// "168h"), matching the CLI flags' own syntax, not raw nanoseconds — an
// operator's hand-edit round-trips the same units the command accepts.
type ReviewSweepFileConfig struct {
	Enabled      bool   `yaml:"enabled"`
	OlderThan    string `yaml:"older_than"`
	AbandonAfter string `yaml:"abandon_after"`
	Confirm      bool   `yaml:"confirm"`
	// NotifyHookd defaults to true when the key is absent — yaml has no
	// tri-state bool, so this field alone cannot distinguish "absent" from
	// "explicitly true". config.Load() treats both the same (hookd
	// notification stays on unless a caller explicitly disables it via
	// this key, TEAMSTER_REVIEW_SWEEP_NOTIFY_HOOKD=0, or --no-hookd), so
	// the ambiguity is harmless: every path that matters keeps notification
	// on by default and only an explicit "false"/"0"/flag turns it off.
	NotifyHookd *bool `yaml:"notify_hookd"`
}

// MCPScraperFileConfig is the yaml `mcp-scraper:` section
// (WP11-TAILER-DESIGN.md §7) — mirrors ReviewSweepFileConfig's shape with
// the one field mcp-scraper needs.
type MCPScraperFileConfig struct {
	Enabled bool `yaml:"enabled"`
}

// MailboxFileConfig is the yaml `mailbox:` section.
type MailboxFileConfig struct {
	PurgeGraceSeconds int                        `yaml:"purge_grace_seconds"`
	Enforce           string                     `yaml:"enforce"`
	Wake              MailboxWakeFileConfig      `yaml:"wake"`
	Subscribe         MailboxSubscribeFileConfig `yaml:"subscribe"`
}

// MailboxSubscribeFileConfig is the yaml `mailbox.subscribe:` section.
type MailboxSubscribeFileConfig struct {
	Enabled          *bool `yaml:"enabled"`
	HoldSeconds      int   `yaml:"hold_seconds"`
	GraceSeconds     int   `yaml:"grace_seconds"`
	AckTimeoutMillis int   `yaml:"ack_timeout_ms"`
}

// MailboxWakeFileConfig is the yaml `mailbox.wake:` section. Booleans are
// pointers so an absent key keeps the default (true).
type MailboxWakeFileConfig struct {
	Enabled             *bool  `yaml:"enabled"`
	CCSocket            *bool  `yaml:"cc_socket"`
	Mod                 *bool  `yaml:"mod"`
	Codex               *bool  `yaml:"codex"`
	InFlightTTLSeconds  int    `yaml:"inflight_ttl_seconds"`
	StaleTurnSeconds    int    `yaml:"stale_turn_seconds"`
	SweepIntervalSecs   int    `yaml:"sweep_interval_seconds"`
	SweepMinIdleSeconds int    `yaml:"sweep_min_idle_seconds"`
	MaxRewakes          *int   `yaml:"max_rewakes"`
	PokeTTLSeconds      int    `yaml:"poke_ttl_seconds"`
	CodexLiveSeconds    int    `yaml:"codex_live_seconds"`
	MaxPerHour          *int   `yaml:"max_per_hour"`
	CodexHome           string `yaml:"codex_home"`
}

// FileConfig is the parsed shape of ~/teamster/etc/teamster.yaml.
type FileConfig struct {
	Hookd      ServiceConfig `yaml:"hookd"`
	Store      ServiceConfig `yaml:"store"`
	Prometheus ServiceConfig `yaml:"prometheus"`
	Grafana    ServiceConfig `yaml:"grafana"`
	Otelcol    struct {
		Mode          string `yaml:"mode"`
		GRPCPort      int    `yaml:"grpc_port"`
		HTTPPort      int    `yaml:"http_port"`
		CodexHTTPPort int    `yaml:"codex_http_port"`
	} `yaml:"otelcol"`
	TokenScraper struct {
		Mode string `yaml:"mode"`
	} `yaml:"token-scraper"`
	Env         string                `yaml:"env"`
	LogLevel    string                `yaml:"log_level"`
	Tags        map[string]TagConfig  `yaml:"tags"`
	ReviewSweep ReviewSweepFileConfig `yaml:"review-sweep"`
	MCPScraper  MCPScraperFileConfig  `yaml:"mcp-scraper"`
	Mailbox     MailboxFileConfig     `yaml:"mailbox"`
}

// LoadFile reads ~/teamster/etc/teamster.yaml.
// Returns zero-value FileConfig if the file doesn't exist — graceful
// degradation for installs that haven't been updated yet.
func LoadFile() FileConfig {
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, "teamster", "etc", "teamster.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return FileConfig{}
	}
	var fc FileConfig
	_ = yaml.Unmarshal(data, &fc)
	return fc
}
