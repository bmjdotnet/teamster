// Command teamster-install sets up Teamster on a target machine.
// Called by install.sh with explicit paths — no os.Executable() guessing.
// Safe to run again (idempotent).
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bmjdotnet/teamster/internal/codexconfig"
	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/installbackup"
	"github.com/bmjdotnet/teamster/internal/redact"
	"github.com/bmjdotnet/teamster/internal/teammatemode"
	"github.com/bmjdotnet/teamster/internal/toolgrants"
	"github.com/bmjdotnet/teamster/internal/version"
	"gopkg.in/yaml.v3"
)

const activityProtocol = `
## Getting Started with Teamster

When you begin a session that involves non-trivial work (not just a quick
question), run ` + "`/teamster:start`" + ` first. It interviews you on the session's focus,
recommends team vs solo mode, sets up WMS tracking, and ensures your token
spend is attributed. Skip it only for throwaway conversations.

## Activity Reporting

You have three MCP tools from the ` + "`activity`" + ` server, plus the WMS focus
call. Use them:

1. **` + "`reportActivity(type, message)`" + `** — call at the start of each turn before
   doing work. Types: thought, reading, writing, executing, planning, reviewing.
   Keep messages under 8 words, imperative: 'fix auth bug', 'explore disk layout'.

2. **` + "`setOverallIntent(message)`" + `** — call on your first turn to declare your
   mission. Update when your focus shifts to something fundamentally new.

3. **` + "`completeActivity(message)`" + `** — call when you finish a task or turn
   objective. Short phrase: 'fixed auth bug, tests pass'.

4. **` + "`wms_claimWorkUnit(id=<work unit id>)`" + `** — call first when you start
   work scoped to a WorkUnit. It returns your brief and requests the
   cost-bearing focus: every token you spend lands on the entity your
   WMS focus points at. Use **` + "`wms_setFocus(entityType, entityID, focus)`" + `**
   for an Outcome or work not scoped to a WorkUnit, or if the claim's focus
   doesn't land. The focus stays active until you change it.
   Without it, your cost lands in ` + "`unallocated`" + `.

This is how the team monitors what you're doing. Every turn. No exceptions.

## The Eight Rules of Agent Teams

These are the required coordination rules for Claude Code Agent Teams. They are
not suggestions. Without them, Teams devolves into the lead doing everything
itself, spawning disposable anonymous agents, losing all context between tasks,
and being completely opaque to the human operator.

> **Solo sessions.** These rules govern multi-agent (agent-teams) work. In a
> solo session (one primary agent, ` + "`TEAMSTER_SOLO=1`" + ` in the project's
> ` + "`.claude/settings.json`" + `, entered via ` + "`/teamster:solo`" + `) Rules I, III, V, VII
> and the shared-worktree section do not apply — you ARE the agent; Rules IV,
> VI, VIII still apply.

**I. Thou shalt work within the session's implicit team.**

Every session with Agent Teams enabled has one implicit team — no creation step
needed. Name your session's work via the WMS Outcome. Don't fight the implicit
team or try to create/destroy teams per dispatch.

**II. Thou shalt name agents for their domain, not their role.**

Name agents for the code or component they specialize in. All agents can build,
test, and review — their value is accumulated context on specific files.

` + "```" + `
WRONG:  @builder, @tester, @reviewer (generic, interchangeable)
RIGHT:  @store, @engine, @display, @hook-client (domain expertise)
` + "```" + `

**III. Thou shalt route work by affinity.**

Ask: "which agent already touched these files?" Send the task to that agent via
SendMessage. Never spawn a new agent for work that an existing idle teammate
already has context for. If no agent has affinity, pick the closest domain.

**IV. Thou shalt match the model to the cognitive load.**

- **haiku**: file reads, searches, simple lookups
- **sonnet**: implementation, testing, standard development
- **opus**: architectural review, complex analysis, subtle bugs

**V. Thou shalt not kill idle agents.**

Teammates go idle after every turn. This is normal — they sent their message
and await input. Do NOT shut them down "to clean up." Do NOT treat idle as
failure. Do NOT replace them with new agents. Idle agents retain full context
and respond instantly. They stay alive until the human accepts the work.

**VI. Thou shalt name entities consistently.**

- ` + "`@agent`" + ` — agents and people (` + "`@store`" + `, ` + "`@alice`" + `)
- ` + "`#team`" + ` — teams and squads (` + "`#wms-build`" + `, ` + "`#auth-squad`" + `)
- ` + "`<model>`" + ` — model identifiers (` + "`<sonnet>`" + `, ` + "`<opus>`" + `)

**VII. Thou shalt let agents talk to each other.**

Teammates communicate directly via SendMessage — the lead does not relay.
When ` + "`@tester`" + ` finds a bug, it messages ` + "`@store`" + ` with the failure. ` + "`@store`" + ` fixes.
` + "`@tester`" + ` re-runs. They iterate until green. The lead monitors progress but
stays out of the message path.

` + "```" + `
WRONG:  @tester → lead → @store → lead → @tester (lead as relay)
RIGHT:  @tester → @store → @tester (direct, lead observes)
` + "```" + `

This is why agents stay alive: they participate in the feedback loop. A domain
agent that already has files in context can fix a bug instantly when a peer
reports it — no re-reading, no re-briefing.

**VIII. Thou shalt verify autonomously and deliver results.**

The default bias is autonomous delivery. The human reviews outcomes, not every
step. Before presenting work as done:

1. **Build and test.** ` + "`go build`" + `, ` + "`go test`" + `, ` + "`go vet`" + ` (or project equivalent).
   Code that doesn't compile is never done.
2. **Run integration tests.** Smoke tests, end-to-end tests. Unit tests passing
   is necessary but not sufficient.
3. **Use a test agent as the human stand-in.** The test agent exercises the
   system the way a human operator would — launches programs, sends input,
   watches output, inspects logs, reports findings. The human should not have
   to run test commands. If they do, the test agent's brief has a gap.

**Session Explorer** (` + "`lib/scripts/session-explorer.sh`" + `) is a tmux library that
lets any agent drive interactive programs, including Claude Code itself:

- ` + "`se_start NAME CMD`" + ` — launch in detached tmux session
- ` + "`se_sendline NAME TEXT`" + ` — type input + Enter
- ` + "`se_wait_scrollback NAME PATTERN TIMEOUT`" + ` — poll until output matches
- ` + "`se_read_scrollback NAME LINES`" + ` — read recent output
- ` + "`se_stop NAME`" + ` — kill session

A test agent can: launch Claude in a disposable test VM, send it prompts, watch
` + "`feed`" + ` in a parallel session, inspect JSONL and databases, and report exactly
what happened. No human in the loop.

**Clean-install testing** uses a disposable test VM: reset it, run a fresh
Teamster install, then have the test agent drive Claude inside it via session
explorer — proving the system works from scratch.

The human can always choose to be involved. But the system must not require it.

### Shared-worktree coordination

When agents work without worktree isolation (the default), they share one
checkout. **The lead must tell each agent** who else is working in parallel and
which files they touch. Agents cannot discover this themselves. The brief for
each agent must include: "you are working in parallel with @X on Y files —
coordinate with them via SendMessage before editing shared files." If two agents
need the same file, they coordinate: one edits while the other waits, or they
divide by section. If ` + "`go build`" + ` fails after your edit, check whether a
parallel agent's incomplete work caused it before assuming your code is wrong.
When worktree isolation is available, each agent gets its own checkout and this
problem disappears.

### Violations

| Violation | Consequence |
|-----------|-------------|
| Unnamed agents (no name parameter) | No addressability, no affinity routing, invisible to monitoring |
| New agent for work an idle peer owns | Wasted tokens, lost context, invisible to monitoring |
| Shutting down agents between tasks | Lost context, cold start on next task |
| Generic role names (@builder) | No affinity, no context advantage |
| Shutdown before human acceptance | Human hasn't reviewed — rework may be needed |
| Lead relaying between peers | Agents message each other directly |
| Content in a SendMessage to a teammate | hookd flags SendMessage content to a teammate; use the mailbox |
| Unverified work presented as done | Build, test, exercise before reporting complete |
| Asking human to run tests | The test agent is the operator — human reviews results |
| Briefing agents without naming parallel peers | Agents can't discover each other — lead must say who else is active |
`

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "/tmp"
	}
	return h
}

// secretsEnvFilename is the basename of the 0600 EnvironmentFile that holds
// credential-bearing env (the store DSN). It is referenced from every
// DSN-bearing systemd unit via EnvironmentFile= so the password never appears
// inline in a world-readable Environment= line (which systemctl cat/show print).
const secretsEnvFilename = "teamster-secrets.env"

// secretsEnvPath returns the absolute path of the secrets EnvironmentFile.
func secretsEnvPath(basedir string) string {
	return filepath.Join(basedir, "etc", secretsEnvFilename)
}

// renderSecretsEnvFile returns the systemd EnvironmentFile content for the given
// store DSN: KEY=value lines, no quotes, no `export`. Only secrets belong here;
// non-secret env stays as inline Environment= in the units. Returns "" when the
// DSN is empty (no secrets to write).
func renderSecretsEnvFile(dsn string) string {
	if dsn == "" {
		return ""
	}
	return fmt.Sprintf("TEAMSTER_STORE_DSN=%s\n", dsn)
}

// writeSecretsEnvFile materializes the 0600 EnvironmentFile holding the store
// DSN. It creates basedir/etc/ if needed, writes the file, and forces 0600 even
// when the file already existed with wider perms (re-install must not widen).
// A no-op (and no leftover) when the DSN is empty. Must run before any unit is
// enabled/started so EnvironmentFile= references resolve.
func writeSecretsEnvFile(basedir, dsn string) error {
	path := secretsEnvPath(basedir)
	content := renderSecretsEnvFile(dsn)
	if content == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	// WriteFile honors the mode only on create; re-install must still narrow a
	// pre-existing wider file back to owner-only.
	return os.Chmod(path, 0o600)
}

// dsnEnvLine returns the systemd [Service] line that makes the store DSN
// available to a unit: an EnvironmentFile= pointing at the 0600 secrets file.
// Never an inline Environment="...DSN..." line (systemctl cat/show would expose
// the password to the feed). The secret itself lives only in the file.
func dsnEnvLine(secretsPath string) string {
	return fmt.Sprintf("EnvironmentFile=%s\n", secretsPath)
}

// insertIntoServiceSection adds lines to the end of [Service], before [Install]
// when the unit has one (systemd ignores service directives placed after it).
func insertIntoServiceSection(unit, lines string) string {
	if idx := strings.Index(unit, "\n[Install]"); idx >= 0 {
		return unit[:idx] + "\n" + lines + unit[idx:]
	}
	return strings.TrimRight(unit, "\n") + "\n" + lines
}

// currentUsername returns the invoking user's login name for the systemd unit
// User= directive. Falls back to USER/LOGNAME env vars, then to "root".
func currentUsername() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	if v := os.Getenv("LOGNAME"); v != "" {
		return v
	}
	return "root"
}

// resolveClaudeBin finds the claude binary path via PATH lookup, falling back
// to ~/.local/bin/claude (the default npm global install location).
func resolveClaudeBin() string {
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		fallback := filepath.Join(home, ".local", "bin", "claude")
		if _, err := os.Stat(fallback); err == nil {
			return fallback
		}
	}
	fmt.Fprintf(os.Stderr, "warning: claude binary not found in PATH; using ~/.local/bin/claude as fallback\n")
	if home != "" {
		return filepath.Join(home, ".local", "bin", "claude")
	}
	return "/usr/local/bin/claude"
}

// promQueryURL resolves the Prometheus base URL the rollup job uses for
// OTel↔ledger reconciliation. An explicit endpoint (host:port or full URL)
// wins; otherwise a local install port; otherwise empty (reconciliation off).
func promQueryURL(endpoint string, localPort int) string {
	if endpoint != "" {
		if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
			return endpoint
		}
		return "http://" + endpoint
	}
	if localPort != 0 {
		return fmt.Sprintf("http://localhost:%d", localPort)
	}
	return ""
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "teamster-install: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	basedir := flag.String("basedir", filepath.Join(homeDir(), "teamster"), "installation target directory")
	repoDir := flag.String("repo", "", "repository root (for skel assets)")
	buildDir := flag.String("builddir", "", "build output directory (compiled binaries)")
	wire := flag.Bool("wire", false, "write global system state (MCP registration, settings.json, CLAUDE.md); set by install.sh when run without --basedir or with --wire")
	storeDSN := flag.String("store-dsn", "", "TEAMSTER_STORE_DSN value (mysql://user:pass@host:port/db)")
	storeMode := flag.String("store-mode", "", "store mode: install | external | managed")
	hookdMode := flag.String("hookd-mode", "", "hookd mode: systemd | supervisor | external")
	hookdReadOnly := flag.Bool("hookd-read-only", false, "set TEAMSTER_HOOKD_READ_ONLY=1 in hookd service unit")
	otelcolMode := flag.String("otelcol-mode", "", "otelcol mode: install | external | managed | none")
	prometheusMode := flag.String("prometheus-mode", "", "prometheus mode: install | external | managed | none")
	grafanaMode := flag.String("grafana-mode", "", "grafana mode: install | external | managed | none")
	hookdEndpoint := flag.String("hookd-endpoint", "", "hookd URL (host:port or URL). Sets TEAMSTER_HOOK_SERVER_URL.")
	otelcolEndpoint := flag.String("otelcol-endpoint", "", "OTLP endpoint (host:port or URL). Sets OTEL_EXPORTER_OTLP_ENDPOINT.")
	prometheusEndpoint := flag.String("prometheus-endpoint", "", "Prometheus endpoint (host:port or URL). Plumbed informationally.")
	grafanaEndpoint := flag.String("grafana-endpoint", "", "Grafana endpoint (host:port or URL). Plumbed informationally.")
	otelcolBuildFromSrc := flag.Bool("otelcol-build-from-src", false, "build otelcol-contrib from source instead of downloading")
	prometheusBuildFromSrc := flag.Bool("prometheus-build-from-src", false, "build prometheus from source instead of downloading")
	grafanaBuildFromSrc := flag.Bool("grafana-build-from-src", false, "build grafana from source instead of downloading")
	relayMode := flag.String("relay-mode", "", "relay mode: none | install (persisted to teamster.yaml)")
	relayTarget := flag.String("relay-target", "", "relay target hookd URL (persisted to teamster.yaml)")
	replPushRemote := flag.String("repl-push-remote", "", "repl-push SCP destination user@host (persisted to teamster.yaml)")
	prometheusRetention := flag.String("prometheus-retention", "", "TEAMSTER_PROMETHEUS_RETENTION value (e.g. 365d)")
	prometheusRetentionSize := flag.String("prometheus-retention-size", "", "TEAMSTER_PROMETHEUS_RETENTION_SIZE value (e.g. 50GB); empty = no size cap")
	env := flag.String("env", "", "TEAMSTER_ENV value (e.g. production)")
	backupDir := flag.String("backup-dir", "", "backup.backup_dir value (absolute path for backup snapshots)")
	backupSchedule := flag.String("backup-schedule", "", "backup.schedule value (e.g. 1h, 30m)")
	mailboxChannel := flag.String("mailbox-channel", "", "mailbox waker channel: on | off | unset (keep the values already in teamster.yaml; a fresh install leaves it off). Writes mailbox.subscribe.enabled and mailbox.wake.mod")
	codexMode := flag.String("codex-mode", "", "codex wiring mode: install (force, error if codex absent) | none (skip, even if present) | unset (auto-detect, default)")
	debugLogPath := flag.String("debug-log", "", "append structured trace events to this file (Round 0 instrumentation)")
	flag.Parse()
	// otelcol-build-from-src/prometheus-build-from-src/grafana-build-from-src are informational
	// at this layer — install.sh drives the actual download/build before calling us.
	_ = *otelcolBuildFromSrc
	_ = *prometheusBuildFromSrc
	_ = *grafanaBuildFromSrc

	if err := openDebugLog(*debugLogPath); err != nil {
		return err
	}
	defer closeDebugLog()
	dtrace("teamster-install.main", ">>", "run")
	defer dtrace("teamster-install.main", "<<", "run")

	domainCfg := domainConfig{
		prometheusEndpoint: *prometheusEndpoint,
		otelcolEndpoint:    *otelcolEndpoint,
		grafanaEndpoint:    *grafanaEndpoint,
		hookdEndpoint:      *hookdEndpoint,
	}

	modes := modeConfig{
		hookdMode:      *hookdMode,
		otelcolMode:    *otelcolMode,
		prometheusMode: *prometheusMode,
		grafanaMode:    *grafanaMode,
	}

	dlog("INFO", "teamster-install.flags", "parsed",
		"basedir", *basedir,
		"repo", *repoDir,
		"builddir", *buildDir,
		"wire", fmt.Sprintf("%v", *wire),
		"store_dsn", *storeDSN,
		"store_mode", *storeMode,
		"hookd_mode", *hookdMode,
		"otelcol_mode", *otelcolMode,
		"prometheus_mode", *prometheusMode,
		"grafana_mode", *grafanaMode,
		"hookd_endpoint", *hookdEndpoint,
		"otelcol_endpoint", *otelcolEndpoint,
		"prometheus_endpoint", *prometheusEndpoint,
		"grafana_endpoint", *grafanaEndpoint,
		"prometheus_retention", *prometheusRetention,
		"prometheus_retention_size", *prometheusRetentionSize,
		"env", *env,
		"debug_log", *debugLogPath,
		"codex_mode", *codexMode,
		"mailbox_channel", *mailboxChannel,
	)

	if *mailboxChannel != "" && *mailboxChannel != "on" && *mailboxChannel != "off" {
		return fmt.Errorf("--mailbox-channel must be 'on' or 'off', got %q", *mailboxChannel)
	}

	if *repoDir == "" {
		dlog("ERROR", "teamster-install.flags", "missing --repo")
		return fmt.Errorf("--repo is required")
	}
	if *buildDir == "" {
		dlog("ERROR", "teamster-install.flags", "missing --builddir")
		return fmt.Errorf("--builddir is required")
	}
	if *storeDSN != "" {
		if _, err := config.ParseStoreDSN(*storeDSN); err != nil {
			dlog("ERROR", "teamster-install.flags", "invalid --store-dsn", "err", err.Error())
			return fmt.Errorf("--store-dsn: %w", err)
		}
	}

	// Compute the DSN to use for this install. When --store-dsn is not supplied,
	// inherit the existing value from settings.json so reinstalls don't lose
	// the backend configuration that hookd reads from the systemd unit.
	effectiveDSN := *storeDSN
	if effectiveDSN == "" {
		existingSettingsPath := filepath.Join(homeDir(), ".claude", "settings.json")
		if existing, err := readExistingEnvVar(existingSettingsPath, "TEAMSTER_STORE_DSN"); err == nil && existing != "" {
			effectiveDSN = existing
			dlog("INFO", "teamster-install.flags", "inherited TEAMSTER_STORE_DSN from settings.json", "dsn", redact.Redact(existing))
		}
	}

	// 1. Create target directories.
	for _, sub := range []string{"bin", "lib", "doc", "etc", "var"} {
		if err := os.MkdirAll(filepath.Join(*basedir, sub), 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", sub, err)
		}
	}

	// 2. Copy runtime binaries (not teamster-install itself).
	for _, b := range []string{"teamster", "hookd", "feed", "ctop", "activity-mcp", "wms-mcp", "roster-mcp", "health-mcp", "token-scraper", "codex-scraper", "mcp-scraper", "rollup", "classify", "demogen", "relay", "backup", "health-collector"} {
		src := filepath.Join(*buildDir, b)
		dst := filepath.Join(*basedir, "bin", b)
		if err := copyFile(src, dst, 0o755); err != nil {
			return fmt.Errorf("copying %s: %w", b, err)
		}
	}
	// Copy service binaries when mode=install. The supervisor looks for these
	// at <basedir>/bin/{prometheus,otelcol-contrib,grafana,grafana-server}.
	if err := copyModeBinaries(*buildDir, *basedir, modeBinaries(*otelcolMode, *prometheusMode, *grafanaMode), os.Stdout, os.Stderr); err != nil {
		return err
	}
	// Copy Grafana's full asset tree to <basedir>/var/grafana-home/ when
	// grafana mode=install. grafana-server requires public/ and conf/ at --homepath.
	if *grafanaMode == "install" {
		grafanaHomeSrc := filepath.Join(*buildDir, "grafana-home")
		grafanaHomeDst := filepath.Join(*basedir, "var", "grafana-home")
		if err := copyTree(grafanaHomeSrc, grafanaHomeDst); err != nil {
			return fmt.Errorf("copying grafana-home: %w", err)
		}
		// Stage downloaded panel plugins (e.g. volkovlabs-echarts-panel for the
		// Entity Cost Treemap) into the grafana.ini `plugins` dir so the managed
		// grafana-server loads them on its next start. install.sh's
		// install_grafana_plugins put them in builddir/grafana-plugins/; absence is
		// not fatal (an install that skipped the download already aborted there).
		//
		// On upgrade the destination already holds the prior version of each
		// plugin. copyTree overwrites same-named files but never PRUNES files a
		// new version dropped, which could leave stale assets in a version bump.
		// Clear each plugin's destination dir first so an upgrade is a clean
		// replace, not a merge. Scoped to the specific plugin ids we stage — never
		// the whole plugins dir, which an operator may have added BYO plugins to.
		grafanaPluginsSrc := filepath.Join(*buildDir, "grafana-plugins")
		if entries, err := os.ReadDir(grafanaPluginsSrc); err == nil {
			grafanaPluginsDst := filepath.Join(*basedir, "var", "grafana", "plugins")
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				src := filepath.Join(grafanaPluginsSrc, e.Name())
				dst := filepath.Join(grafanaPluginsDst, e.Name())
				if err := os.RemoveAll(dst); err != nil {
					return fmt.Errorf("clearing stale grafana plugin %s: %w", e.Name(), err)
				}
				if err := copyTree(src, dst); err != nil {
					return fmt.Errorf("copying grafana plugin %s: %w", e.Name(), err)
				}
			}
		}
	}

	// 3. Copy skel/ contents into basedir (lib/, doc/, etc/).
	// CLAUDE.md is preserved across upgrades (save before the blanket skel
	// copy, restore after); interceptors.yaml is NOT — it always takes the
	// shipped default (see below), since a preserved copy silently falls
	// behind newly-added MCP tool rules with no warning. Fresh installs (no
	// prior file) get the skel version either way.
	skelDir := filepath.Join(*repoDir, "skel")
	claudeMDBasedir := filepath.Join(*basedir, "CLAUDE.md")
	var priorClaudeMD []byte
	if data, err := os.ReadFile(claudeMDBasedir); err == nil {
		priorClaudeMD = data
	}
	interceptorsPath := filepath.Join(*basedir, "etc", "interceptors.yaml")
	var priorInterceptors []byte
	if data, err := os.ReadFile(interceptorsPath); err == nil {
		priorInterceptors = data
	}
	dtrace("teamster-install.copytree", ">>", "skel")
	if stats, err := copyTreeCounting(skelDir, *basedir); err != nil {
		dlog("ERROR", "teamster-install.copytree", "skel failed", "err", err.Error())
		return fmt.Errorf("copying skel: %w", err)
	} else {
		dlog("INFO", "teamster-install.copytree", "skel done",
			"files", fmt.Sprintf("%d", stats.files),
			"dirs", fmt.Sprintf("%d", stats.dirs),
			"symlinks", fmt.Sprintf("%d", stats.symlinks),
			"src", skelDir,
			"dst", *basedir,
		)
	}
	dtrace("teamster-install.copytree", "<<", "skel")
	if err := writeClaudeMDBundle(filepath.Join(*basedir, claudeMDBundlePath)); err != nil {
		return fmt.Errorf("rendering %s: %w", claudeMDBundlePath, err)
	}
	if priorClaudeMD != nil {
		if err := os.WriteFile(claudeMDBasedir, priorClaudeMD, 0o644); err != nil {
			dlog("WARN", "teamster-install.copytree", "restore CLAUDE.md failed", "err", err.Error())
		} else {
			dlog("INFO", "teamster-install.copytree", "preserved existing CLAUDE.md")
		}
	}
	// copyTreeCounting already overwrote interceptorsPath with the shipped
	// default — that's the desired end state, so it is NOT restored here.
	// A prior file is instead backed up under a version-stamped name so an
	// operator can recover any customizations.
	if priorInterceptors != nil {
		// Worktree git-describe tags contain "/" which breaks the filename.
		backupVersion := version.Version
		if strings.Contains(backupVersion, "/") {
			backupVersion = "v" + version.Commit
		}
		backupPath := filepath.Join(*basedir, "etc", fmt.Sprintf("interceptors-%s.yaml.bak", backupVersion))
		if err := os.WriteFile(backupPath, priorInterceptors, 0o644); err != nil {
			dlog("WARN", "teamster-install.copytree", "backup interceptors.yaml failed", "err", err.Error())
		} else {
			dlog("INFO", "teamster-install.copytree", fmt.Sprintf("backed up existing interceptors.yaml to %s", filepath.Base(backupPath)))
		}
	}
	if skelData, err := os.ReadFile(filepath.Join(skelDir, "etc", "interceptors.yaml")); err == nil {
		if err := os.WriteFile(interceptorsPath+".default", skelData, 0o644); err != nil {
			dlog("WARN", "teamster-install.copytree", "write interceptors.yaml.default failed", "err", err.Error())
		}
	}
	dlog("INFO", "teamster-install.copytree", "interceptors.yaml updated to shipped default")

	// 3b. Prune orphan dashboard JSONs. copyTreeCounting copies skel over the top
	// of BASEDIR but never removes BASEDIR files that skel no longer ships, so a
	// reinstall leaves dashboards retired upstream (e.g. cost-per-wms, wms-pulse)
	// behind in BASEDIR/etc/grafana/dashboards — Grafana provisions straight from
	// that dir and would still load them. Mirror skel for the dashboards dir ONLY
	// (narrow blast radius: never touches operator files elsewhere under etc/).
	if n, err := pruneOrphanDashboards(skelDir, *basedir); err != nil {
		dlog("WARN", "teamster-install.prune-dashboards", "prune failed", "err", err.Error())
	} else if n > 0 {
		dlog("INFO", "teamster-install.prune-dashboards", "removed orphan dashboards", "count", fmt.Sprintf("%d", n))
	}

	// 3c. Mirror the installer-owned plugin trees. Same root cause as 3b: an
	// upgrade left files skel had dropped (e.g. bootstrap/references/*.md moved
	// into dispatch-pack/) next to their replacements, where agents read them.
	for _, rel := range ownedPluginTrees {
		n, err := pruneExtraneous(filepath.Join(skelDir, rel), filepath.Join(*basedir, rel))
		if err != nil {
			dlog("WARN", "teamster-install.prune-plugin", "prune failed", "tree", rel, "err", err.Error())
		} else if n > 0 {
			dlog("INFO", "teamster-install.prune-plugin", "removed stale entries", "tree", rel, "count", fmt.Sprintf("%d", n))
		}
	}

	// 4. Resolve ports. On upgrade installs, preserve ports from the existing
	// teamster.yaml so a transient port-busy race during stop/restart doesn't
	// corrupt the config (field guide lesson 14). findFreePort only runs on
	// fresh installs where the prior yaml has no port recorded.
	prior := readExistingYAML(*basedir)

	port := prior.Hookd.Port
	if port == 0 {
		port = findFreePort(9125)
	}

	hookServerURL := fmt.Sprintf("http://%s:%d/event", hubHost(), port)
	ports := portConfig{hookServerURL: hookServerURL}
	if *prometheusMode == "install" {
		if prior.Prometheus.Port != 0 {
			ports.prometheus = prior.Prometheus.Port
		} else {
			ports.prometheus = findFreePort(9190)
		}
	}
	if *grafanaMode == "install" {
		if prior.Grafana.Port != 0 {
			ports.grafana = prior.Grafana.Port
		} else {
			ports.grafana = findFreePort(3100)
		}
	}
	if *otelcolMode == "install" {
		if prior.Otelcol.GRPCPort != 0 {
			ports.otelGRPC = prior.Otelcol.GRPCPort
		} else {
			ports.otelGRPC = findFreePort(4327)
		}
	}
	otelHTTPPort := 0
	if *otelcolMode == "install" {
		if prior.Otelcol.HTTPPort != 0 {
			otelHTTPPort = prior.Otelcol.HTTPPort
		} else {
			otelHTTPPort = findFreePort(4328)
		}
	}
	// otelCodexHTTPPort is the dedicated otlp/http receiver Codex's [otel]
	// export points at — never otelHTTPPort, the receiver Claude Code shares
	// (see internal/codexconfig/otel.go's OtelSpec.MetricsEndpoint doc
	// comment). Gated on the same otelcolMode as otelHTTPPort: there's no
	// collector to point Codex at unless one is actually running.
	otelCodexHTTPPort := 0
	if *otelcolMode == "install" {
		if prior.Otelcol.CodexHTTPPort != 0 {
			otelCodexHTTPPort = prior.Otelcol.CodexHTTPPort
		} else {
			otelCodexHTTPPort = findFreePort(4329)
		}
	}
	ports.healthMetrics = resolveAndAnnounceHealthMetricsPort(prior.HealthCollector.MetricsPort, *basedir)
	dlog("INFO", "teamster-install.ports", "found free ports",
		"health_metrics", fmt.Sprintf("%d", ports.healthMetrics),
		"hookd", fmt.Sprintf("%d", port),
		"prometheus", fmt.Sprintf("%d", ports.prometheus),
		"grafana", fmt.Sprintf("%d", ports.grafana),
		"otel_grpc", fmt.Sprintf("%d", ports.otelGRPC),
		"otel_http", fmt.Sprintf("%d", otelHTTPPort),
		"otel_codex_http", fmt.Sprintf("%d", otelCodexHTTPPort),
	)

	// 4b. Write the 0600 secrets EnvironmentFile (the store DSN) BEFORE any unit
	// is materialized, so each DSN-bearing unit's EnvironmentFile= reference
	// resolves and the password never lands inline in a world-readable
	// Environment= line. Idempotent: re-install rewrites in place at 0600.
	secretsPath := secretsEnvPath(*basedir)
	// Abort (don't warn-and-continue): EnvironmentFile= is strict (no leading
	// `-`), so a unit referencing a missing secrets file fails to start. If a DSN
	// is set and this write fails, the units would be broken — fail the install
	// loudly. No-op (returns nil) when effectiveDSN is empty.
	if werr := writeSecretsEnvFile(*basedir, effectiveDSN); werr != nil {
		return fmt.Errorf("writing secrets env file %s: %w", secretsPath, werr)
	}

	// 5. Materialize systemd unit template with __BASEDIR__ / __PORT__ / __USER__.
	// Always writes the unit file inside basedir/etc/; install.sh decides whether
	// to sync it into /etc/systemd/system/ (only when --wire is set).
	tmplPath := filepath.Join(*basedir, "etc", "teamster-hookd.service.tmpl")
	unitPath := filepath.Join(*basedir, "etc", "teamster-hookd.service")
	dlog("INFO", "teamster-install.unit-tmpl", "materialize",
		"hookd_mode", *hookdMode,
		"port", fmt.Sprintf("%d", port),
		"tmpl", tmplPath,
		"out", unitPath,
	)
	if data, err := os.ReadFile(tmplPath); err == nil {
		user := currentUsername()
		materialized := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		materialized = strings.ReplaceAll(materialized, "__PORT__", fmt.Sprintf("%d", port))
		materialized = strings.ReplaceAll(materialized, "__USER__", user)
		// Inject optional bundle env vars before [Install] so they land inside
		// [Service]. Each non-empty flag adds one Environment= line. The store DSN
		// is a secret: it goes via EnvironmentFile= (0600) — never inline, which
		// systemctl cat/show would expose to the feed.
		var extraEnv string
		if effectiveDSN != "" {
			extraEnv += dsnEnvLine(secretsPath)
		}
		if *env != "" {
			extraEnv += fmt.Sprintf("Environment=\"TEAMSTER_ENV=%s\"\n", *env)
		}
		if *prometheusRetention != "" {
			extraEnv += fmt.Sprintf("Environment=\"TEAMSTER_PROMETHEUS_RETENTION=%s\"\n", *prometheusRetention)
		}
		if *prometheusRetentionSize != "" {
			extraEnv += fmt.Sprintf("Environment=\"TEAMSTER_PROMETHEUS_RETENTION_SIZE=%s\"\n", *prometheusRetentionSize)
		}
		if *hookdMode != "" {
			extraEnv += fmt.Sprintf("Environment=\"TEAMSTER_HOOKD_MODE=%s\"\n", *hookdMode)
		}
		if *hookdReadOnly {
			extraEnv += "Environment=\"TEAMSTER_HOOKD_READ_ONLY=1\"\n"
		}
		if extraEnv != "" {
			if idx := strings.Index(materialized, "\n[Install]"); idx >= 0 {
				materialized = materialized[:idx] + "\n" + extraEnv + materialized[idx:]
			} else {
				materialized = strings.TrimRight(materialized, "\n") + "\n" + extraEnv
			}
		}
		if werr := os.WriteFile(unitPath, []byte(materialized), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing systemd unit: %v\n", werr)
		}
	}

	// 5b. Materialize the rollup service + timer (the attribution aggregation
	// job, run every 5 min). The service needs the store DSN to read/write the
	// DB and the Prometheus URL for OTel↔ledger reconciliation. Like the hookd
	// unit, both are written inside basedir/etc/; install.sh syncs them into
	// /etc/systemd/system/ only when --wire is set.
	rollupSvcTmpl := filepath.Join(*basedir, "etc", "teamster-rollup.service.tmpl")
	rollupSvcOut := filepath.Join(*basedir, "etc", "teamster-rollup.service")
	if data, err := os.ReadFile(rollupSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if effectiveDSN != "" {
			m = strings.TrimRight(m, "\n") + "\n" + dsnEnvLine(secretsPath)
		}
		// Resolve the Prometheus URL for reconciliation: explicit endpoint wins,
		// else the local install port, else the default. Empty disables it.
		promURL := promQueryURL(*prometheusEndpoint, ports.prometheus)
		if promURL != "" {
			m = strings.TrimRight(m, "\n") + "\n" +
				fmt.Sprintf("Environment=\"TEAMSTER_PROMETHEUS_URL=%s\"\n", promURL)
		}
		if werr := os.WriteFile(rollupSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing rollup service unit: %v\n", werr)
		}
	}
	rollupTimerTmpl := filepath.Join(*basedir, "etc", "teamster-rollup.timer.tmpl")
	rollupTimerOut := filepath.Join(*basedir, "etc", "teamster-rollup.timer")
	if data, err := os.ReadFile(rollupTimerTmpl); err == nil {
		if werr := os.WriteFile(rollupTimerOut, data, 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing rollup timer unit: %v\n", werr)
		}
	}

	// 5c. Materialize the classify service + timer (the phase + work-type
	// classifier, run every 5 min). Like rollup it needs the store DSN to read
	// the spine and write derived phase/work-type; unlike rollup it does NOT
	// reconcile against Prometheus, so no TEAMSTER_PROMETHEUS_URL is injected.
	// Both are written inside basedir/etc/; install.sh syncs them into
	// /etc/systemd/system/ only when --wire is set.
	classifySvcTmpl := filepath.Join(*basedir, "etc", "teamster-classify.service.tmpl")
	classifySvcOut := filepath.Join(*basedir, "etc", "teamster-classify.service")
	if data, err := os.ReadFile(classifySvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if effectiveDSN != "" {
			m = strings.TrimRight(m, "\n") + "\n" + dsnEnvLine(secretsPath)
		}
		if werr := os.WriteFile(classifySvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing classify service unit: %v\n", werr)
		}
	}
	classifyTimerTmpl := filepath.Join(*basedir, "etc", "teamster-classify.timer.tmpl")
	classifyTimerOut := filepath.Join(*basedir, "etc", "teamster-classify.timer")
	if data, err := os.ReadFile(classifyTimerTmpl); err == nil {
		if werr := os.WriteFile(classifyTimerOut, data, 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing classify timer unit: %v\n", werr)
		}
	}

	// 5c2. Materialize the codex-scraper service + timer (Codex rollout-JSONL
	// tailer — the sole writer of Codex cost/ledger data and the Codex
	// sessions row; hookd's hook-event pipeline never fires for Codex, so
	// WMS/cost cannot depend on hooks). Needs the store DSN like
	// classify/rollup (it upserts the sessions row via a direct store
	// connection, alongside POSTing ledger rows to hookd's /telemetry).
	// Graceful no-op on a host with no `codex` installed: the timer still
	// fires, the binary finds no rollout files under $CODEX_HOME and exits 0.
	codexScraperSvcTmpl := filepath.Join(*basedir, "etc", "teamster-codex-scraper.service.tmpl")
	codexScraperSvcOut := filepath.Join(*basedir, "etc", "teamster-codex-scraper.service")
	if data, err := os.ReadFile(codexScraperSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if effectiveDSN != "" {
			m = strings.TrimRight(m, "\n") + "\n" + dsnEnvLine(secretsPath)
		}
		if werr := os.WriteFile(codexScraperSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing codex-scraper service unit: %v\n", werr)
		}
	}
	codexScraperTimerTmpl := filepath.Join(*basedir, "etc", "teamster-codex-scraper.timer.tmpl")
	codexScraperTimerOut := filepath.Join(*basedir, "etc", "teamster-codex-scraper.timer")
	if data, err := os.ReadFile(codexScraperTimerTmpl); err == nil {
		if werr := os.WriteFile(codexScraperTimerOut, data, 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing codex-scraper timer unit: %v\n", werr)
		}
	}

	// 5c2b. Materialize the codex-context-subscriber service (long-running
	// Codex app-server listener reporting per-thread context fill to hookd's
	// /context). Type=simple daemon, no timer, no DSN — it only talks to the
	// local Codex control socket and to hookd over HTTP, same shape as
	// token-scraper. Graceful no-op on a host with no Codex daemon: it backs
	// off until the control socket appears.
	codexCtxSvcTmpl := filepath.Join(*basedir, "etc", "teamster-codex-context-subscriber.service.tmpl")
	codexCtxSvcOut := filepath.Join(*basedir, "etc", "teamster-codex-context-subscriber.service")
	if data, err := os.ReadFile(codexCtxSvcTmpl); err == nil && *codexMode != "none" {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if werr := os.WriteFile(codexCtxSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing codex-context-subscriber service unit: %v\n", werr)
		}
	}

	// 5c3. Materialize the mcp-scraper service + timer (MCP tool-call telemetry
	// tailer — reads events.jsonl, ledgers completed mcp__* calls into
	// claude_telemetry.mcp_tool_calls; see WP11-TAILER-DESIGN.md §3). Needs
	// the store DSN like classify/rollup — it connects directly to the
	// sibling claude_telemetry database, not via hookd. Config-gated at
	// run/enable time only (mcp-scraper.enabled in teamster.yaml,
	// WP11-TAILER-DESIGN.md §7): materializing here does NOT enable it —
	// lib/installrunner.sh's own block (a separate file, out of this
	// stanza's scope) decides that.
	mcpScraperSvcTmpl := filepath.Join(*basedir, "etc", "teamster-mcp-scraper.service.tmpl")
	mcpScraperSvcOut := filepath.Join(*basedir, "etc", "teamster-mcp-scraper.service")
	if data, err := os.ReadFile(mcpScraperSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if effectiveDSN != "" {
			m = strings.TrimRight(m, "\n") + "\n" + dsnEnvLine(secretsPath)
		}
		if werr := os.WriteFile(mcpScraperSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing mcp-scraper service unit: %v\n", werr)
		}
	}
	mcpScraperTimerTmpl := filepath.Join(*basedir, "etc", "teamster-mcp-scraper.timer.tmpl")
	mcpScraperTimerOut := filepath.Join(*basedir, "etc", "teamster-mcp-scraper.timer")
	if data, err := os.ReadFile(mcpScraperTimerTmpl); err == nil {
		if werr := os.WriteFile(mcpScraperTimerOut, data, 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing mcp-scraper timer unit: %v\n", werr)
		}
	}

	// 5d. Materialize the sweep service + timer (deep-clean attribution
	// pipeline). Like rollup it needs the store DSN.
	// Both are written inside basedir/etc/; install.sh syncs them into
	// /etc/systemd/system/ only when --wire is set.
	sweepSvcTmpl := filepath.Join(*basedir, "etc", "teamster-sweep.service.tmpl")
	sweepSvcOut := filepath.Join(*basedir, "etc", "teamster-sweep.service")
	if data, err := os.ReadFile(sweepSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		m = strings.ReplaceAll(m, "__CLAUDE_BIN__", resolveClaudeBin())
		if effectiveDSN != "" {
			m = strings.TrimRight(m, "\n") + "\n" + dsnEnvLine(secretsPath)
		}
		if werr := os.WriteFile(sweepSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing sweep service unit: %v\n", werr)
		}
	}
	sweepTimerTmpl := filepath.Join(*basedir, "etc", "teamster-sweep.timer.tmpl")
	sweepTimerOut := filepath.Join(*basedir, "etc", "teamster-sweep.timer")
	if data, err := os.ReadFile(sweepTimerTmpl); err == nil {
		if werr := os.WriteFile(sweepTimerOut, data, 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing sweep timer unit: %v\n", werr)
		}
	}

	// 5d2. Materialize the WMS review-sweep service + timer (nightly proactive
	// review: parks stale review WorkUnits/Outcomes to on_hold, abandons
	// sweep-parked entities past the rescue window). Needs the store DSN like
	// rollup/classify — it connects directly, not via hookd's hook-event
	// pipeline. Config-gated (ReviewSweep.Enabled, read at run time from
	// teamster.yaml, Operator Decision 4): materializing the unit here does
	// NOT enable it — WP3-DESIGN.md §9 flags the actual `systemctl enable
	// --now` gate as a lib/installrunner.sh addition (mirroring its existing
	// sweep-timer block, with a ReviewSweep.Enabled check added before the
	// enable line), which is a separate file from this one and out of this
	// change's file grant — materializing here is a necessary but not
	// sufficient step; the timer is not actually installed/enabled until
	// that installrunner.sh addition lands.
	reviewSweepSvcTmpl := filepath.Join(*basedir, "etc", "teamster-wms-review-sweep.service.tmpl")
	reviewSweepSvcOut := filepath.Join(*basedir, "etc", "teamster-wms-review-sweep.service")
	if data, err := os.ReadFile(reviewSweepSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if effectiveDSN != "" {
			m = strings.TrimRight(m, "\n") + "\n" + dsnEnvLine(secretsPath)
		}
		if werr := os.WriteFile(reviewSweepSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing wms-review-sweep service unit: %v\n", werr)
		}
	}
	reviewSweepTimerTmpl := filepath.Join(*basedir, "etc", "teamster-wms-review-sweep.timer.tmpl")
	reviewSweepTimerOut := filepath.Join(*basedir, "etc", "teamster-wms-review-sweep.timer")
	if data, err := os.ReadFile(reviewSweepTimerTmpl); err == nil {
		if werr := os.WriteFile(reviewSweepTimerOut, data, 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing wms-review-sweep timer unit: %v\n", werr)
		}
	}

	// 5e. Materialize the backup service + timer. The service runs the backup
	// binary pointing at teamster.yaml. Written inside basedir/etc/;
	// install.sh syncs them into /etc/systemd/system/ only when --wire is set.
	backupSvcTmpl := filepath.Join(*basedir, "etc", "teamster-backup.service.tmpl")
	backupSvcOut := filepath.Join(*basedir, "etc", "teamster-backup.service")
	if data, err := os.ReadFile(backupSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if werr := os.WriteFile(backupSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing backup service unit: %v\n", werr)
		}
	}
	backupTimerTmpl := filepath.Join(*basedir, "etc", "teamster-backup.timer.tmpl")
	backupTimerOut := filepath.Join(*basedir, "etc", "teamster-backup.timer")
	if data, err := os.ReadFile(backupTimerTmpl); err == nil {
		// Read the schedule from the backup section of teamster.yaml if present.
		schedule := "1h"
		teamsterYAMLPath := filepath.Join(*basedir, "etc", "teamster.yaml")
		if yamlData, yamlErr := os.ReadFile(teamsterYAMLPath); yamlErr == nil {
			var rawCfg struct {
				Backup struct {
					Schedule string `yaml:"schedule"`
				} `yaml:"backup"`
			}
			if parseErr := yaml.Unmarshal(yamlData, &rawCfg); parseErr == nil && rawCfg.Backup.Schedule != "" {
				schedule = rawCfg.Backup.Schedule
			}
		}
		m := strings.ReplaceAll(string(data), "__SCHEDULE__", schedule)
		if werr := os.WriteFile(backupTimerOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing backup timer unit: %v\n", werr)
		}
	}

	// 5f. Materialize the logrotate config (replace __BASEDIR__ so logrotate
	// knows the actual events.jsonl path). Written inside basedir/etc/;
	// install.sh delivers it to /etc/logrotate.d/ when --wire is set.
	logrotateConfTmpl := filepath.Join(*basedir, "etc", "teamster-logrotate.conf")
	if data, err := os.ReadFile(logrotateConfTmpl); err == nil {
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		if werr := os.WriteFile(logrotateConfTmpl, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing logrotate config: %v\n", werr)
		}
	}

	// 5g. Materialize the health-collector service (Muster: per-agent token
	// usage gauge collector, 15s poll interval). Needs the store DSN like
	// rollup/classify — it reads token_ledger and writes agent_health_gauge
	// directly via store.Store, no hookd dependency. Type=simple daemon (no
	// timer), unlike rollup/classify's oneshot+timer pair.
	healthCollectorSvcTmpl := filepath.Join(*basedir, "etc", "teamster-health-collector.service.tmpl")
	healthCollectorSvcOut := filepath.Join(*basedir, "etc", "teamster-health-collector.service")
	if data, err := os.ReadFile(healthCollectorSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		m = withMetricsAddr(m, ports.healthMetrics)
		if effectiveDSN != "" {
			m = insertIntoServiceSection(m, dsnEnvLine(secretsPath))
		}
		if werr := os.WriteFile(healthCollectorSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing health-collector service unit: %v\n", werr)
		}
	}

	// 5h. Materialize the token-scraper service (Claude Code session JSONL
	// tailer, long-running poller). Previously managed only by the internal
	// `teamster start` supervisor, which silently never got re-invoked on
	// upgrade whenever grafana-mode=external (see
	// installer-grafana-gate-token-scraper WU) — moved to a proper systemd
	// unit, same pattern as health-collector: Type=simple, no timer,
	// Restart=on-failure so systemd itself relaunches it on crash.
	tokenScraperSvcTmpl := filepath.Join(*basedir, "etc", "teamster-token-scraper.service.tmpl")
	tokenScraperSvcOut := filepath.Join(*basedir, "etc", "teamster-token-scraper.service")
	if data, err := os.ReadFile(tokenScraperSvcTmpl); err == nil {
		user := currentUsername()
		m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
		m = strings.ReplaceAll(m, "__USER__", user)
		if werr := os.WriteFile(tokenScraperSvcOut, []byte(m), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: writing token-scraper service unit: %v\n", werr)
		}
	}

	// 5i. Materialize the otelcol/prometheus/grafana supervisor-group services
	// (wh2-supervisor-systemd-units — reboot survival for the group that
	// previously had no systemd unit at all). Each unit's ExecStart runs
	// `teamster start --exec=<name>`, an exec-wrapper that loads config,
	// renders it, and syscall.Execs the real binary in place — so, unlike
	// hookd's own unit, no port/retention/etc. values are baked in here at
	// all: every component-specific value is computed fresh in Go at exec
	// time, from the same cfg this installer itself reads. Materialisation
	// here is therefore just __BASEDIR__/__USER__, identical in shape for all
	// three, and unconditional like every other unit — lib/installrunner.sh
	// decides whether to install/enable, mask-aware, per unit_is_masked.
	for _, name := range []string{"otelcol", "prometheus", "grafana"} {
		svcTmpl := filepath.Join(*basedir, "etc", "teamster-"+name+".service.tmpl")
		svcOut := filepath.Join(*basedir, "etc", "teamster-"+name+".service")
		if data, err := os.ReadFile(svcTmpl); err == nil {
			user := currentUsername()
			m := strings.ReplaceAll(string(data), "__BASEDIR__", *basedir)
			m = strings.ReplaceAll(m, "__USER__", user)
			if werr := os.WriteFile(svcOut, []byte(m), 0o644); werr != nil {
				fmt.Fprintf(os.Stderr, "warning: writing %s service unit: %v\n", name, werr)
			}
		}
	}

	// Write <basedir>/etc/teamster.yaml with the resolved topology. Runs in both
	// wire and stage-only modes so operators can inspect the config before wiring.
	writeYAMLConfig(yamlParams{
		basedir:            *basedir,
		hookdPort:          port,
		hookdMode:          *hookdMode,
		storeDSN:           effectiveDSN,
		storeMode:          *storeMode,
		otelcolMode:        *otelcolMode,
		promMode:           *prometheusMode,
		grafanaMode:        *grafanaMode,
		prometheusEndpoint: *prometheusEndpoint,
		grafanaEndpoint:    *grafanaEndpoint,
		relayMode:          *relayMode,
		relayTarget:        *relayTarget,
		replPushRemote:     *replPushRemote,
		env:                *env,
		ports:              ports,
		otelHTTP:           otelHTTPPort,
		otelCodexHTTP:      otelCodexHTTPPort,
		mailboxChannel:     *mailboxChannel,
	})

	// Merge backup: section into teamster.yaml. Runs AFTER writeYAMLConfig so the
	// file exists. On fresh install, appends a full backup: block with operator-
	// supplied values. On upgrade, existing backup section is left untouched.
	teamsterYAMLPath := filepath.Join(*basedir, "etc", "teamster.yaml")
	if err := mergeBackupSection(teamsterYAMLPath, *basedir, *backupDir, *backupSchedule); err != nil {
		fmt.Fprintf(os.Stderr, "warning: merging backup section into teamster.yaml: %v\n", err)
	}

	if !*wire {
		binPath := filepath.Join(*basedir, "bin")
		hookBin := filepath.Join(*basedir, "bin", "teamster")
		hookServerURL := fmt.Sprintf("http://%s:%d/event", hubHost(), port)
		dataDir := filepath.Join(*basedir, "var")
		fragmentPath := filepath.Join(*basedir, "etc", "settings.fragment.json")
		if err := writeSettingsFragment(fragmentPath, hookBin, hookServerURL, dataDir, port); err != nil {
			fmt.Fprintf(os.Stderr, "warning: writing settings fragment: %v\n", err)
		}
		fmt.Printf("\nTeamster staged to: %s (stage-only — no global state modified)\n\n  bin:      %s\n  fragment: %s\n\n",
			*basedir, binPath, fragmentPath)
		return nil
	}

	// 6. Merge hooks into ~/.claude/settings.json.
	home := homeDir()
	hookBin := filepath.Join(*basedir, "bin", "teamster")
	statuslineBin := filepath.Join(*basedir, "lib", "scripts", "teamster-statusline.py")
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	dataDir := filepath.Join(*basedir, "var")
	extraVars := map[string]string{}
	if effectiveDSN != "" {
		extraVars["TEAMSTER_STORE_DSN"] = effectiveDSN
	}
	if *env != "" {
		extraVars["TEAMSTER_ENV"] = *env
	}
	if *prometheusRetention != "" {
		extraVars["TEAMSTER_PROMETHEUS_RETENTION"] = *prometheusRetention
	}
	if *prometheusRetentionSize != "" {
		extraVars["TEAMSTER_PROMETHEUS_RETENTION_SIZE"] = *prometheusRetentionSize
	}
	if *hookdMode != "" {
		extraVars["TEAMSTER_HOOKD_MODE"] = *hookdMode
	}
	if ports.prometheus != 0 {
		extraVars["TEAMSTER_PROMETHEUS_PORT"] = fmt.Sprintf("%d", ports.prometheus)
	}
	if ports.healthMetrics != 0 {
		extraVars["TEAMSTER_HEALTH_METRICS_PORT"] = fmt.Sprintf("%d", ports.healthMetrics)
	}
	if ports.grafana != 0 {
		extraVars["TEAMSTER_GRAFANA_PORT"] = fmt.Sprintf("%d", ports.grafana)
	}
	if ports.otelGRPC != 0 {
		extraVars["TEAMSTER_OTEL_GRPC_PORT"] = fmt.Sprintf("%d", ports.otelGRPC)
	}
	if otelHTTPPort != 0 {
		extraVars["TEAMSTER_OTEL_HTTP_PORT"] = fmt.Sprintf("%d", otelHTTPPort)
	}
	// OTEL SDK vars: written whenever otelcol is install-mode (local collector)
	// or an external endpoint is given via --otelcol-endpoint.
	if *otelcolMode == "install" || *otelcolEndpoint != "" {
		extraVars["OTEL_EXPORTER_OTLP_PROTOCOL"] = "grpc"
		extraVars["OTEL_METRICS_EXPORTER"] = "otlp"
		extraVars["OTEL_METRIC_EXPORT_INTERVAL"] = "30000"
		extraVars["OTEL_LOGS_EXPORTER"] = "otlp"
		extraVars["OTEL_LOGS_EXPORT_INTERVAL"] = "10000"
		extraVars["OTEL_LOG_TOOL_DETAILS"] = "1"
		extraVars["OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"] = "cumulative"
		envLabel := *env
		if envLabel == "" {
			envLabel = "production"
		}
		extraVars["OTEL_RESOURCE_ATTRIBUTES"] = fmt.Sprintf("deployment.environment=%s", envLabel)
		extraVars["CLAUDE_CODE_ENABLE_TELEMETRY"] = "1"
	}
	// The mod verdict decides whether subagentStatusLine is wired, so it must
	// be on disk before the settings merge (and before installPlugin copies).
	applyModFloor(*basedir)
	if err := mergeSettings(settingsPath, hookBin, statuslineBin, ports.hookServerURL, dataDir, port, extraVars, domainCfg, modes, ports, modAvailable(*basedir)); err != nil {
		return fmt.Errorf("merging settings.json: %w", err)
	}

	// 7. Register MCP servers.
	activityBin := filepath.Join(*basedir, "bin", "activity-mcp")
	registerMCPServer("activity", activityBin)
	// wms, roster, health and mailbox are served by hookd, which identifies
	// each call from its own PreToolUse hook. registerMCPServerHTTP replaces a
	// stdio entry left by an older install. The wms-mcp binary stays for Codex,
	// which runs it over stdio; roster-mcp and health-mcp stay for any operator
	// who registers them by hand, and refuse what they cannot attribute.
	hubBase := strings.TrimSuffix(strings.TrimRight(ports.hookServerURL, "/"), "/event")
	for _, name := range toolgrants.HubHTTPServers {
		registerMCPServerHTTP(name, ports.hookServerURL)
	}
	wmsURL, rosterURL, healthURL := hubBase+"/mcp/wms", hubBase+"/mcp/roster", hubBase+"/mcp/health"

	// 8. Write/merge ~/.claude/CLAUDE.md.
	claudeMDPath := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := mergeClaudeMD(claudeMDPath); err != nil {
		return fmt.Errorf("updating CLAUDE.md: %w", err)
	}

	// 9. Register plugin: marketplace add + direct enabledPlugins merge.
	pluginDir := filepath.Join(*basedir, "lib", "plugin")
	pluginStatus := installPlugin(pluginDir, settingsPath)

	// 10. Add basedir/bin to PATH in ~/.bashrc if not already present.
	binPath := filepath.Join(*basedir, "bin")
	if err := addToPath(filepath.Join(home, ".bashrc"), binPath); err != nil {
		fmt.Fprintf(os.Stderr, "warning: updating .bashrc: %v\n", err)
	}

	// 11. Wire Codex CLI, if present and not explicitly disabled. Graceful,
	// opposite polarity from Claude Code's hard requirement above (probe.sh)
	// — a host without Codex installs unchanged, informational only.
	codexStatus := "not detected — skipped"
	switch *codexMode {
	case "none":
		codexStatus = "skipped (--codex-mode=none)"
		dlog("INFO", "teamster-install.codex", "codex-mode=none — skipping by explicit operator request")
	default:
		codexVersion, probeErr := probeCodex()
		switch {
		case probeErr != nil && *codexMode == "install":
			dlog("ERROR", "teamster-install.codex", "--codex-mode=install but codex not found in PATH", "err", probeErr.Error())
			return fmt.Errorf("--codex-mode=install requires the codex CLI in PATH: %w", probeErr)
		case probeErr != nil:
			dlog("INFO", "teamster-install.codex", "codex not found in PATH — skipping (informational)")
		default:
			dlog("INFO", "teamster-install.codex", "codex detected", "version", codexVersion)
			if err := wireCodex(*basedir, home, effectiveDSN, ports.hookServerURL, hubHost(), *env, otelCodexHTTPPort); err != nil {
				return fmt.Errorf("wiring codex: %w", err)
			}
			codexStatus = fmt.Sprintf("wired (codex %s)", codexVersion)
		}
	}

	// 12. Print summary. teammateMode is reported, never written
	// (RECOMMENDATION.md §3.1-C): the installer supports every backend and
	// only tells the operator which shape this host's teammates will take.
	_, teammateModeStatus := teammatemode.Report(home, os.Getenv)
	dlog("INFO", "teamster-install.teammate-mode", "effective teammateMode", "resolved", teammateModeStatus)
	fmt.Printf(`
Teamster installed to: %s

  bin:           %s
  var:           %s
  hookd port:    %d
  hook binary:   %s
  MCP activity:  %s
  MCP wms:       %s
  MCP roster:    %s
  MCP health:    %s
  settings:      %s (merged)
  CLAUDE.md:     %s (updated)
  plugin:        %s
  codex:         %s
  teammateMode:  %s

Start hookd:     %s
Watch activity:  %s
`,
		*basedir,
		binPath, dataDir,
		port, hookBin, activityBin, wmsURL, rosterURL, healthURL,
		settingsPath, claudeMDPath, pluginStatus, codexStatus, teammateModeStatus,
		filepath.Join(*basedir, "bin", "hookd"),
		filepath.Join(*basedir, "bin", "feed"),
	)

	return nil
}

// probeCodex detects the codex CLI in PATH and returns its reported version.
// Graceful, opposite polarity from the hard `claude` requirement enforced
// upstream in install.sh/lib/installrunner.sh: a host without Codex is a
// normal, expected case, not an error — the caller decides what "not found"
// means (an informational skip by default, or a hard error when
// --codex-mode=install explicitly demanded it).
func probeCodex() (string, error) {
	codexPath, err := exec.LookPath("codex")
	if err != nil {
		return "", err
	}
	out, err := exec.Command(codexPath, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("codex --version: %w", err)
	}
	// Live output is "codex-cli 0.137.0\n" — take the trailing field so a
	// banner wording change upstream doesn't break parsing.
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return strings.TrimSpace(string(out)), nil
	}
	return fields[len(fields)-1], nil
}

// wireCodex writes everything Teamster owns in Codex's config.toml (MCP
// servers, OTEL export, hooks + trust state) plus AGENTS.md and skills,
// using internal/codexconfig's shared backup+doctor-gate machinery — every
// config.toml write it makes is already individually gated and rolled back
// on failure, so this function's only job is sequencing, not safety.
//
// Called only after probeCodex confirms codex is on PATH. otelCodexHTTPPort
// of 0 means otelcol isn't running (--otelcol-mode != install) — there's no
// collector to point Codex's [otel] export at, so that step is skipped
// rather than writing a config Codex would export into a black hole.
func wireCodex(basedir, home, storeDSN, hookServerURL, host, env string, otelCodexHTTPPort int) error {
	configPath := codexconfig.DefaultConfigPath(home)
	codexHome := filepath.Dir(configPath)

	specs := codexconfig.TeamsterMCPServerSpecs(basedir, storeDSN, hookServerURL, host)
	if _, err := codexconfig.WriteMCPServers(configPath, specs); err != nil {
		return fmt.Errorf("mcp servers: %w", err)
	}

	if otelCodexHTTPPort != 0 {
		envLabel := env
		if envLabel == "" {
			envLabel = "production"
		}
		otelEndpoint := fmt.Sprintf("http://localhost:%d", otelCodexHTTPPort)
		if _, err := codexconfig.WriteOtelConfig(configPath, codexconfig.TeamsterOtelSpec(otelEndpoint, envLabel)); err != nil {
			return fmt.Errorf("otel config: %w", err)
		}
	}

	skillsSrc := filepath.Join(basedir, "lib", "codex-plugin", "skills")
	if _, err := codexconfig.InstallSkills(skillsSrc, codexHome); err != nil {
		return fmt.Errorf("skills: %w", err)
	}
	if err := mergeCodexAgentsMD(basedir, codexHome); err != nil {
		return fmt.Errorf("AGENTS.md: %w", err)
	}

	hookSpecs := codexconfig.TeamsterHookSpecs(basedir, codexconfig.DefaultHookTimeoutSec)
	if _, err := codexconfig.WriteHooks(configPath, hookSpecs); err != nil {
		return fmt.Errorf("hooks: %w", err)
	}

	return nil
}

// registerMCPServer ensures the named MCP server is registered with the correct
// command and that no stale entry in a higher-precedence scope shadows it.
//
// Claude Code resolves MCP servers from three scopes (highest precedence first):
//
//	local   ~/.mcp.json           `claude mcp remove --scope local` is cwd-relative
//	project ~/.claude/mcp.json    `claude mcp remove --scope project` is cwd-relative
//	user    ~/.claude.json        `claude mcp remove --scope user` works globally
//
// Because local and project removal via CLI depends on cwd, we edit those files
// directly (removeMCPFromFile). For user scope we use the CLI as normal.
func registerMCPServer(name, desiredBin string) {
	home := homeDir()

	type scopeFile struct {
		scope string
		path  string
	}
	scopeFiles := []scopeFile{
		{"local", filepath.Join(home, ".mcp.json")},
		{"project", filepath.Join(home, ".claude", "mcp.json")},
		{"user", filepath.Join(home, ".claude.json")},
	}

	needsAdd := true
	for _, sf := range scopeFiles {
		cmd := readMCPCommand(sf.path, name)
		if cmd == "" {
			continue
		}
		if cmd == desiredBin && sf.scope == "user" {
			needsAdd = false
			continue
		}
		// Stale or shadowing entry — remove it.
		fmt.Printf("MCP server %q: removing stale entry from %s scope (%s)\n  old: %s\n", name, sf.scope, sf.path, cmd)
		switch sf.scope {
		case "local", "project":
			if err := removeMCPFromFile(sf.path, name); err != nil {
				fmt.Printf("Warning: could not remove MCP %q from %s: %v\n", name, sf.path, err)
			}
		default:
			rmCmd := exec.Command("claude", "mcp", "remove", "--scope", "user", name)
			rmCmd.Stdout = os.Stdout
			rmCmd.Stderr = os.Stderr
			if err := rmCmd.Run(); err != nil {
				fmt.Printf("Warning: could not remove MCP %q from %s scope: %v\n", name, sf.scope, err)
			}
		}
		needsAdd = true
	}

	if !needsAdd {
		fmt.Printf("MCP server %q: up to date (%s)\n", name, desiredBin)
		return
	}

	addJSON := fmt.Sprintf(`{"type":"stdio","command":%q}`, desiredBin)
	claudePath, lookErr := exec.LookPath("claude")
	if lookErr != nil {
		fmt.Printf("\nNote: MCP server %q — claude not found in PATH.\n", name)
		fmt.Printf("Run manually:\n  claude mcp add-json --scope user %s '%s'\n\n", name, addJSON)
		return
	}

	// Back up ~/.claude.json before invoking the claude CLI, which writes it
	// directly — this installer doesn't control that write itself, so the
	// backup has to happen just before the external command, not around an
	// os.WriteFile call it doesn't own.
	userScopePath := filepath.Join(home, ".claude.json")
	if _, err := installbackup.Backup(userScopePath); err != nil {
		fmt.Printf("Warning: could not back up %s before claude mcp add-json: %v\n", userScopePath, err)
	}

	var errBuf strings.Builder
	addCmd := exec.Command(claudePath, "mcp", "add-json", "--scope", "user", name, addJSON)
	addCmd.Stdout = os.Stdout
	addCmd.Stderr = &errBuf
	if err := addCmd.Run(); err != nil {
		fmt.Printf("\nNote: MCP server %q — claude exec failed: %v\n", name, err)
		if s := strings.TrimSpace(errBuf.String()); s != "" {
			fmt.Printf("  stderr: %s\n", s)
		}
		fmt.Printf("Run manually:\n  claude mcp add-json --scope user %s '%s'\n\n", name, addJSON)
	}
}

// removeMCPFromFile removes the named server from the mcpServers object in a
// JSON config file. No-op if the file doesn't exist or the server isn't in it.
func removeMCPFromFile(path, name string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	raw, ok := doc["mcpServers"]
	if !ok {
		return nil
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil {
		return fmt.Errorf("parse mcpServers in %s: %w", path, err)
	}
	if _, exists := servers[name]; !exists {
		return nil
	}
	delete(servers, name)
	updated, err := json.MarshalIndent(servers, "", "  ")
	if err != nil {
		return err
	}
	doc["mcpServers"] = updated
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if _, err := installbackup.Backup(path); err != nil {
		fmt.Printf("Warning: could not back up %s before write: %v\n", path, err)
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// readMCPURL returns the configured url for the named MCP server in an MCP
// config file, or "" if absent or not an HTTP entry.
func readMCPURL(claudeJSONPath, name string) string {
	data, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		return ""
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	raw, ok := doc["mcpServers"]
	if !ok {
		return ""
	}
	var servers map[string]struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &servers); err != nil {
		return ""
	}
	return servers[name].URL
}

// registerMCPServerHTTP is the HTTP-transport analogue of registerMCPServer: it
// registers name as {"type":"http","url":"<hub>/mcp/<name>"} in user scope and
// removes stale entries (stdio or a different URL) from every scope. hookURL may
// be the hub base URL or the /event endpoint URL; a trailing /event is stripped.
func registerMCPServerHTTP(name, hookURL string) {
	home := homeDir()
	base := strings.TrimSuffix(strings.TrimRight(hookURL, "/"), "/event")
	desiredURL := base + "/mcp/" + name

	type scopeFile struct {
		scope string
		path  string
	}
	scopeFiles := []scopeFile{
		{"local", filepath.Join(home, ".mcp.json")},
		{"project", filepath.Join(home, ".claude", "mcp.json")},
		{"user", filepath.Join(home, ".claude.json")},
	}

	needsAdd := true
	for _, sf := range scopeFiles {
		cmd := readMCPCommand(sf.path, name)
		url := readMCPURL(sf.path, name)
		if cmd == "" && url == "" {
			continue
		}
		if cmd == "" && url == desiredURL && sf.scope == "user" {
			needsAdd = false
			continue
		}
		old := cmd
		if old == "" {
			old = url
		}
		fmt.Printf("MCP server %q: removing stale entry from %s scope (%s)\n  old: %s\n", name, sf.scope, sf.path, old)
		switch sf.scope {
		case "local", "project":
			if err := removeMCPFromFile(sf.path, name); err != nil {
				fmt.Printf("Warning: could not remove MCP %q from %s: %v\n", name, sf.path, err)
			}
		default:
			rmCmd := exec.Command("claude", "mcp", "remove", "--scope", "user", name)
			rmCmd.Stdout = os.Stdout
			rmCmd.Stderr = os.Stderr
			if err := rmCmd.Run(); err != nil {
				fmt.Printf("Warning: could not remove MCP %q from %s scope: %v\n", name, sf.scope, err)
			}
		}
		needsAdd = true
	}

	if !needsAdd {
		fmt.Printf("MCP server %q: up to date (%s)\n", name, desiredURL)
		return
	}

	addJSON := fmt.Sprintf(`{"type":"http","url":%q}`, desiredURL)
	claudePath, lookErr := exec.LookPath("claude")
	if lookErr != nil {
		fmt.Printf("\nNote: MCP server %q — claude not found in PATH.\n", name)
		fmt.Printf("Run manually:\n  claude mcp add-json --scope user %s '%s'\n\n", name, addJSON)
		return
	}

	userScopePath := filepath.Join(home, ".claude.json")
	if _, err := installbackup.Backup(userScopePath); err != nil {
		fmt.Printf("Warning: could not back up %s before claude mcp add-json: %v\n", userScopePath, err)
	}

	var errBuf strings.Builder
	addCmd := exec.Command(claudePath, "mcp", "add-json", "--scope", "user", name, addJSON)
	addCmd.Stdout = os.Stdout
	addCmd.Stderr = &errBuf
	if err := addCmd.Run(); err != nil {
		fmt.Printf("\nNote: MCP server %q — claude exec failed: %v\n", name, err)
		if s := strings.TrimSpace(errBuf.String()); s != "" {
			fmt.Printf("  stderr: %s\n", s)
		}
		fmt.Printf("Run manually:\n  claude mcp add-json --scope user %s '%s'\n\n", name, addJSON)
	}
}

// readMCPCommand returns the currently registered command for the named MCP server,
// or "" if not found or unreadable.
func readMCPCommand(claudeJSONPath, name string) string {
	data, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		return ""
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	raw, ok := doc["mcpServers"]
	if !ok {
		return ""
	}
	var servers map[string]struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &servers); err != nil {
		return ""
	}
	return servers[name].Command
}

// copyFile copies src to dst with the given mode, creating parent dirs as needed.
// Uses write-then-rename so that replacing a running binary (e.g. activity-mcp held
// open by a live Claude session) succeeds: the rename swaps inodes atomically and
// the OS keeps the old inode alive for the running process.
func copyFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// copyTreeStats counts what copyTreeCounting moved. Used for trace summaries.
type copyTreeStats struct {
	files    int
	dirs     int
	symlinks int
}

// copyTreeCounting is copyTree with a return-by-value counter.
// pruneOrphanDashboards deletes *.json files in <dst>/etc/grafana/dashboards
// that are not present in <skelRoot>/etc/grafana/dashboards — skel is the
// authoritative dashboard set, so a reinstall drops dashboards retired
// upstream. Scoped to that single directory; other BASEDIR files are never
// touched. Returns the number of files removed. A missing dst dir (fresh
// install before the copy, or no grafana assets) is not an error.
func pruneOrphanDashboards(skelRoot, dst string) (int, error) {
	skelDash := filepath.Join(skelRoot, "etc", "grafana", "dashboards")
	dstDash := filepath.Join(dst, "etc", "grafana", "dashboards")

	keep := map[string]bool{}
	skelEntries, err := os.ReadDir(skelDash)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil // skel ships no dashboards — nothing authoritative to mirror
		}
		return 0, err
	}
	for _, e := range skelEntries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".json" {
			keep[e.Name()] = true
		}
	}

	dstEntries, err := os.ReadDir(dstDash)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	for _, e := range dstEntries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		if keep[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(dstDash, e.Name())); err != nil {
			return removed, fmt.Errorf("remove orphan dashboard %s: %w", e.Name(), err)
		}
		removed++
	}
	return removed, nil
}

// ownedPluginTrees are the BASEDIR-relative dirs whose contents the installer
// owns outright: skel is authoritative, so anything there that skel no longer
// ships is stale and pruned. Nothing writes runtime state into them.
var ownedPluginTrees = []string{
	filepath.Join("lib", "plugin"),
	filepath.Join("lib", ".claude-plugin"),
	filepath.Join("lib", "codex-plugin"),
}

// pruneExtraneous removes every entry under dst that has no counterpart (by
// relative path) under src, so that after a copy of src over dst, dst mirrors
// src. A missing src is an error rather than "prune everything"; a missing dst
// is a no-op. Returns the number of top-most entries removed.
func pruneExtraneous(src, dst string) (int, error) {
	if src == "" || dst == "" || filepath.Clean(dst) == string(filepath.Separator) {
		return 0, fmt.Errorf("refusing to prune with src=%q dst=%q", src, dst)
	}
	if info, err := os.Stat(src); err != nil {
		return 0, fmt.Errorf("prune source %s: %w", src, err)
	} else if !info.IsDir() {
		return 0, fmt.Errorf("prune source %s is not a directory", src)
	}
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		return 0, nil
	}
	removed := 0
	err := filepath.WalkDir(dst, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dst {
			return nil
		}
		rel, err := filepath.Rel(dst, path)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(src, rel)); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove stale %s: %w", path, err)
		}
		removed++
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return removed, err
}

func copyTreeCounting(src, dst string) (copyTreeStats, error) {
	var stats copyTreeStats
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(linkTarget, target); err != nil {
				return fmt.Errorf("symlink %s -> %s: %w", target, linkTarget, err)
			}
			stats.symlinks++
			return nil
		}
		if info.IsDir() {
			stats.dirs++
			return os.MkdirAll(target, 0o755)
		}
		stats.files++
		return copyFile(path, target, info.Mode())
	})
	return stats, err
}

// copyTree recursively copies the contents of src into dst.
// Symlinks are preserved as symlinks (link target copied verbatim, never
// dereferenced) so trees containing intentionally broken links — e.g. the
// Grafana production tarball's plugins-bundled/.../node_modules/@grafana/*
// links into a packages/ dir absent from the release artifact — copy cleanly.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(linkTarget, target); err != nil {
				return fmt.Errorf("symlink %s -> %s: %w", target, linkTarget, err)
			}
			return nil
		}
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target, info.Mode())
	})
}

// addToPath appends an export line to rcFile if binDir is not already in PATH there.
func addToPath(rcFile, binDir string) error {
	data, _ := os.ReadFile(rcFile)
	if strings.Contains(string(data), binDir) {
		return nil
	}
	f, err := os.OpenFile(rcFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n# Teamster\nexport PATH=%q\n", binDir+":$PATH")
	return err
}

// allocatedPorts tracks ports returned by findFreePort within a single install
// run so sequential calls never return the same port (self-collision).
var allocatedPorts = map[int]bool{}

// findFreePort returns the first available TCP port in [start, start+100)
// that has not already been allocated in this install run.
func findFreePort(start int) int {
	for port := start; port < start+100; port++ {
		if allocatedPorts[port] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err == nil {
			ln.Close()
			allocatedPorts[port] = true
			return port
		}
	}
	return start
}

// hubHost returns the machine's hostname for use in hub-side URLs. It falls
// back to "localhost" when os.Hostname() errors or returns empty, so installs
// on hosts without a resolvable name still work — the operator can always
// override via --hookd-endpoint. hookd binds all interfaces (*:9125), so a
// hostname-based URL works for both local sessions and remote clients.
func hubHost() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "localhost"
}

// hookEntry is a single hook command within a hook event's matcher block.
type hookEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// hookMatcher is one element of the per-event hooks array.
type hookMatcher struct {
	Matcher string      `json:"matcher"`
	Hooks   []hookEntry `json:"hooks"`
}

// hookEventNames is the full set of Claude Code hook events Teamster wires
// itself into, shared by both the live-settings merge and the fragment
// writer so the two paths can never drift apart. SubagentStart/SubagentStop
// fire for Agent-tool (Task tool) subagent spawns and also for Agent Teams
// teammates; for a teammate both fire again on every turn-resume, so they are
// per turn, not once per teammate (see CLAUDE.md Pitfalls). TeammateIdle is
// the only push signal for teammate idle transitions; TaskCompleted fires per
// in_progress task at turn end.
var hookEventNames = []string{
	"UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop",
	"SubagentStart", "SubagentStop", "TeammateIdle", "TaskCompleted",
}

// mergeSettings reads settings.json, applies the domain-named server flags
// (--prometheus-url / --otlp-endpoint / --grafana-url / --teamster-server)
// per the 4-case decision tree from the operator's brief, removes the legacy
// CLAUDE_HOOK_SERVER per [[pre-release-state]], applies extraVars
// unconditionally for operator-supplied values like TEAMSTER_STORE_DSN, then
// writes the file back (or short-circuits when content is byte-identical).
//
// extraVars are written unconditionally (overwrite); use for values that must
// match install flags exactly.
//
// hookServerURL and dataDir are the installer-computed defaults used when
// neither --teamster-server is given nor a key is preserved by the invariant.
// They feed into the domain-flag dispatch indirectly: --teamster-server's
// flag-absent + bundle-absent + key-absent branch (case 4: no-op) means the
// installer's own URL still wins as a final fallback applied here.
func mergeSettings(path, hookBin, statuslineBin, hookServerURL, dataDir string, port int, extraVars map[string]string, cfg domainConfig, modes modeConfig, ports portConfig, modAvail bool) error {
	_ = port          // kept in signature for symmetry; URL already encodes port
	_ = hookServerURL // carried via ports.hookServerURL; kept for call-site readability
	dtrace("teamster-install.merge", ">>", "mergeSettings", "path", path)
	defer dtrace("teamster-install.merge", "<<", "mergeSettings")

	var settings map[string]interface{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			dlog("ERROR", "teamster-install.merge", "parse settings.json failed", "err", err.Error())
			return fmt.Errorf("parsing existing settings.json: %w", err)
		}
		dlog("INFO", "teamster-install.merge", "loaded existing settings", "size", fmt.Sprintf("%d", len(data)))
	} else {
		settings = make(map[string]interface{})
		dlog("INFO", "teamster-install.merge", "no existing settings.json — starting fresh")
	}

	env, _ := settings["env"].(map[string]interface{})
	if env == nil {
		env = make(map[string]interface{})
	}
	env["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"] = "1"

	// Domain-named server dispatch per operator's 4-case decision tree.
	for _, spec := range domainSpecs(cfg, modes, ports) {
		applyDomainServer(env, spec)
	}

	// TEAMSTER_DATA_DIR: not a domain-server concept — it's an installer-local
	// path. Apply the same "write if absent, preserve+WARN if mismatched"
	// behavior the Round 0 trace established. No flag controls this.
	applyDataDir(env, dataDir)

	// Legacy CLAUDE_HOOK_SERVER: always removed when installer writes,
	// per [[pre-release-state]] (no backward compat).
	removeLegacyKey(env, "CLAUDE_HOOK_SERVER")

	for k, v := range extraVars {
		old, hadOld := env[k]
		env[k] = v
		// Redact before logging: TEAMSTER_STORE_DSN carries the password.
		// Redact is a no-op for the non-secret vars (ports, env labels).
		dlog("INFO", "teamster-install.merge", "extra var written",
			"key", k,
			"existing", redact.Redact(stringifyEnvVal(old, hadOld)),
			"incoming", redact.Redact(v),
			"decision", "overwrite",
			"final", redact.Redact(v),
		)
	}
	settings["env"] = env

	perms, _ := settings["permissions"].(map[string]interface{})
	if perms == nil {
		perms = make(map[string]interface{})
	}
	allowList, _ := perms["allow"].([]interface{})
	existingPerms := make(map[string]bool)
	for _, v := range allowList {
		if s, ok := v.(string); ok {
			existingPerms[s] = true
		}
	}
	for _, perm := range claudePermissionAllow() {
		if !existingPerms[perm] {
			allowList = append(allowList, perm)
		}
	}
	perms["allow"] = allowList
	settings["permissions"] = perms

	entry := hookMatcher{
		Matcher: "",
		Hooks:   []hookEntry{{Type: "command", Command: hookBin, Timeout: 10}},
	}
	hooks, _ := settings["hooks"].(map[string]interface{})
	if hooks == nil {
		hooks = make(map[string]interface{})
	}
	for _, event := range hookEventNames {
		hooks[event] = mergeHookEvent(hooks[event], entry, hookBin)
	}
	settings["hooks"] = hooks

	applyHostName(env)

	// statusLine + subagentStatusLine: forward Claude Code's exact,
	// plan-aware context_window_size to hookd's POST /context (see
	// context-window-detection.md), chaining any pre-existing operator
	// command so their own display keeps working. Non-destructive, same
	// wrap-don't-clobber pattern as hooks above.
	applyStatusLine(settings, env, "statusLine", statuslineBin, "TEAMSTER_STATUSLINE_CHAIN")
	applySubagentStatusLine(settings, env, statuslineBin, modAvail)

	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	final := append(out, '\n')
	// settings.json carries TEAMSTER_STORE_DSN (incl. password) in env on a wired
	// managed-mode install, so it must be owner-only. Claude Code reads it as the
	// owner, so 0600 is safe.
	// No-op-write short-circuit: if post-merge bytes match what's already on
	// disk, skip the write so mtime stays put. Lets external watchers
	// distinguish "installer ran and changed settings.json" from "installer
	// ran but had no changes to apply." Locked with @wizard. Still narrow a
	// pre-existing wider file even on the no-op path — a re-install must not
	// leave the DSN world-readable.
	if existing, rerr := os.ReadFile(path); rerr == nil && bytes.Equal(existing, final) {
		dlog("INFO", "teamster-install.merge", "settings.json unchanged (no-op)",
			"bytes", fmt.Sprintf("%d", len(final)),
		)
		return os.Chmod(path, 0o600)
	}
	if _, err := installbackup.Backup(path); err != nil {
		dlog("WARN", "teamster-install.merge", "backup settings.json failed", "err", err.Error())
	}
	if err := os.WriteFile(path, final, 0o600); err != nil {
		dlog("ERROR", "teamster-install.merge", "write settings.json failed", "err", err.Error())
		return err
	}
	// WriteFile honors the mode only on create; a re-install over a pre-existing
	// wider file must still be narrowed to owner-only.
	if err := os.Chmod(path, 0o600); err != nil {
		dlog("ERROR", "teamster-install.merge", "chmod settings.json failed", "err", err.Error())
		return err
	}
	dlog("INFO", "teamster-install.merge", "wrote settings.json", "bytes", fmt.Sprintf("%d", len(final)))
	return nil
}

// applyDataDir writes TEAMSTER_DATA_DIR using the installer-computed path
// when the key is absent, and preserves an existing mismatched value with a
// WARN (Round 0 passthrough behavior). This is an installer-local concept
// without a corresponding --*-server flag.
func applyDataDir(env map[string]interface{}, dataDir string) {
	existing, exists := env["TEAMSTER_DATA_DIR"]
	if !exists {
		env["TEAMSTER_DATA_DIR"] = dataDir
		dlog("INFO", "teamster-install.merge", "data dir",
			"key", "TEAMSTER_DATA_DIR",
			"existing", "<absent>",
			"final", dataDir,
			"action", "default-write",
		)
		return
	}
	final, _ := existing.(string)
	level := "INFO"
	if final != dataDir {
		level = "WARN"
	}
	dlog(level, "teamster-install.merge", "data dir (preserved existing)",
		"key", "TEAMSTER_DATA_DIR",
		"existing", final,
		"final", final,
		"action", "preserve",
	)
}

func stringifyEnvVal(v interface{}, present bool) string {
	if !present {
		return "<absent>"
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// readExistingEnvVar reads a single key from the .env block of an existing settings.json.
// Returns the value and nil, or ("", nil) when the file or key is absent.
func readExistingEnvVar(settingsPath, key string) (string, error) {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return "", nil // file absent is not an error
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	env, _ := doc["env"].(map[string]interface{})
	val, _ := env[key].(string)
	return val, nil
}

// claudePermissionAllow is the permissions.allow list the installer
// writes to settings.json and the stage-only fragment.
func claudePermissionAllow() []string {
	return append(toolgrants.ClaudePermissionPatterns(),
		"Bash(*)", "Read(*)", "Write(*)", "Edit(*)", "WebSearch(*)", "WebFetch(*)")
}

// writeSettingsFragment writes BASEDIR/etc/settings.fragment.json with the env/hooks/permissions
// blocks that the operator would want to merge into ~/.claude/settings.json. Used in stage-only
// (--isolated) mode so the operator can inspect or merge manually without the installer
// touching their live settings.
func writeSettingsFragment(path, hookBin, hookServerURL, dataDir string, port int) error {
	_ = port
	entry := hookMatcher{
		Matcher: "",
		Hooks:   []hookEntry{{Type: "command", Command: hookBin, Timeout: 10}},
	}
	var matchers []hookMatcher
	matchers = append(matchers, entry)

	hookEvents := map[string]interface{}{}
	for _, event := range hookEventNames {
		hookEvents[event] = matchers
	}

	fragment := map[string]interface{}{
		"env": map[string]interface{}{
			"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS": "1",
			"TEAMSTER_HOOK_SERVER_URL":             hookServerURL,
			"TEAMSTER_DATA_DIR":                    dataDir,
		},
		"hooks": hookEvents,
		"permissions": map[string]interface{}{
			"allow": claudePermissionAllow(),
		},
	}
	out, err := json.MarshalIndent(fragment, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// mergeHookEvent returns the updated hook matchers slice for one event type.
func mergeHookEvent(existing interface{}, entry hookMatcher, hookBin string) []hookMatcher {
	var result []hookMatcher
	if existing != nil {
		b, _ := json.Marshal(existing)
		var matchers []hookMatcher
		if err := json.Unmarshal(b, &matchers); err == nil {
			for _, m := range matchers {
				if len(m.Hooks) == 1 && isTeamsterBinary(m.Hooks[0].Command) {
					continue
				}
				result = append(result, m)
			}
		}
	}
	return append([]hookMatcher{entry}, result...)
}

func isTeamsterBinary(cmd string) bool {
	return strings.HasSuffix(cmd, "/teamster") || cmd == "teamster"
}

// applyStatusLine wires statuslineBin into settings[key] (key is "statusLine"
// or "subagentStatusLine"), chaining any pre-existing non-Teamster command
// via the given env var — same non-destructive "wrap, don't clobber" pattern
// as mergeHookEvent/isTeamsterBinary for hooks. Idempotent: re-running the
// installer over its own previously-wired command leaves the chain var
// untouched rather than overwriting it with our own script's path.
//
// chainVar is a distinct env key per slot (TEAMSTER_STATUSLINE_CHAIN /
// TEAMSTER_SUBAGENT_STATUSLINE_CHAIN) because an operator's main and
// subagent statusline commands can legitimately differ.
func applyStatusLine(settings map[string]interface{}, env map[string]interface{}, key, statuslineBin, chainVar string) {
	existing, _ := settings[key].(map[string]interface{})
	existingCmd, _ := existing["command"].(string)

	if existingCmd != "" && !isTeamsterStatusline(existingCmd, statuslineBin) {
		env[chainVar] = existingCmd
	}

	settings[key] = map[string]interface{}{
		"type":            "command",
		"command":         statuslineBin,
		"refreshInterval": 10,
	}
}

func isTeamsterStatusline(cmd, statuslineBin string) bool {
	// Both names: an install made before the Python port has the .sh wired and
	// it must read as ours, not be saved as the operator's chain command.
	return cmd == statuslineBin || strings.HasSuffix(cmd, "/teamster-statusline.py") || strings.HasSuffix(cmd, "/teamster-statusline.sh")
}

// installPlugin registers the Teamster plugin and enables it in settings.json.
//
// pluginDir    — path to basedir/lib/plugin (must contain .claude-plugin/plugin.json).
// settingsPath — path to ~/.claude/settings.json to merge enabledPlugins into.
//
// Strategy:
//  1. Register basedir/lib (the marketplace root) via extraKnownMarketplaces and
//     known_marketplaces.json so Claude Code discovers the catalog.
//  2. Copy the plugin into the Claude Code plugin cache at the path Claude Code
//     expects (~/.claude/plugins/cache/teamster/teamster/unknown/).
//  3. Write the installed_plugins.json entry so Claude Code loads from cache.
//  4. Merge enabledPlugins in settings.json so the plugin is active.
//
// This bypasses `claude plugin install` which rejects local directory sources.
func installPlugin(pluginDir, settingsPath string) string {
	if _, err := os.Stat(filepath.Join(pluginDir, ".claude-plugin", "plugin.json")); err != nil {
		return "skipped (plugin directory not found at " + pluginDir + ")"
	}

	home := homeDir()
	marketplaceDir := filepath.Dir(pluginDir) // basedir/lib (contains .claude-plugin/marketplace.json)

	// Step 1: Register the marketplace in extraKnownMarketplaces (settings.json).
	if err := registerMarketplace(settingsPath, marketplaceDir); err != nil {
		fmt.Printf("\nNote: could not register marketplace in settings: %v\n", err)
	}

	// Step 2: Write known_marketplaces.json entry.
	knownPath := filepath.Join(home, ".claude", "plugins", "known_marketplaces.json")
	if err := writeKnownMarketplace(knownPath, marketplaceDir); err != nil {
		fmt.Printf("\nNote: could not update known_marketplaces.json: %v\n", err)
	}

	// Step 3: Copy plugin into the cache.
	cacheDir := filepath.Join(home, ".claude", "plugins", "cache", "teamster", "teamster", "unknown")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "failed (cannot create cache dir: " + err.Error() + ")"
	}
	if err := copyTree(pluginDir, cacheDir); err != nil {
		return "failed (cannot copy to cache: " + err.Error() + ")"
	}
	if _, err := pruneExtraneous(pluginDir, cacheDir); err != nil {
		return "failed (cannot prune stale cache entries: " + err.Error() + ")"
	}

	// Step 4: Write installed_plugins.json entry.
	installedPath := filepath.Join(home, ".claude", "plugins", "installed_plugins.json")
	if err := writeInstalledPlugin(installedPath, cacheDir); err != nil {
		fmt.Printf("\nNote: could not update installed_plugins.json: %v\n", err)
	}

	// Step 5: Enable in settings.json.
	if err := enablePluginInSettings(settingsPath, "teamster@teamster"); err != nil {
		fmt.Printf("\nNote: could not enable plugin in settings: %v\n", err)
		return "cached but enable failed (run: claude plugin install teamster@teamster --scope user)"
	}
	return pluginDir + " (cached and enabled)"
}

// registerMarketplace adds the teamster marketplace to extraKnownMarketplaces in settings.json.
func registerMarketplace(settingsPath, marketplaceDir string) error {
	var settings map[string]interface{}
	if data, err := os.ReadFile(settingsPath); err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			return err
		}
	} else {
		settings = make(map[string]interface{})
	}

	extra, _ := settings["extraKnownMarketplaces"].(map[string]interface{})
	if extra == nil {
		extra = make(map[string]interface{})
	}
	extra["teamster"] = map[string]interface{}{
		"source": map[string]interface{}{
			"source": "directory",
			"path":   marketplaceDir,
		},
	}
	settings["extraKnownMarketplaces"] = extra

	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(settingsPath, append(out, '\n'), 0o644)
}

// writeKnownMarketplace updates ~/.claude/plugins/known_marketplaces.json with the teamster entry.
func writeKnownMarketplace(path, marketplaceDir string) error {
	var known map[string]interface{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &known); err != nil {
			known = make(map[string]interface{})
		}
	} else {
		known = make(map[string]interface{})
	}

	known["teamster"] = map[string]interface{}{
		"source": map[string]interface{}{
			"source": "directory",
			"path":   marketplaceDir,
		},
		"installLocation": marketplaceDir,
		"lastUpdated":     "2026-01-01T00:00:00.000Z",
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := json.MarshalIndent(known, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// writeInstalledPlugin updates ~/.claude/plugins/installed_plugins.json with the teamster entry.
func writeInstalledPlugin(path, cacheDir string) error {
	type pluginInstall struct {
		Scope       string `json:"scope"`
		InstallPath string `json:"installPath"`
		Version     string `json:"version"`
		InstalledAt string `json:"installedAt"`
		LastUpdated string `json:"lastUpdated"`
	}
	type installedFile struct {
		Version int                        `json:"version"`
		Plugins map[string][]pluginInstall `json:"plugins"`
	}

	var installed installedFile
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &installed)
	}
	if installed.Version == 0 {
		installed.Version = 2
	}
	if installed.Plugins == nil {
		installed.Plugins = make(map[string][]pluginInstall)
	}

	now := "2026-01-01T00:00:00.000Z"
	installed.Plugins["teamster@teamster"] = []pluginInstall{{
		Scope:       "user",
		InstallPath: cacheDir,
		Version:     "unknown",
		InstalledAt: now,
		LastUpdated: now,
	}}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := json.MarshalIndent(installed, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// enablePluginInSettings merges pluginKey: true into the enabledPlugins map in settings.json.
func enablePluginInSettings(path, pluginKey string) error {
	var settings map[string]interface{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			return fmt.Errorf("parsing settings.json: %w", err)
		}
	} else {
		settings = make(map[string]interface{})
	}

	enabled, _ := settings["enabledPlugins"].(map[string]interface{})
	if enabled == nil {
		enabled = make(map[string]interface{})
	}
	enabled[pluginKey] = true
	settings["enabledPlugins"] = enabled

	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// Managed-block sentinels. Everything between them (inclusive) belongs to
// teamster and is replaced wholesale whenever it differs from the shipped
// activityProtocol; everything outside is the user's and is never touched.
// One block (not three) because the three sections are one protocol that
// refers to itself (Getting Started -> Activity Reporting -> Eight Rules);
// a user who wants a section gone edits it out of their own file's non-managed
// text or removes the whole block, rather than keeping a partial protocol.
// The "claude-md:" namespace lets a future second managed block coexist
// without making the file look like it has two blocks of this one.
const (
	claudeMDBeginPrefix = "<!-- teamster:begin claude-md:"
	claudeMDBegin       = claudeMDBeginPrefix + " managed block; replaced on every install, edit outside it -->"
	claudeMDEnd         = "<!-- teamster:end claude-md -->"
)

// maxLegacySectionLines bounds how far legacy matching looks for the end of a
// shipped section: the prefix search is O(n^2) in hashing work, so this caps a
// heading followed by thousands of user lines at a fixed cost (~50ms worst
// case). It MUST exceed the longest shipped section (130 lines vs 600 today);
// TestLegacySectionCapExceedsShippedSections enforces that.
const maxLegacySectionLines = 600

// legacyProtocolSections are SHA-256 hashes (see protocolSectionHash) of every
// revision of each activityProtocol section (Getting Started, Activity
// Reporting, Eight Rules) teamster has shipped, as the text of the section
// from its "## " heading to the end of its last line. Legacy migration only
// removes a section whose hash is listed here: an unlisted section under one
// of our headings was hand-edited (or is from an unknown fork) and is left
// alone. Whenever the text of ANY of the three sections changes, ADD the new
// text's hash and KEEP the old ones. Two tests enforce this:
// TestLegacyProtocolHashesCoverShippedText (current text) and
// TestLegacyProtocolHashesCoverGitHistory (every revision on any branch).
var legacyProtocolSections = map[string]bool{
	"d21b561bae74af7949342fa602f175b10a1649f188fc0019bbd01b1ed20638d7": true, // Getting Started
	"7813c6c294c25e40139afed7a3b33bad4ead18e5a3401af4c2cad5d53ced2da5": true, // Activity Reporting
	"292fcf5e1ca718589e45d29a72573c9ff31717693a626824f83f857b720a6162": true, // Activity Reporting, wms_claimWorkUnit bullet (cd882d8, wt/wmsclaim)
	"5fe90a671b347dad4ebf304bd0521f6cfe299dfa2db381c2fbd80f653efd4110": true, // Activity Reporting, condensed text written by skel/lib/scripts/remote-setup.sh
	"b5f9fddb2cc0f0e9e56d69366eed30ab647ac494347c7c4ef129c8b51363b10c": true, // Eight Rules, condensed RETIRED text written by remote-setup.sh (kept so it is adopted, not blamed on the user)
	"634c32c36710d53849d181e3ada282f18c7f2d46a42b3cb0da44b45671f89ff5": true, // Eight Rules, v0.1.0
	"4ebde71816751d6b7e84805a6e5ef3dab2f6c11fd352adbcceede417ade824a1": true, // Eight Rules, v0.4.0
	"29a3c0dc04492ae933155d71319ed535d46d285b550b1ab4c9467107165c3b9e": true, // Eight Rules, v0.4.0 + mailbox SendMessage-content row
}

var legacyProtocolHeadings = map[string]bool{
	"## Getting Started with Teamster":  true,
	"## Activity Reporting":             true,
	"## The Eight Rules of Agent Teams": true,
}

// protocolSectionHash hashes a section's text with CRLF normalised to LF and
// surrounding whitespace trimmed, so a CRLF round-trip or trailing blank
// lines do not defeat recognition.
func protocolSectionHash(span string) string {
	span = strings.ReplaceAll(span, "\r\n", "\n")
	sum := sha256.Sum256([]byte(strings.TrimSpace(span)))
	return hex.EncodeToString(sum[:])
}

// managedClaudeMDBlock renders the block. superseded lists the headings of
// older, user-edited teamster sections that survive elsewhere in the file; the
// block then says in-band that it is authoritative. Headings only, never line
// numbers, so the block's text depends on nothing that shifts when the user
// edits around it (that is what keeps a second install a byte-identical no-op).
func managedClaudeMDBlock(superseded ...string) string {
	var b strings.Builder
	b.WriteString(claudeMDBegin + "\n")
	if len(superseded) > 0 {
		quoted := make([]string, len(superseded))
		for i, h := range superseded {
			quoted[i] = "`" + h + "`"
		}
		b.WriteString(claudeMDNotePrefix + strings.Join(quoted, ", ") + claudeMDNoteSuffix)
	}
	b.WriteString(strings.Trim(activityProtocol, "\n") + "\n" + claudeMDEnd + "\n")
	return b.String()
}

const (
	claudeMDNotePrefix = "> Note: this file also contains an older, hand-edited copy of: "
	claudeMDNoteSuffix = ". This managed block is teamster's current protocol and is authoritative; where they disagree, this block wins.\n\n"
)

// claudeMDBundlePath is where, relative to BASEDIR (and to skel/), the
// managed block ships for remotes: install-remote.sh bundles it and the
// client-mode installer copies it, and skel/lib/scripts/claude-md-merge.py
// applies it to a remote's ~/.claude/CLAUDE.md the way mergeClaudeMD does
// here. The skel copy exists because client mode has no Go to render it;
// TestClaudeMDBundleFileIsCurrent keeps it equal to claudeMDBundle().
const claudeMDBundlePath = "lib/claude-md-block.json"

// claudeMDBundle renders the managed block and everything the Python port
// needs to place it exactly as mergeClaudeMD would.
func claudeMDBundle() ([]byte, error) {
	var hashes, headings []string
	for h := range legacyProtocolSections {
		hashes = append(hashes, h)
	}
	for h := range legacyProtocolHeadings {
		headings = append(headings, h)
	}
	sort.Strings(hashes)
	sort.Strings(headings)
	out, err := json.MarshalIndent(map[string]interface{}{
		"block":                    managedClaudeMDBlock(),
		"begin":                    claudeMDBegin,
		"begin_prefix":             claudeMDBeginPrefix,
		"end":                      claudeMDEnd,
		"protocol":                 strings.Trim(activityProtocol, "\n"),
		"note_prefix":              claudeMDNotePrefix,
		"note_suffix":              claudeMDNoteSuffix,
		"legacy_headings":          headings,
		"legacy_hashes":            hashes,
		"max_legacy_section_lines": maxLegacySectionLines,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func writeClaudeMDBundle(path string) error {
	b, err := claudeMDBundle()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// fenceMask reports, per line, whether it is a ``` fence delimiter or sits
// inside a fenced block, and whether the fences in the file are balanced. It
// is the single fence implementation: sentinel search and section search both
// use it, so they can never disagree about what is inside a code block.
func fenceMask(lines []string) (inside []bool, balanced bool) {
	inside = make([]bool, len(lines))
	open := false
	for i, l := range lines {
		if strings.HasPrefix(l, "```") {
			inside[i] = true
			open = !open
			continue
		}
		inside[i] = open
	}
	return inside, !open
}

// findManagedBlock returns the byte span [start,end) of the managed block
// (whole lines, including the end marker's newline). found=false with
// malformed=false means no sentinels at all; malformed=true means sentinels
// are present but not exactly one begin followed by one end. Sentinel text
// inside a code fence (a user documenting the format) is not a sentinel.
func findManagedBlock(content string) (start, end int, found, malformed bool) {
	lines := strings.SplitAfter(content, "\n")
	inside, _ := fenceMask(lines)
	begins, ends := 0, 0
	beginAt, endAt := -1, -1
	pos := 0
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !inside[i] {
			switch {
			case strings.HasPrefix(t, claudeMDBeginPrefix):
				begins++
				beginAt = pos
			case t == claudeMDEnd:
				ends++
				endAt = pos + len(line)
			}
		}
		pos += len(line)
	}
	if begins == 0 && ends == 0 {
		return 0, 0, false, false
	}
	if begins != 1 || ends != 1 || endAt <= beginAt {
		return 0, 0, false, true
	}
	return beginAt, endAt, true, false
}

// sectionSpan is one teamster-headed section: line indexes [from,to), where
// to is the next fence-aware column-0 "## " heading (or EOF).
type sectionSpan struct {
	title    string
	from, to int
}

// protocolSectionSpans finds every section under one of teamster's three
// headings. Shared by legacy migration and the drift-guard tests so they can
// never disagree about where a section ends.
func protocolSectionSpans(lines []string) []sectionSpan {
	inside, _ := fenceMask(lines)
	isHeading := func(i int) bool { return !inside[i] && strings.HasPrefix(lines[i], "## ") }
	var out []sectionSpan
	for i := 0; i < len(lines); i++ {
		if !isHeading(i) {
			continue
		}
		title := strings.TrimRight(lines[i], "\r\n")
		if !legacyProtocolHeadings[title] {
			continue
		}
		j := i + 1
		for j < len(lines) && !isHeading(j) {
			j++
		}
		out = append(out, sectionSpan{title, i, j})
		i = j - 1
	}
	return out
}

// fileLine is a 1-indexed line number of the file on disk. The coordinate-space
// hazard is removed by legacySpan.from/to being content-local, in the same space
// as protocolScan.lines (so post.lines[u.from] is the heading); this type only
// makes the file-relative number a distinct, deliberate thing to ask for. It
// does NOT make misuse impossible: n is unexported but this is package main, so
// any file here can still write lines[u.FirstLine().n-1] and it compiles. DO NOT
// use n as an index into scanned lines — it includes the segment's offset and is
// wrong for any segment that does not start at line 1 (silently so once the
// segment is longer than the offset).
type fileLine struct{ n int }

func (l fileLine) String() string { return strconv.Itoa(l.n) }

// legacySpan locates a teamster-headed section that matched no shipped
// revision. from/to are indexes into the scanned slice's own lines ([from,to),
// trailing blank lines excluded) and offset is how many file lines precede that
// slice; the only way to get a file position out is FirstLine/LastLine. The
// range runs to the next "## " heading, so it may include the user's own text
// after teamster's section; it is for locating, not for deleting.
type legacySpan struct {
	title    string
	from, to int
	offset   int
}

func (u legacySpan) FirstLine() fileLine { return fileLine{u.offset + u.from + 1} }
func (u legacySpan) LastLine() fileLine  { return fileLine{u.offset + u.to} }

// protocolScan is what a scan of a CLAUDE.md (or the part outside the managed
// block) found.
type protocolScan struct {
	lines     []string
	adopt     [][2]int     // [from,to) line ranges that are exact shipped text, safe to remove
	unmatched []legacySpan // teamster headings whose section matched no shipped revision
}

// superseded returns the heading names of surviving non-managed copies, in
// file order, deduplicated. It is derived only from unmatched sections that
// scanProtocol found OUTSIDE the managed block (mergeClaudeMD scans the two
// sides of the block, never the block itself), so it cannot cite teamster's
// own block as an older copy.
func (s protocolScan) superseded() []string {
	seen := map[string]bool{}
	var out []string
	for _, u := range s.unmatched {
		if !seen[u.title] {
			seen[u.title] = true
			out = append(out, u.title)
		}
	}
	return out
}

// scanProtocol classifies every teamster-headed section. A section is adopted
// (removed) only for its longest line-prefix whose hash is a shipped revision,
// so user prose written after a pristine section is neither swallowed nor
// allowed to make the pristine part look hand-edited.
// lineOffset is the number of lines of the file that precede content, added to
// every REPORTED line number (legacySpan) so warnings are file-relative; it is
// a required parameter so a caller scanning a slice cannot forget the base.
// Ranges in adopt stay local to content.
func scanProtocol(content string, lineOffset int) protocolScan {
	lines := strings.SplitAfter(content, "\n")
	sc := protocolScan{lines: lines}
	for _, sec := range protocolSectionSpans(lines) {
		limit := sec.to
		if limit-sec.from > maxLegacySectionLines {
			limit = sec.from + maxLegacySectionLines
		}
		matched := -1
		for e := limit; e > sec.from; e-- {
			if strings.TrimSpace(lines[e-1]) == "" {
				continue
			}
			if legacyProtocolSections[protocolSectionHash(strings.Join(lines[sec.from:e], ""))] {
				matched = e
				break
			}
		}
		if matched < 0 {
			last := sec.to
			for last > sec.from+1 && strings.TrimSpace(lines[last-1]) == "" {
				last--
			}
			sc.unmatched = append(sc.unmatched, legacySpan{sec.title, sec.from, last, lineOffset})
			continue
		}
		for matched < sec.to && strings.TrimSpace(lines[matched]) == "" {
			matched++
		}
		sc.adopt = append(sc.adopt, [2]int{sec.from, matched})
	}
	return sc
}

// warn prints, on every run, what is still in the file that teamster could not
// take over.
func (s protocolScan) warn(path string) {
	if len(s.unmatched) > 0 {
		fmt.Printf("Warning: %s has teamster-headed sections that match no shipped revision (hand-edited, or an unrecognised fork). They were left untouched; the managed block says it is authoritative over them:\n", path)
		for _, u := range s.unmatched {
			fmt.Printf("  %q starting at line %s (runs to line %s, the next \"## \" heading; that range may include your own text)\n", u.title, u.FirstLine(), u.LastLine())
		}
		fmt.Printf("  To let teamster manage a section, remove your copy of it by hand.\n")
	}
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// removeRanges returns lines with the [from,to) ranges dropped.
func removeRanges(lines []string, ranges [][2]int) string {
	var b strings.Builder
	cur := 0
	for _, r := range ranges {
		b.WriteString(strings.Join(lines[cur:r[0]], ""))
		cur = r[1]
	}
	b.WriteString(strings.Join(lines[cur:], ""))
	return b.String()
}

// removeAndPlace returns the lines with the adopted ranges removed and block
// inserted at the first adopted range (atEOF=false) or appended (atEOF=true).
func removeAndPlace(lines []string, adopt [][2]int, block string, atEOF bool) string {
	var b strings.Builder
	afterBlock := false
	emit := func(chunk []string) {
		if len(chunk) == 0 {
			return
		}
		if afterBlock && strings.TrimSpace(chunk[0]) != "" {
			b.WriteString("\n")
		}
		afterBlock = false
		b.WriteString(strings.Join(chunk, ""))
	}
	cur := 0
	for k, a := range adopt {
		emit(lines[cur:a[0]])
		if k == 0 && !atEOF {
			b.WriteString(block)
			afterBlock = true
		}
		cur = a[1]
	}
	emit(lines[cur:])
	if atEOF {
		out := b.String()
		if strings.TrimSpace(out) == "" {
			return block
		}
		return strings.TrimRight(out, "\n") + "\n\n" + block
	}
	return b.String()
}

// writeFileAtomic replaces path via a same-directory temp file and rename, so
// an interruption can never leave a truncated CLAUDE.md. A symlinked path
// (dotfile managers) is resolved first so the link itself is preserved. A
// DANGLING symlink cannot be resolved, so it is replaced by a regular file
// (defensible: the file did not exist) — tested, not accidental.
func writeFileAtomic(path string, data []byte) error {
	target := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		target = r
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(target); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".CLAUDE.md.teamster-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// claudeMDBackup is a test seam for mergeClaudeMD ONLY. Other installer sites
// (settings.json, .claude.json, ...) call installbackup.Backup directly and
// keep their own failure policy; the skip-the-write-on-failure policy below
// does not extend to them. Backups land beside the path given (the symlink,
// if CLAUDE.md is one) while the write lands on the resolved target.
var claudeMDBackup = installbackup.Backup

// fenceHidesBlock reports whether a code fence demonstrably hides an existing
// managed block: a begin sentinel AND a teamster section heading both sit
// inside a fence. A fence that merely documents the sentinel format, with no
// teamster headings inside, is ordinary user text and does not trip this, and
// an unbalanced fence on its own does not either (it only matters if it hides
// something, and the post-computation self-check in mergeClaudeMD catches the
// remaining case: output whose own block could not be found again).
func fenceHidesBlock(content string) (bool, string) {
	lines := strings.SplitAfter(content, "\n")
	inside, _ := fenceMask(lines)
	hiddenBegin, hiddenHeading := false, false
	for i, l := range lines {
		if !inside[i] {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(l), claudeMDBeginPrefix) {
			hiddenBegin = true
		}
		if legacyProtocolHeadings[strings.TrimRight(l, "\r\n")] {
			hiddenHeading = true
		}
	}
	if hiddenBegin && hiddenHeading {
		return true, "has a ``` code fence around what looks like the teamster block"
	}
	return false, ""
}

// mergeClaudeMD keeps teamster's protocol in CLAUDE.md current. The protocol
// lives in one sentinel-delimited managed block that is replaced whenever it
// differs from the shipped text; the user's own content outside it is never
// modified.
//
// Migration of pre-sentinel installs: a teamster-headed section (or its
// longest prefix) that exactly matches a shipped revision is replaced in
// place by the managed block. A section that matches no revision is treated
// as hand-edited and is never touched: the block is appended after it and
// says in-band that it is authoritative, and a warning naming the section and
// its line range is printed on every install until the user resolves it.
// Sentinels or sections the scanner cannot place safely (unbalanced
// sentinels) leave the file untouched.
func mergeClaudeMD(path string) error {
	existingBytes, rerr := os.ReadFile(path)
	if rerr != nil && !os.IsNotExist(rerr) {
		return rerr
	}
	existing := string(existingBytes)

	// A fence that demonstrably hides an existing block (straddle, or an
	// unclosed fence opened before it) makes the scan blind to a block it
	// would otherwise duplicate. Same posture as unbalanced sentinels: warn,
	// write nothing, retry next install.
	if unsafe, why := fenceHidesBlock(existing); unsafe {
		fmt.Printf("Warning: %s %s; teamster cannot safely locate its protocol block there, so it was not refreshed. Fix the fence and the next install will retry.\n", path, why)
		return nil
	}

	var content string
	if start, end, found, malformed := findManagedBlock(existing); malformed {
		fmt.Printf("Warning: %s has unbalanced teamster sentinels; leaving it untouched\n", path)
		return nil
	} else if found {
		// Scan each side separately: a pristine legacy section that resurfaced
		// (merge, restore) beside an existing block is exact shipped text and
		// is removed; hand-edited ones survive and are warned about.
		pre := scanProtocol(existing[:start], 0)
		post := scanProtocol(existing[end:], strings.Count(existing[:end], "\n"))
		superseded := append(pre.superseded(), post.superseded()...)
		block := managedClaudeMDBlock(dedupe(superseded)...)
		if !strings.HasSuffix(existing[:end], "\n") {
			block = strings.TrimSuffix(block, "\n")
		}
		content = removeRanges(pre.lines, pre.adopt) + block + removeRanges(post.lines, post.adopt)
	} else {
		sc := scanProtocol(existing, 0)
		superseded := sc.superseded()
		block := managedClaudeMDBlock(superseded...)
		switch {
		case len(sc.adopt) == 0 && strings.TrimSpace(existing) == "":
			content = block
		case len(sc.adopt) == 0:
			content = strings.TrimRight(existing, "\n") + "\n\n" + block
		default:
			content = removeAndPlace(sc.lines, sc.adopt, block, len(superseded) > 0)
		}
	}

	// Single invariant for diagnostics: describe the file on disk WHEN THIS
	// FUNCTION RETURNS. disk is existing unless the write below succeeds.
	disk, wrote := existing, false
	defer func() { diagnoseOutside(path, disk, wrote) }()

	if content == existing {
		return nil
	}
	// Documented limitation: a file whose fence structure we cannot parse (an
	// odd number of ``` lines and no existing block) gets no block, because we
	// decline to choose an insertion point there. Inserting before the first
	// unclosed opener was measured to converge and preserve all user text; it was
	// declined for conservatism, not because it is unsafe. (Appending would also
	// not be inert — CLAUDE.md is injected as plain text — the hazard was growth.)
	//
	// Output self-check: refuse to write anything whose own block cannot be
	// found again on re-read. Every unbounded-growth case had this shape
	// (an unclosed fence or other hider swallowing the freshly written block),
	// so this closes the class independent of fence dialect or position.
	if _, _, found, malformed := findManagedBlock(content); !found || malformed {
		fmt.Printf("Warning: %s: the result would not contain a protocol block teamster could find again (a code fence or stray sentinel in the file hides it), so it was not refreshed. Fix that and the next install will retry.\n", path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if _, berr := claudeMDBackup(path); berr != nil {
		// Never replace the operator's standing instructions without a
		// recovery copy, and never fail the install over a documentation
		// merge: skip, leave the file byte-identical, retry next install.
		fmt.Printf("Warning: could not back up %s (%v); the teamster protocol there was not refreshed and will be retried on the next install.\n", path, berr)
		return nil
	}
	if werr := writeFileAtomic(path, []byte(content)); werr != nil {
		return werr
	}
	disk, wrote = content, true
	return nil
}

// diagnoseOutside warns about teamster-headed sections left outside the
// managed block of disk (the file as it is on disk when mergeClaudeMD
// returns), with file-relative line numbers. It never fails the install: by the
// time it runs the file is already correct and atomically written, so a
// confused audit must not skip the unrelated install steps after this one. The
// two "cannot happen" branches are loud on purpose — "unreachable" is what the
// unbounded-growth case was once assumed to be.
func diagnoseOutside(path, disk string, wrote bool) {
	start, end, found, malformed := findManagedBlock(disk)
	switch {
	case malformed:
		fmt.Printf("WARNING: BUG IN TEAMSTER (please report): %s has unbalanced teamster sentinels after the CLAUDE.md merge. The file was already written; the leftover-section audit was skipped.\n", path)
	case found:
		scanProtocol(disk[:start], 0).warn(path)
		scanProtocol(disk[end:], strings.Count(disk[:end], "\n")).warn(path)
	case wrote:
		fmt.Printf("WARNING: BUG IN TEAMSTER (please report): wrote %s but cannot find the managed block in it. The file was already written; the leftover-section audit was skipped.\n", path)
	default:
		scanProtocol(disk, 0).warn(path)
	}
}

// codexAgentsMarker is the substring mergeCodexAgentsMD checks for to decide
// whether the protocol block is already present — distinctive enough that an
// operator's own AGENTS.md/AGENTS.override.md content is vanishingly
// unlikely to contain it by coincidence.
const codexAgentsMarker = "## Getting Started with Teamster (Codex)"

// codexAgentsProtocolRelPath is where the shared AGENTS.md merge text ships
// relative to BASEDIR: skel/lib/codex-plugin/agents-protocol.md, mirrored to
// BASEDIR/lib/codex-plugin/agents-protocol.md by the blanket skel copy every
// install run already performs (main()'s copyTreeCounting(skelDir,
// *basedir) call). Single-sourced (LESSONS §1) so this installer and the
// Python remote-codex-setup.py port never carry two copies of the text —
// previously a Go string constant (codexAgentsProtocol), extracted verbatim
// (byte-identical) into this data file so both the Go and Python installers
// read the same bytes rather than maintaining independent copies.
const codexAgentsProtocolRelPath = "lib/codex-plugin/agents-protocol.md"

// loadCodexAgentsProtocol reads the shared AGENTS.md merge text — the Codex
// counterpart to activityProtocol, merged into AGENTS.md (or
// AGENTS.override.md — see mergeCodexAgentsMD) instead of CLAUDE.md. Codex
// has no Agent Teams layer: every Codex session is inherently solo, so
// unlike activityProtocol this carries none of the Eight Rules /
// team-dispatch content — only activity reporting and WMS focus discipline,
// which apply identically to a solo Codex session. The skill it points at
// (teamster-solo) is this WP's ported entry point, analogous to
// activityProtocol's `/teamster:start` pointer.
//
// The "Available skills" and "Finding WMS/activity MCP tools" sections were
// added after a live operator VM triage (research/evidence-round3/
// wp7-vm-triage/ in the teamster-codex-kit): on Codex builds where
// tool_search_always_defer_mcp_tools is baked in (confirmed at 0.142.5, no
// override — three independent override attempts all silently ignored), MCP
// tools are defer-loaded behind an internal search the model must run itself,
// and a vague first query reliably lands on the same narrow ~5-tool cluster
// the operator saw. This is burned into every session's context rather than
// left to a skill body, since the gap bites before any skill is even
// invoked. Separately, teamster-status was the only one of the four ported
// skills without an agents/openai.yaml, so skill listings showed it by raw
// id while the other three showed their display_name — the explicit
// name-pairing below closes that inconsistency without relying on the
// listing UI.
func loadCodexAgentsProtocol(basedir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(basedir, codexAgentsProtocolRelPath))
	if err != nil {
		return "", fmt.Errorf("read shared AGENTS.md protocol text: %w", err)
	}
	return string(data), nil
}

// mergeCodexAgentsMD appends the Codex solo-mode Teamster protocol to
// whichever file actually governs Codex's global instructions on this host:
// codexHome/AGENTS.override.md if the operator has one, else
// codexHome/AGENTS.md. AGENTS.override.md fully wins over AGENTS.md on
// Codex 0.137.0 (confirmed live, verification-round2.md P7) -- merging only
// into AGENTS.md when an override file is present would leave Teamster's
// protocol text silently dead, so this targets whichever file Codex will
// actually read and logs a note explaining the substitution. Idempotent: a
// no-op if the target already contains codexAgentsMarker. Backs up the
// target before any write (installbackup, same semantics as mergeClaudeMD).
func mergeCodexAgentsMD(basedir, codexHome string) error {
	target := filepath.Join(codexHome, "AGENTS.md")
	overridePath := filepath.Join(codexHome, "AGENTS.override.md")
	usingOverride := false
	if _, err := os.Stat(overridePath); err == nil {
		target = overridePath
		usingOverride = true
	} else if !os.IsNotExist(err) {
		return err
	}

	existing, err := os.ReadFile(target)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if strings.Contains(string(existing), codexAgentsMarker) {
		return nil
	}

	protocol, err := loadCodexAgentsProtocol(basedir)
	if err != nil {
		return err
	}

	if usingOverride {
		fmt.Printf("Note: %s exists and fully overrides AGENTS.md on this Codex install -- merging Teamster's protocol there instead so it actually takes effect.\n", overridePath)
	}

	content := string(existing)
	if len(content) > 0 {
		content = strings.TrimRight(content, "\n") + "\n"
	}
	content += protocol

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if _, err := installbackup.Backup(target); err != nil {
		fmt.Printf("Warning: could not back up %s before write: %v\n", target, err)
	}
	return os.WriteFile(target, []byte(content), 0o644)
}

// mergeBackupSection adds a default backup: section to teamster.yaml when the
// key is absent. Uses operator-supplied backupDir/backupSchedule; falls back to
// sensible defaults when empty. Never overwrites an existing backup: key.
func mergeBackupSection(teamsterYAMLPath, basedir, backupDir, backupSchedule string) error {
	if backupDir == "" {
		backupDir = filepath.Join(basedir, "var", "backups")
	}
	if backupSchedule == "" {
		backupSchedule = "1h"
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}

	data, err := os.ReadFile(teamsterYAMLPath)
	if err != nil {
		return nil // teamster.yaml not written yet; writeYAMLConfig will create it
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parse teamster.yaml: %w", err)
	}
	if doc == nil {
		doc = make(map[string]interface{})
	}
	if _, exists := doc["backup"]; exists {
		return nil // already has a backup section — do not touch
	}

	// Append a pre-formatted block rather than re-marshaling the whole map.
	// yaml.Marshal destroys comments and key ordering in the existing file.
	hostname, _ := os.Hostname()
	block := fmt.Sprintf(`
backup:
    backup_dir: %q
    hostname: %q
    schedule: %q
    retention:
        keep_for: "7d"
        max_count: 0
    stores:
        mysql:
            enabled: true
            databases: ["teamster", "claude_telemetry"]
        prometheus:
            enabled: false
            data_dir: "/var/lib/prometheus/metrics2"
        grafana:
            enabled: true
            data_dir: "/var/lib/grafana"
            provisioning_dir: "/etc/grafana/provisioning"
            include_plugins: false
        otel:
            enabled: true
            files: [%q]
        teamster:
            enabled: true
            base_dir: %q
            include_logs: false
`, backupDir, hostname, backupSchedule, filepath.Join(basedir, "etc", "otelcol.yaml"), basedir)

	f, err := os.OpenFile(teamsterYAMLPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open teamster.yaml for append: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(block); err != nil {
		return fmt.Errorf("append backup section: %w", err)
	}
	return nil
}

// skippableBinaries are the third-party binaries lib/installrunner.sh may
// deliberately decline to stage because the copy already installed meets its
// version floor (skip_download_if_present). Only these get a "not staged"
// message below: grafana-server, for one, is never staged at the pinned
// Grafana version, and warning about it would be a false alarm.
var skippableBinaries = map[string]bool{"prometheus": true, "otelcol-contrib": true}

// copyModeBinaries copies the staged third-party binaries into <basedir>/bin.
// A name missing from buildDir is skipped (never an error); for the names in
// skippableBinaries the skip is announced: on out when an installed copy is
// being kept, on errOut when there is nothing to keep either.
func copyModeBinaries(buildDir, basedir string, names []string, out, errOut io.Writer) error {
	for _, b := range names {
		src := filepath.Join(buildDir, b)
		dst := filepath.Join(basedir, "bin", b)
		if _, err := os.Stat(src); os.IsNotExist(err) {
			if skippableBinaries[b] {
				if _, derr := os.Stat(dst); derr == nil {
					fmt.Fprintf(out, "  %s: not staged in %s, keeping existing %s\n", b, buildDir, dst)
				} else {
					fmt.Fprintf(errOut, "warning: %s not staged in %s and not installed at %s; service mode is install but no binary will be present\n", b, buildDir, dst)
				}
			}
			continue
		}
		if err := copyFile(src, dst, 0o755); err != nil {
			return fmt.Errorf("copying binary %s: %w", b, err)
		}
	}
	return nil
}

// modeBinaries returns the set of third-party binary filenames that must be
// staged to BASEDIR/bin based on per-service modes.
func modeBinaries(otelcolMode, prometheusMode, grafanaMode string) []string {
	needs := map[string]bool{}
	if otelcolMode == "install" {
		needs["otelcol-contrib"] = true
	}
	if prometheusMode == "install" {
		needs["prometheus"] = true
	}
	if grafanaMode == "install" {
		// grafana-server (10.4+) requires the main grafana binary alongside it.
		needs["grafana"] = true
		needs["grafana-server"] = true
	}
	var out []string
	for b := range needs {
		out = append(out, b)
	}
	return out
}
