# CLAUDE.md — Teamster

Guidance for Claude Code sessions working in this repo. Read this first.

## What Teamster is

A Claude Code Agent Teams overlay providing three things:

1. **Observability** — real-time activity stream (`feed`, web dashboard)
   showing what every agent is doing, thinking, completing.
2. **Workflow enforcement** — the Eight Rules + slash commands that teach
   the lead how to decompose work, name agents, route by affinity, verify
   autonomously.
3. **Work management** — Outcome → WorkUnit hierarchy in MySQL/MariaDB,
   exposed via the `wms` MCP server. Scheduled cost-attribution sweep
   recovers unallocated spend from session transcripts.

Go module: `github.com/bmjdotnet/teamster`. MySQL/MariaDB via `go-sql-driver/mysql`.
Single-binary distribution, installs to `~/teamster/`.

## Three Teamsters — don't confuse them

Teamster is often used to develop Teamster: the session editing this repo may
itself be hooked into a running Teamster instance while it edits the repo that
produces the next one. Always be clear which Teamster you mean.

| Name | What | Where |
|------|------|-------|
| **the repo** | This source tree. Editing here changes future installs. | your checkout of the repo |
| **the live instance** | The Teamster your current Claude session is hooked into, if any. Already-deployed binaries, JSONL, WMS DB. | `~/teamster/` (BASEDIR), `~/.claude/settings.json` |
| **a test instance** | A clean install used to validate changes — on a disposable test VM, or a throwaway BASEDIR. | a test VM, or another BASEDIR you passed to `lib/installrunner.sh --basedir=...` |

Rules of thumb:

- Editing `src/` does **nothing** to the live instance until you run
  `./install.sh` and the live `hookd` is restarted. Old binaries keep running.
- Running `./install.sh` in this repo will **replace your live instance**.
  It interviews you, builds the right flags, then calls `lib/installrunner.sh`
  which compiles, stages, and restarts.
- `lib/installrunner.sh --basedir=PATH` (no `--wire`) **stages** binaries and
  skel into PATH and does not touch `~/.claude/settings.json` or MCP
  registration. `--wire` is the intended sole gate for global-state mutation
  — only use it on a disposable test VM or when you explicitly intend to
  replace the live config. **Incident history (2026-07-07,
  installrunner-wire-guard WU):** this same claim, worded unconditionally
  ("safe, no global state touched"), was wrong in practice — two systemd
  hookd-stop call sites keyed off the fixed `teamster-hookd` unit name with
  no `--wire` gate (one) or no basedir check (both), so a `--basedir=`-only
  run on a host with a live `teamster-hookd` running under a *different*
  basedir stopped it anyway. Both sites are now gated on `$WIRE -eq 1` AND on
  the currently-installed unit's own `ExecStart=` basedir matching this run's
  `$BASEDIR` (`hookd_unit_matches_basedir` in `lib/installrunner.sh`) — a
  `--basedir=PATH` run without `--wire` is now genuinely a no-op against any
  running service, verified live in an isolated container against an
  unrelated systemd unit. Trust the code path, not just this sentence, if
  you're ever unsure — the whole reason this note now has this much detail.
- For true isolation, use a **disposable test VM**: reset it, then run a full
  `lib/installrunner.sh --wire` there, never touching your dev host's systemd
  or settings.
- Never test destructive changes against the live instance. Use a test VM so a
  broken installer or hook client can't take down the dev session you're
  sitting in.
- When in doubt, ask: "is this command going to touch `~/teamster/`?"
- Activity stream events you generate while developing are visible in the
  same stream you may be reading from. Filter aggressively or use a
  separate session salt to avoid feedback loops.

## Repo layout

```
src/                          Go source (go.mod: github.com/bmjdotnet/teamster)
  cmd/                        One subdir per binary
    teamster/                 Hook client + CLI (Go) — reads hook JSON from stdin; also
                              supervisor subcommands (start/stop/status/wms-reset/tags/setup)
    hookd/                    HTTP event server + dashboard
    feed/                     Terminal activity viewer (replaces gatail)
    ctop/                     Muster: terminal fleet dashboard (Bubbletea). Single view
                              (fleet_view.go): multi-team tree, hierarchy, activity log.
    activity-mcp/             MCP stdio: reportActivity/setOverallIntent/completeActivity/setMode
    wms-mcp/                  MCP stdio: outcome/workunit CRUD, tags, focus, dependencies, search
    rollup/                   Cost-attribution pipeline (allocate, recover, sweep)
    classify/                 Interval phase + work-type classifier (systemd timer)
    health-collector/         Muster: per-agent health gauge collector (polls token_ledger,
                              writes agent_health_gauge). Hub daemon, 15s poll interval.
                              teammate_context.go: transcript-derived context occupancy for
                              Agent-Teams teammates (statusLine never fires for them; a fresh mod
                              report wins, see the health-collector row — reads
                              each teammate's own transcript JSONL + .meta.json sidecar under
                              subagents/agent-<id>.*) and, from the same cursor, the transcript
                              context breakdown for subagent/in-process/pane/lead rows (located
                              by agent_id or, for pane/lead, session id; chooseBreakdown in
                              main.go picks what is written); cost_test.go covers per-agent cost
                              (costForRows, component token columns) and session_total_cost_usd.
    token-scraper/            Session transcript token-usage scraper (Claude Code). Its Python
                              port (skel/lib/scripts/token-scraper.py, remotes) also posts the
                              transcript context breakdown to /context
    codex-scraper/            Codex rollout-JSONL cost/ledger tailer (systemd timer, oneshot)
    mcp-scraper/              MCP tool-call tailer: events.jsonl → claude_telemetry.mcp_tool_calls
                              (systemd timer, oneshot)
    teamster-install/         Installer binary (called by lib/installrunner.sh)
    demogen/                  Synthetic data generator for dashboards
    backup/                   Standalone backup binary (systemd timer)
  internal/
    activity/                 Shared activity-tool handler logic
    classify/                 Rule-based classifier engine (work-type, phase)
    clone/                    Leg 1 (ref resolution) + ship half of Leg 2 for
                              `teamster clone`: SSH transport (script-based
                              scp+run, absolute-$HOME target probing so a
                              literal ~ never reaches a remote command),
                              content-manifest fingerprint provenance gate
                              (git ls-tree vs. git hash-object), Stage A
                              post-install verification
    clonedata/                Leg 3 (data) pure logic for `teamster clone`:
                              transfer-candidate filtering (I1: never ships
                              config.tar.gz), post-restore row-count diff,
                              clone_verify_ro (I7) DSN construction
    clonetopology/            Pure-function translator: source teamster.yaml
                              → lib/installrunner.sh flag vector for a clone
                              target (instance identity travels, host
                              topology is re-derived; refuses a --basedir
                              under configured forbidden prefixes — I5)
    config/                   Env-var config (TEAMSTER_* namespace)
    codexconfig/              Codex CLI config wiring: ~/.codex/config.toml MCP
                              servers, OTEL, hooks + trust state, skills file-copy,
                              AGENTS.md merge — all backup-then-doctor-gated
    display/                  Entity colors, tag colors, ANSI rendering
    hook/                     Tool extraction, tag taxonomy, enrichment
    intercept/                YAML-driven MCP tool interceptor registry:
                              loads/compiles/matches interceptors.yaml (tag +
                              display + suppress rules per mcp__* tool name);
                              EnrichRecord checks it before the hardcoded
                              mcp__activity__/mcp__wms__/generic-MCP fallback
    lineage/                  Shared parent_ref walk (`lineage.Root`) — the single
                              implementation behind BOTH hookd's `session_root`
                              stamping (via roster.LineageRoot) and ctop's
                              lineageIndex, so the 16-hop cap and the cycle /
                              broken-chain semantics cannot diverge between
                              server and client. One test pins both sides.
    mailbox/                  Agent mailbox store contract (MailboxStore), name
                              normalization, RunPurger (timed body purge across all
                              session roots); store/sqlite is the only backend
                              (private <DataDir>/mailbox.db, hookd sole writer)
                              wake/ is the wake engine: Waker interface, presence,
                              Stop-block decision, re-wake sweep (tables wake_target,
                              wake_log)
    llm/                      Anthropic API client (used by sweep-llm)
    logging/                  Structured slog setup (TEAMSTER_LOG_LEVEL)
    mcp/                      Shared MCP JSON-RPC plumbing
      activity/               Activity MCP tool handlers
      mailbox/                Mailbox MCP tool handlers (mailbox_queue/checkin/depth/
                              inspect/history); HTTP-only, served at /mcp/mailbox.
                              Caller-name normalization, check-in authz (FORBIDDEN),
                              structured poke {to, message} (only when wake is unreachable)
      health/                 Muster: health MCP tool handlers (health_listAgents,
                              health_getAgentSnapshot, health_getTeamSummary,
                              health_getPressureAlerts)
      roster/                 Muster: roster MCP tool handlers (roster_listAgents,
                              roster_getAgent, roster_resolveId, registerPeer,
                              verifyToken, roster_bindSession, getRosterEntry) +
                              liveness derivation (computed from last_seen, never stored)
      wms/                    WMS MCP tool handlers
    observability/            Prometheus collectors (attribution, cost, entities, sessions, sweep)
    pricing/                  Rate cards: embedded fallback tables (Known/classRates via
                              ComputeCost) + a store-backed Resolver (resolver.go) over the
                              model_pricing table — cached snapshot, loud unknown-model WARN
                              + counter, embedded fallback when no store has loaded — plus
                              an HTTP RateSource client (httpclient.go, NewHTTPSource) that
                              reads hookd's GET /rates for processes with no store
                              connection. Every Go scraper prices via Resolver; the embedded
                              tables are the fallback path (with a WARN) when the store or
                              hookd is unreachable. Each priced token_ledger row is stamped
                              with token_ledger.rate_id (the model_pricing row that priced
                              it, via /telemetry; migration v75). Fallback-priced rows send
                              the wire value rate_id=-1 (store.RateIDEmbeddedFallback),
                              which hookd swaps for the runtime's zero-rate sentinel row
                              (model_key embedded-fallback-v1, migration v76); sentinel rows
                              are excluded from rollup --reprice drift detection
    redact/                   Credential redaction for activity feed
    reconciler/               OTel cost reconciler: compares per-session token_ledger spend
                              against Claude Code's own OTel cost counters (read-only;
                              deliberately does not import internal/pricing). storeadapter/
                              binds it to the store; run by cmd/rollup/reconcile.go
    render/                   Display-string rendering helpers
    rollup/                   Cost allocation + recovery passes (gap, synthesize, sweep-llm)
    roster/                   Muster: shared roster utilities — GenerateRosterID (UUID v4),
                              MintToken, VerifyToken, RegisterPeer (token lifecycle)
    agenthealth/              Muster: agent-health concern subtree (R2 private storage)
      breakdown/              Engine context_breakdown JSON helpers shared by hookd and the
                              collector: ParseEngine, SetMessageChildren (attach CONTRACT
                              children to the "messages" row, rest of the envelope untouched),
                              Source, MarshalNoEscape, MaxBytes (8 KiB)
      gauge/                  GaugeStore interface (overwrite semantics, not append-only)
        mysql/                MySQL GaugeStore implementation (agent_health_gauge table)
    server/                   HTTP receiver + JSONL writer + focus nudge + roster
                              auto-registration + turn-state tracker + /mcp/roster +
                              /mcp/health + /mcp/mailbox endpoints (mailbox caller
                              identity injected from the PreToolUse stash)
    store/                    Backend-neutral Store interface (store.go: role-based
                              sub-interfaces — SessionStore, IntervalStore,
                              MaintenanceStore, AllocationStore, RecoveryStore,
                              RosterStore, PricingStore, ReconciliationStore, etc.),
                              typed errors (errors.go: ErrNotFound/ErrConflict/
                              ErrPrecondition), backend registry + store.Open
                              (factory.go), portable migration framework (migrate.go),
                              conformance suite (conformance_dim1-4_test.go, dim6_test.go,
                              conformance_dim7_test.go — roster/token ops,
                              conformance_dim8_test.go — model_pricing rate card,
                              conformance_dim9_test.go — reconciliation aggregates)
      mysql/                  MySQL/MariaDB backend + migrations (append-only list in
                              migrations.go; its highest Version is the schema
                              head, v84: model-pricing-2026-12, a data-only
                              rate delta; sqlite's mirror is v83);
                              search.go: SQL behind wms.Search/SearchSessions
      sqlite/                 SQLite backend (modernc.org/sqlite) — conformance
                              validation only, not an install-time option
      storetest/              Shared MySQL test harness (per-test schema isolation,
                              RawExecutor fixture helpers) for packages needing a
                              real store.Store
    transcript/               Session transcript reader (focus timeline, window) and the
                              context-breakdown reconstructor (breakdown*.go: Reconstructor,
                              format gate, per-agent Calibrator, envelope/children builders)
    tui/                      Bubbletea TUI (tag setup wizard + editor)
    teamsteryaml/             Shared teamster.yaml schema, extracted from
                              cmd/teamster-install/yaml_config.go so
                              teamster-install and internal/clonetopology
                              compile against the same real types instead of
                              a hand-duplicated, drift-prone copy
    backup/                   Backup engine (config, drivers, manifest, retention, flock)
    version/                  Build-time version info
    web/                      SSE dashboard + WMS hierarchy + cost-flow + tag browser
    wms/                      WMS engine (Outcome/WorkUnit), state machines, HookObserver,
                              Search/SearchSessions (session discovery)

skel/                         Assets copied to BASEDIR at install time
  doc/specs/                  architecture.md, wms-dashboard-spec.md, semantic-conventions.md
  etc/
    interceptors.yaml                MCP tool interceptor config: tag colors
                              + per-mcp__*-tool display/suppress rules.
                              Embedded default (also compiled into
                              src/internal/intercept/) + this file as the
                              installed, operator-editable overlay.
                              `teamster check-config` validates an edit
                              without restarting hookd.
    teamster-hookd.service.tmpl      Systemd unit template (uses __BASEDIR__)
    teamster-rollup.service.tmpl     Rollup one-shot service
    teamster-rollup.timer.tmpl       Rollup timer
    teamster-classify.service.tmpl   Classifier one-shot service
    teamster-classify.timer.tmpl     Classifier timer (every 10 min)
    teamster-sweep.service.tmpl      Hourly sweep one-shot (rollup --sweep + claude --print)
    teamster-sweep.timer.tmpl        Sweep timer (every hour)
    teamster-backup.service.tmpl     Backup one-shot service
    teamster-backup.timer.tmpl       Backup timer (configurable, default 1h)
    teamster-codex-scraper.service.tmpl  Codex rollout-tailer one-shot service
    teamster-codex-scraper.timer.tmpl    Codex-scraper timer (every 10 min)
    teamster-codex-context-subscriber.service.tmpl  Codex context-gauge daemon (Type=simple)
    teamster-mcp-scraper.service.tmpl    MCP tool-call tailer one-shot service
    teamster-mcp-scraper.timer.tmpl      MCP-scraper timer (every 10 min)
    teamster-relay.service.tmpl      Event relay (hub→replica), --relay-mode=install
    teamster-repl-push.service.tmpl  Repl-push MySQL sync server (hub side)
    teamster-prometheus-replica.yml.tmpl  Replica Prometheus scrape config
    grafana-anonymous.ini            Replica Grafana anonymous-access config
    grafana/                         Provisioned dashboards + datasource configs
  lib/
    .claude-plugin/marketplace.json  Plugin marketplace root (NOTE: above plugin/)
    plugin/                   Claude Code plugin: skills/, agents/ (hooks/ = the mod, not shipped yet; see below)
                              marketplace.json is in .claude-plugin/ above
    claude-mod-floor          Lowest Claude Code version that can load plugin/hooks/ (one line)
      skills/{bootstrap,start,solo,plan,review,status,tags,sweep,seasoning}/SKILL.md
      skills/bootstrap/references/
        startup-min/MANIFEST.md          loads at interview time (deliberately empty
                                          otherwise — interview needs no protocol docs)
        dispatch-pack/{eight-rules.md, execution-loop.md, field-guide.md,
                       muster-guide.md, rubrics.md, decomposition-guidance.md,
                       MANIFEST.md}      loads once team mode is confirmed, lead-only
        implementation-pack/{teammate-guide.md, MANIFEST.md}
                                          loads into teammate briefs only, never the
                                          lead's own context — distilled Eight Rules
                                          subset (IV, VI, VIII) for hands-on work
      skills/shared/session-protocol.md  canonical intake mechanics (interview flow,
                                          mode selection, outcome creation, tag
                                          application), shared by start/bootstrap/solo
      skills/tags/references/
    hook/teamster.py          Python hook client used on remote installs
    hook/codex-hook.py        Python hook client for Codex (imports teamster.py's
                              redaction/error helpers; the two ship together)
    codex-plugin/             skills/ (file-copy installed, hub and remote alike) +
                              agents-protocol.md (the AGENTS.md merge text, single-
                              sourced — both the Go installer's loadCodexAgentsProtocol
                              and the Python remote-codex-setup.py read this same file,
                              never two copies); plugin-shaped assets also shipped here
                              as a documented fallback (v1 installs skills by file-copy,
                              not the Codex plugin system)
    .agents/                  Codex agents/ assets (openai.yaml) for that fallback
    scripts/                  selftest, remote-setup, session-explorer, wms-smoketest,
                              install-remote.sh, token-scraper.py, ccusage-scraper.py,
                              codex-scraper.py (Python rollout tailer, remote/client-mode),
                              codex-context-subscriber.py (Codex context-gauge daemon, hub and remote),
                              remote-codex-setup.py (Python codexconfig port, remote/client-mode),
                              test_codex_scraper.py, test_remote_codex_setup.py

install.sh                    Interactive installer entrypoint (guided, interview-driven)
lib/installrunner.sh          Build/install backend (called by install.sh)
docs/                         User-facing docs (specs + guides)
docs/specs/REMOTE-INSTALL.md  Current spec for hub/remote model
scripts/                      Dev/ops scripts: test-with-mysql.sh (disposable
                              test MySQL for internal/store conformance),
                              clone-acceptance-test.sh (`teamster clone`
                              acceptance harness: revert → clone → verify →
                              assert-no-source-writes → revert)
build/                        Compiled binaries (gitignored)
README.md                     User-facing quick start
```

## Build and install

`./install.sh` is the only supported entry point for installing Teamster.
Do not run `go build` ad-hoc and copy binaries around — the installer is
the contract between source and a working install.

`./install.sh` is the interactive installer (formerly `wizard.sh`). It
probes the host, interviews the operator on service mode decisions, builds
the right command line, then calls `lib/installrunner.sh` with the
assembled flags. `install.sh` itself only accepts `--debug-log` and
`--help` — all other flags belong to `lib/installrunner.sh`.

```bash
# Guided interactive install (recommended):
./install.sh                                      # interviews, then calls lib/installrunner.sh
./install.sh --debug-log=/tmp/install.log         # guided install with debug logging

# Direct backend invocation (advanced / scripted installs):
lib/installrunner.sh --basedir=PATH                       # stage to PATH only — no --wire, no global-state mutation (see "Three Teamsters" above for the incident this now-corrected claim caused)
lib/installrunner.sh --basedir=PATH --wire                # stage + wire to PATH (dangerous: touches systemd + settings.json)
lib/installrunner.sh --relay-mode=install --relay-target=http://replica:9125/event --repl-push-remote=user@replica  # hub: set up replication
```

`lib/installrunner.sh` is the build/install backend. It compiles Go
binaries to `build/`, then runs the installer to copy them into
`BASEDIR/bin/`, materialize systemd units and timers, merge
`~/.claude/settings.json` (hooks, env, MCPs, permissions,
`enabledPlugins`), write/merge `~/.claude/CLAUDE.md` global protocol, and
register the plugin. Idempotent. Detects a running `hookd` (systemd or
pgrep) and restarts it.

Prometheus and otelcol-contrib are downloaded from GitHub releases at pinned
versions, but the pin is a **minimum-version floor**, not an exact target
(`skip_download_if_present` in `lib/installrunner.sh`). If the binary already
installed at `BASEDIR/bin/{prometheus,otelcol-contrib}` executes and reports a
version at or above the pin, the download is skipped and that binary is kept,
including when it is newer. A newer binary is never downgraded, so lowering a
pin on a host that already has a newer binary needs `--force-download`. The
floor has no upper bound, so a pin bump should re-check the config against the
versions it now accepts. Anything else (absent, wrong arch, does not exec,
unparseable version, below the floor) downloads as before. Pass
`--force-download` (accepted by `install.sh` too) to re-fetch regardless, e.g.
for a suspected corrupt binary. A kept otelcol is accepted by version only: its
SHA256 pin verifies downloads, so that binary's integrity is not re-checked on
the skip path (prometheus has no SHA pin yet). `--otelcol-build-from-src` never
skips.

If the download itself fails and a serviceable binary is already installed,
the installer keeps it and continues the upgrade
(`keep_existing_after_failed_download`). A transient or auth-mediated fetch
failure must not block an upgrade of a host that already has a working
component. "Fails" covers two cases: curl itself fails (network, DNS, proxy, an
HTTP error such as a 504, a timeout), or the download "succeeds" but is not a
usable archive and no SHA256 pin was checked (a login or block page served
with HTTP 200 looks exactly like this). This is not the skip: the binary may be
BELOW the floor, nothing about it was verified, and the install output says so
loudly on stderr, including the version kept and `--force-download` as the
remedy. The exit status is still 0, so the stderr block is the message that
governs; the "keeping existing" line `teamster-install` prints afterwards only
notes that nothing was staged.

Three things stay fatal. A SHA256 mismatch (the bytes are provably wrong; exit
1). A body that will not extract after its SHA256 pin matched (the bytes were
verified, so that is a real defect; tar's own exit code). And a failed download
with nothing serviceable to keep, or under `--force-download` (the flag
distrusts the installed binary, and the error message says when that is the
reason; curl's or tar's own exit code). Whether a pin was checked is one value (`_sha_pinned`), set
once per component and architecture in the same branch that runs `sha256sum`;
filling in prometheus's placeholder SHAs tightens its extraction handling
automatically only because the fallback decision reads that value and never
re-derives it.

Grafana, its plugins and `ccusage` are not covered and still download on every
run. `scripts/test-installrunner-skip.sh` tests the shell logic without running
an install, and `src/cmd/teamster-install/copy_mode_binaries_test.go` pins the
Go side (the staged-binary copy loop and its keep/warn messages).

`--mailbox-channel=on|off` (hub mode; asked by `install.sh`, passed through
`teamster clone --mailbox-channel=` as well) is how the mailbox waker channel is
turned on or off: `teamster-install` writes `mailbox.subscribe.enabled` and
`mailbox.wake.mod` into `teamster.yaml` (the one home every installer-chosen mode
already lives in, read by hookd under systemd and supervisor alike), and hookd reads
them at startup, so a re-install restarts it with the new values. Unset keeps
what the file holds (a fresh install leaves it off); the operator's other
`mailbox.wake.*` / `mailbox.subscribe.*` keys are untouched. Nothing is edited in a
unit. The channel's credential sweep is an in-hookd goroutine like
`mailbox.RunPurger`, not a unit or timer, so it follows hookd in either mode.
The `TEAMSTER_MAILBOX_*` env vars still override the file.

`installrunner.sh` installs `sqlite3` and `jq` with the other apt pre-reqs:
`teamster backup` (including the pre-upgrade backup, which runs before anything else
could install them) shells out to `sqlite3` for `grafana.db`, and the deprecated
`teamster-statusline.sh` needs `jq`. The statusline that is now wired is
`lib/scripts/teamster-statusline.py`: pure stdlib, no `jq`/`curl`, logging every
failure to `var/hook-errors.log` (`statusline_*` entries) instead of dropping the
context report silently. It imports `lib/hook/teamster.py` in module form, so
`install-remote.sh` stages that with the base files, not the Codex block. Both
"is this our statusline?" predicates (`remote-setup.sh`, `isTeamsterStatusline`) accept
the old `.sh` name too, or a re-install would save it as the operator's chain command.
`test_statusline_port.py` is the differential test against the old script (needs `jq`;
fails, never skips, without it). Its subagent (`tasks`) path only matters while
`subagentStatusLine` is wired, i.e. when the mod is unavailable.

`--store-engine=mariadb|mysql-8.4` (only valid with `--store-mode=install`;
default `mariadb`, today's `default-mysql-server` behavior, unchanged for
every existing caller) selects the store package. `mysql-8.4` provisions
genuine MySQL 8.4 LTS via Oracle's apt repo (`install_mysql_84`) instead of
Debian's default MariaDB — `teamster clone` always passes this, since a
clone's fidelity requirement (matching the source engine's collation,
`utf8mb4_0900_ai_ci`) is not a concern ordinary installs have. See
`skel/doc/specs/architecture.md`'s "MySQL 8.4 provisioning" section.

`--relay-mode=install` (default `none`) builds `relay` and installs the
relay + repl-push services on a hub, pushing events and MySQL data to a
read-only replica. Requires `--relay-target` and `--repl-push-remote`. On the
replica side, `--hookd-read-only` materializes `TEAMSTER_HOOKD_READ_ONLY=1`
into the hookd unit so hookd rejects MCP/telemetry/drain while still serving
reads + `/event`. See `docs/specs/replication.md`.

**Client mode** is for remote hosts: stages the Python hook client + the
plugin, points settings.json at a hub URL, and (unconditionally, auto-detect
by default) stages + wires Codex support the same way `teamster install-remote`
does — see "Hub vs remote install model" and `docs/specs/CODEX-INSTALL.md`'s
Remote Codex support section. No Go required on the remote.

`teamster install-remote user@host [--server hub:9125]` is the hub-side
command that drives the client install over SSH. It execs the shell script
at `$BASEDIR/lib/scripts/install-remote.sh`, passing all args through.
During development, the script can also be run directly from
`skel/lib/scripts/install-remote.sh`.

**Post-install:** run `teamster setup tags` to configure the tag keyspace
via the TUI wizard (8-screen guided flow on first run, tree editor
on subsequent runs). Or use `teamster tags add-key`/`add-value` for
non-interactive setup. `lib/installrunner.sh` only auto-launches this wizard
on a **fresh** install (captured as `IS_UPGRADE` before the binary swap) —
an upgrade already has a configured keyspace, so re-running mid-upgrade would
be disruptive; run `teamster setup tags` manually any time to adjust it.

### Shipping a mod (plugin/hooks/)

`skel/lib/plugin/hooks/` (`hooks.json` + `register.ts`) is the mailbox waker mod: it parks a
held `POST /subscribe` on hookd and turns the wakes it is handed into `$.session.send` (agent
wakes) or `$.prompt.submit` (session wakes). The same `register.ts` is also the **context
reporter**, which replaces the deprecated `subagentStatusLine`. The whole mod is inert in
`claude -p`: it is gated on `e.isInteractive` at `session.start` (not on the deprecated
`$.session.surface()`), so in `-p` no timer starts and the `agent.report`, `turn.complete`
and `session.measure` hooks pass straight through without listing or posting. Ungated, the
waker adds ~23 s to every headless run, and the reporter's POSTs would too: `$.http.fetch`
cannot be aborted and a `-p` process does not exit until its fetches settle, so a
black-holed hub held each `-p` exit for about 30 s. The mod never guesses a path: it needs
`TEAMSTER_DATA_DIR` and `TEAMSTER_HOOK_SERVER_URL` from the settings env. Reporter, interactive
only: a `$.clock.every(5000)` pass reads `$.agent.list()` and POSTs each agent that has a
`contextWindowSize` to hookd's `/context` (`source:"mod"`, `agent_id`, totals; a changed
reading is sent at once, an unchanged one every 30 s, below hookd's 60 s freshness window, and
a `skipped` answer is retried). `turn.complete` with an `agentId` and `agent.report` trigger a
final reading; `session.measure` (when `context` changed) POSTs the lead with a
`context_breakdown` from `$.session.usage({breakdown:'summary'})`. The host is
`TEAMSTER_HOST`, else `hostname -s` once; if neither resolves nothing is posted. Every POST
is bounded at 2 s: a timeout parks reporting for 30 s and no new POST starts while the
timed-out fetch is still outstanding. Every failure is swallowed. Tests: `scripts/test-waker-mod.sh`
(hermetic, `claude plugin test`, 2.1.319+; also runs `scripts/waker-mod/reporter.test.ts`). A mod rides the existing plugin path unchanged: the hub installer mirrors `lib/plugin`
and `installPlugin` copies it to the plugin cache; `install-remote.sh` tars
`lib/plugin` wholesale and `remote-setup.sh` caches it. `enabledPlugins` loads it
in a plain `claude` with no `--plugin-dir` or `--settings`.

Claude Code older than the mod API (2.1.150) reads `hooks/hooks.json` as a
classic hook config, fails ("Failed to load hooks for teamster ... expected
record"), and logs a plugin error on every start; skills and agents still load.
So `scripts/mod-floor.py` runs before the plugin is cached (hub: `applyModFloor`
in `teamster-install`, run just before the settings merge so the verdict exists when
`subagentStatusLine` is decided; remotes: `remote-setup.sh` step 2b, with step 2c after it). Below
`lib/claude-mod-floor`, or when `claude --version` cannot be read, it removes
`hooks/` from the staged plugin, prints a loud "WAKE MOD UNAVAILABLE" block and
writes `lib/mod-status.json`. The install never fails on it. The marker is the
state at install time; a Claude Code updated afterwards is not seen until
the next install, and the live truth is whether the mod subscribes.

The same marker (`mod` = `shipped`; missing, unreadable or any other value counts as
unavailable) decides `subagentStatusLine`, which Claude Code deprecated in favour of mods.
Mod unavailable: the installers wire it as before, chaining an operator's own command via
`TEAMSTER_SUBAGENT_STATUSLINE_CHAIN`. Mod available: they heal an earlier install, removing our
entry (the `.py` or the old `.sh`, any basedir) and restoring the saved chain command as the
operator's own `subagentStatusLine`, then deleting the chain var. A non-Teamster command is
never touched, and settings are backed up before any write (hub: `installbackup`; remotes:
`settings.json.teamster-bak-<ts>`, step 2c, only when something changed). The main
`statusLine` is unchanged (it is not deprecated, and is the lead's exact plan-aware window).
The hub installer also writes `TEAMSTER_HOST` (short hostname) into the settings env, keeping
an existing value; the mod needs it to name the host. Code: `statusline_subagent.go`.

Every installed hooks module costs each Claude Code session a worker spawn and a
wait on the `tengu_plugin_hooks_modules` rollout flag (225 ms in one measurement),
`claude -p` included. `go test` does not see `mod-floor.py` change: use `-count=1`.

## Test

```bash
scripts/test-with-mysql.sh     # full Go suite against the test MySQL (-p 4, -timeout 30m)
cd src && go test -timeout 30m ./...   # same, with TEAMSTER_TEST_MYSQL_DSN exported yourself
go vet ./...
# clean install: reset a disposable test VM, then run ./install.sh there
skel/lib/scripts/selftest.sh   # 7 automated checks via claude --print
skel/lib/scripts/wms-smoketest.sh
scripts/clone-acceptance-test.sh  # teamster clone: revert -> clone -> verify -> revert
                                   # (needs SSH to SOURCE_HOST/TARGET_HOST/REVERT_HOST)
```

In a worktree, `go build`/`go vet`/`go test` need `GOFLAGS=-buildvcs=false` —
the worktree's `.git` is a pointer file, not a real repo, so Go's VCS stamping
fails. `lib/installrunner.sh` sets this already; set it yourself for ad-hoc
`go` invocations in a worktree.

Pass `-timeout 30m` to a full `go test ./...` against MySQL. `internal/store`
alone takes about 10 minutes on the hub, which is exactly `go test`'s default
per-package timeout, so without it the package fails with "test timed out".
`scripts/test-with-mysql.sh` defaults to 30m (`MYSQL_TEST_TIMEOUT`) unless you
pass your own `-timeout`.

`internal/store`'s conformance suite (`conformance_dim1-4_test.go`,
`dim6_test.go`) runs the same behavioral tests against every registered
backend via the `backends()` table in `store_test.go`: CRUD round-trip
(dim1), transactions/atomicity (dim2), concurrency/locking (dim3), typed
error sentinels (dim4), migration lifecycle, and cross-backend attribution
equivalence (dim6). The `sqlite` entry always runs (in-memory, pure Go, no
external server); the `mysql` entry needs `TEAMSTER_TEST_MYSQL_DSN` and,
through `internal/store/testguard`, FAILS without it (or when the server is
unreachable) unless `TEAMSTER_TEST_ALLOW_SKIP=1`, which turns it into a skip. Dedicated test MySQL at `127.0.0.1:13306`
(root/test) — deliberately non-durable (see `scripts/test-with-mysql.sh` for
the tuning and why), so treat it as disposable: a corrupt instance gets
`docker rm -f`'d and recreated via `scripts/test-with-mysql.sh --persistent`,
never repaired in place. The DSN must point at a server-level connection (no
database name) for the per-test-schema harness to work.

Never present a change as done without running `go build ./...`,
`go test ./...`, and (for anything touching the installer, hook client, or
plugin) a clean install on a test VM + selftest. Build success != feature
success.

## Hub vs remote install model

Single-user single-host is the simple case; the production model is one
**hub** with many **remotes**:

- **Hub** runs `hookd`, both MCPs (over HTTP), the WMS MySQL database, the
  dashboard. One hub per fabric.
- **Remote** is any host running Claude Code that participates. It runs
  the Python hook client (per-event, exits immediately), has the plugin
  installed, and schedules the token-scraper (and the codex-scraper when
  Codex is wired) from cron or launchd; those scrapers keep small cursor
  files. It has no database and no hub services. A remote without Codex
  wired runs no daemons; with Codex wired it also runs one,
  `codex-context-subscriber` (launchd KeepAlive on macOS, `@reboot` cron
  plus an immediate background start on Linux).

Settings.json on a remote points `TEAMSTER_HOOK_SERVER_URL` and the MCP
endpoints at the hub. `TEAMSTER_HOST` carries the short hostname so the
hub can attribute events. See `docs/specs/REMOTE-INSTALL.md`.

The hub's own `TEAMSTER_HOOK_SERVER_URL` is written with the hub's **hostname**
(`os.Hostname()`), not `localhost` — hookd binds all interfaces, so this works
for both hub-local and remote clients, and lets `teamster install-remote`
propagate a remote-reachable `--server` by default. Reinstall heals a stale
`localhost`/`127.0.0.1` value but preserves a real hostname/FQDN or an explicit
`--hookd-endpoint`.

**macOS is a remote-only platform.** The hub installer (`install.sh` /
`lib/installrunner.sh`) hard-fails on Darwin — run it on the Linux hub and
enroll the Mac with `teamster install-remote <user>@<mac>` over SSH. On macOS
the remote uses a launchd LaunchAgent (not cron) for the token-scraper, and
Agent-Teams teammates run as separate top-level sessions (see Pitfalls).

## Components — what each one is for

| Binary | Purpose | Notes |
|--------|---------|-------|
| `teamster` (Go) | Hook client + CLI on the hub | Forked per hook event. Reads JSON from stdin, enriches, POSTs to hookd. Must exit 0 always. Also serves as the CLI: `start`/`stop`/`status`/`wms-reset`/`tags`/`setup tags`/`wms drain`/`wms list`/`wms close`/`wms gc`/`wms review-sweep`/`install-remote`/`backup`/`restore`/`clone`/`pricing`. `pricing` (`list`/`add`/`close`) edits the `model_pricing` rate card — see `teamster pricing help`; like every CLI subcommand it resolves its DSN from `$TEAMSTER_STORE_DSN`, then `teamster.yaml`, so an unset env var reaches the live hub, and opening the store auto-migrates. `wms review-sweep` is the nightly two-stage lifecycle-hygiene sweep (issue #11): Stage 1 parks a stale `review`-state WorkUnit or idle Outcome to `on_hold` (reversible, no SQL); Stage 2 abandons only what the sweep itself parked, if untouched past a second threshold. Disabled and dry-run by default (`ReviewSweep.Enabled`/`Confirm` in `teamster.yaml`). Distinct from `rollup --sweep`'s cost-attribution sweep despite the shared name — see `skel/doc/specs/semantic-conventions.md` §4.8. |
| `teamster.py` (Python) | Hook client on remotes | Pure stdlib, no third-party deps. Same wire contract as Go version. On pane-backend teammates whose payload lacks `agent_type`, derives teammate identity from the transcript's `agentName` and echoes hookd's `additionalContext` on PreToolUse **and** UserPromptSubmit. `TEAMSTER_DEBUG_RAW=1` dumps raw hook stdin to `var/raw-hook-debug.jsonl`. |
| `hookd` | HTTP event server | `POST /event` → JSONL append; serves `/` dashboard, `/wms`, SSE `/events/stream`, `/health/api/*`, `/health/stream`, and the MCP surfaces `/mcp/roster`, `/mcp/health` (rejected in read-only mode). Also `POST /context` (Codex posts must carry `runtime=codex` and `context_source=codex_appserver` together; Claude Code posts add optional `source:"mod"` -> `context_source` `mod` (400 for any other value, and for codex), `agent_id` (the roster's name for `(session_id, agent_id)` replaces the posted `agent_name`; if neither yields a name the answer is `200 {"status":"skipped"}` and nothing is written, so an agent report never lands on the lead's row) and `context_breakdown` (JSON object, at most 8 KiB, stored verbatim in `agent_health_gauge.context_breakdown_json`, unknown category names kept; free text (model, agent name, statusline values, breakdown strings and keys) has C0/C1/DEL control characters stripped hub-side by one shared sanitizer (`internal/agenthealth/sanitize`); an unusable breakdown is dropped and the totals stored, with `"breakdown":"dropped_*"` in the answer; an `engine` breakdown belongs to a top-level agent: the lead, or a pane teammate (a lead-shaped report re-attributed to it, which its own mod measures exactly), so one for an agent_id-resolved or explicitly named row is dropped as `dropped_engine_not_lead`. The collector treats a pane-backend row (roster `backend`, never the name) like a lead: its engine breakdown is kept and only gains transcript children; an engine breakdown stored on any other non-lead row is replaceable by its transcript envelope, which also heals rows poisoned earlier, and so is a `source:"transcript"` post's case below)). `source:"transcript"` is the remote token-scraper's post (stored `context_source` `scraper`, which counts as a reported source, fresh for 150 s (`gauge.ScraperFreshFor`: the scraper posts about every 60 s, so 60 s would let each report lapse before its successor), where mod/statusline are fresh for 60 s; its breakdown must itself be source `transcript` or is dropped): it never overwrites a fresh (60 s) mod/statusline report's totals (a stored scraper report does not block it: a newer scraper post overwrites an older one), never replaces a stored engine breakdown on the lead or a pane teammate (hookd attaches `messages` children computed from the envelope instead; on any other non-lead row a stored engine breakdown was forged or misrouted and the posted envelope replaces it), and replaces an absent or transcript one; it is a read-then-CAS (`gauge.ConditionalReportWriter`), retried once, then 409. A transcript post never shrinks a reported window: it is stored with the stored row's window if that came from a reported source (any age), else the session's lead row's reported window (a subagent inherits it), else the posted value, and the envelope's `window`/`free` and the row's free/fill are rewritten to agree (`resolveReportWindow`). A `source:"mod"` report whose breakdown is an engine envelope carries the stored `messages` children forward onto the new envelope (rescaled to its `messages.tokens`, keeping their original `children_measured_at`) only while they are at most 120 s old (`breakdown.ChildrenCarryMaxAge`, `Rescale`), in one CAS on the stored breakdown (retried once, then the plain write, losing the children for one cycle rather than the report). `source` and `context_source` together are a 400. A lead-shaped report (no `agent_name`, no `agent_id`) from a session with no lead roster row and exactly one pane-backend row (subagent rows ignored; looked up via `RosterFilter.SessionID`) is stored on that teammate's row, not a phantom `(session,"")` lead row (`paneTeammateForSession`, N4); the first such attribution per session deletes the leftover `(session,"")` row if it has no `roster_id` (`gauge.PhantomLeadCleaner.DeletePhantomLead`, self-heal of the phantom the teammate's earlier reports created). `GET /api/events` (a bare JSON array of enriched JSONL records, newest first; allowed in read-only mode) takes `limit` (default 100, max 500), `since`, and the optional filters `session_root=<lineage root session id>`, `agent=<name>` and `agent_id=<id>` (an instance-stamped record must equal it, an unstamped one falls back to the `agent` name match; hookd stamps `agent_id` on records from the hook payload's own `agent_id` (which names the instance even when two same-named subagents race the name FIFO; the agent name is then resolved by that id: registry, else roster, else the FIFO), falling back to the emitter's roster row only when the payload has none, and never from a client-supplied `_agent_id`): only records stamped with that `session_root` match (never a bare name; unstamped records never match), `agent` is compared normalised (leading `@` stripped, trimmed, lowercased) and `agent`/`agent_id` require `session_root` (400 otherwise), and the lead is `agent=` (empty), `lead` or `team-lead`, matching `agent_name ""`; a filtered call defaults `limit` to 200, scans only the last 32 MiB of `events.jsonl` (`eventsScanWindow`) and sets `X-Teamster-Truncated: true` when more matches exist than were returned or older history lies outside the window (ctop's `f` filter backfills from it). Also `POST /telemetry` (stamps `token_ledger.rate_id`), `POST /session` (Codex sessions upsert), `GET /rates` (pricing table for store-less scrapers; allowed in read-only mode). Registry: `intercept.LoadWithOverlay` (embedded default, optional `$BASEDIR/etc/interceptors.yaml`; a bad file falls back to the default, never blocks ingest). A `/event` payload that already carries `tag` + `display` (a relayed, pre-enriched line) is written as-is ONLY on a replica (read-only mode, the relay's target, `Server.preEnriched`); on a hub it is an ordinary untrusted event, so its forged `session_root`/`team`/`agent_id` are discarded and re-stamped from hook-verified data. A filtered `/api/events` scan skips (and counts) lines over 8 MiB instead of stopping, and pre-checks each line for the root id before parsing. Auto-registers agents on first hook event and tracks per-agent turn state in memory. On a `Stop` event it may answer `{"decision":"block","reason":"mailbox: N item(s) waiting — …"}` (the only event that carries those keys) while the agent's mailbox is non-empty, and only when the client marks the Stop `_stop_block:1`; the mailbox wake engine (`wake_target`/`wake_log` tables, `internal/mailbox/wake`) is wired in `internal/server/mailbox_wake.go`. **Identity invariants:** (1) Claude instance identity is `agent_id`-first (`registerNewSubagentInstance`): a `(session, name)` row owned by another `agent_id` is never adopted (new instance becomes `@name-2`, teamster#27). (2) Every roster write goes through `upsertRoster`, which flushes the 30s lineage cache; a write that changes `parent_ref`/`team_name` must never be followed by stale stamps. (3) Event records are stamped with `session_root` (lineage root via `internal/lineage`.`Root`) and `team` (the root's roster `team_name`); both are **omitted when unresolved** — absence means "resolve client-side", never a guessed value. Client-supplied `_session_root`/`_team` are discarded as forgeable; `_parent_session_id` is trusted as a hint. Relay passthrough records are already enriched and skipped (`isPreEnriched`). (4) **`sessions.team_name`, written by `registerPeer`, is the only source of a real team name.** The harness's launch-arg team (`--team-name`, `session-<8hex>`) is a different namespace and must never be adopted as one (see Pitfalls). (5) `UpsertRosterEntry` keeps an existing `parent_ref`/`team_name`/`agent_id` when a later post omits them; A `/context` report also links its gauge row to the roster: hookd resolves `(session, agent)` -> `roster_id` (`linkRosterID`, positive lookups cached) and the report write stamps it only onto a NULL `roster_id` (first link wins), so a new session's `ctop` detail and liveness work from its first report instead of waiting for a `token_ledger` row. Hook events carry the runtime: the sessions/roster upserts on the hook path take `_runtime` from the event (`runtimeFromData`; the Codex hook client sets `"codex"` on every event, absence means `claude_code`), so a Codex hook event no longer overwrites what `POST /session` wrote. `POST /session` with `relationship:"subagent"` derives `parent_ref` from the root thread's row. Subagent `description` and the `.meta.json` `parent_ref` self-heal (`selfHealParentRef`) are in `internal/server/server.go`. Registering a new instance whose parent or description is still unknown also schedules a bounded timed sidecar re-read (`healTimed`, 1-150 s after registration, uncounted against the event-driven heal budget) so an idle short-lived teammate still gets its `parent_ref` when Claude Code writes the sidecar late; a not-yet-written sidecar logs at Debug, other read errors at WARN. Details: `skel/doc/specs/semantic-conventions.md`, `internal/server/lineage.go`. |
| mailbox (in `hookd`) | Agent mailbox, Rule IX | `POST /mcp/mailbox` serves five tools over a private SQLite store (`<DataDir>/mailbox.db`); content goes in `mailbox_queue`, which stores it and wakes the recipient only where the hub can reach it (`wake`: `sent`/`in_flight`/`busy`/`unreachable` and `wake_hint`: `will_wake`/`poke_required`/`poke_pending`/`no_delivery_path` in the response; in-process teammates and remote hosts are never woken); `SendMessage` carries only a returned `poke` `{to, message}` (present only when `wake_hint` is `poke_required`, i.e. `wake` is `unreachable` and the recipient is addressable), nothing otherwise. The wake engine (`internal/mailbox/wake`, `internal/server/mailbox_wake.go`) registers hub-local recipients from their hook events into the `wake_target` table, logs every decision in `wake_log`, answers a `Stop` with `{"decision":"block","reason":…}` while mail waits, only when the client marks the Stop `_stop_block:1` (the `decision`/`reason` keys exist only on Stop responses), and runs a 60 s re-wake sweep; `TEAMSTER_MAILBOX_WAKE=off` disables it. Claude Code's HTTP MCP request carries only `_meta["claudecode/toolUseId"]`, so hookd stashes identity from the matching PreToolUse and injects `_meta.session_id/session_root/agent_type/agent_id/agent_name` (stash entries live 15 min; no match in 2 s = "cannot identify caller", an expired entry gives a distinct error; client-supplied `session_root`/`agent_name`/`agent_id` are always stripped). Mailbox = (session root, canonical name); names are trimmed/`@`-stripped/lowercased; caller name = `agent_name` → `agent_type` → `team-lead` for hook-verified callers only (client-supplied `agent_type` and `identity_verified` are stripped too); `agent_name` is a teammate's spawn name (never the `-2` suffix), an Agent-tool subagent's unique roster name (mailable and nudged, not pokeable). `mailbox_checkin` only for your own mailbox (-32003 `FORBIDDEN`); depth/inspect/history read any, but `history` bodies only for the owner or `team-lead`. Explicit-`session_id` callers (curl/Codex) can still claim a session but are the reserved sender `~unverified` (not `team-lead`, not any agent; no bodies, no check-in of anyone's mailbox); names starting `~` are reserved; the marking is detection and deception-removal, not an access control; only Claude Code gets hook-verified identity. `mailbox.RunPurger` blanks delivered bodies after the 600 s grace within one purge interval. Details: `skel/doc/specs/architecture.md` "Agent mailbox". |
| `health-collector` | Muster: health gauge collector | Hub daemon, 15s poll interval. Polls `token_ledger` for per-agent token usage (recorded exception E2 — direct SQL read of another concern's table), computes context window usage, writes `agent_health_gauge` rows via GaugeStore. Prices via `pricing.Resolver` over the store directly (not `pricing.ComputeCost`). Resolves `roster_id` per agent via `ResolveRosterID`; `roster_id` is shared and first-link-wins (hookd's `/context` write fills a NULL one, the collector writes `COALESCE(new, stored)`), so neither writer erases the other's link; a session with no `token_ledger` rows yet is skipped by the collector (no cost, tokens, pressure level or composition until its first ledger row), and only the report columns plus `roster_id` exist on its gauge row. The gauge sweep (`GaugeStore.SweepOffline`) joins `agent_health_gauge` to `sessions` (recorded exception E3 — direct SQL read of the store concern's table). Model sourced from `token_ledger.model` only (never hookd events — see `~/gh/teamster-context-bug.md`). Static context-window table: a model-family map (`modelClassContextWindows` in `teammate_context.go`: opus, sonnet, haiku and fable are all 1M) with `defaultContextWindow` = 1M for an unknown model; the old `[1m]` name heuristic is gone because a Pro account can get 200k on a model whose name implies 1M, so a reported window (mod/statusline) is the only authority and this table is only a fallback. The remote `token-scraper.py` uses the same family mapping and default (`_bd_window`; its tests read the Go `TestContextWindowForModel` case table). A `/context` report with `context_source` `mod` or `statusline` younger than 60 s, or `scraper` (a remote's transcript report) younger than 150 s (`gauge.FreshReport`), wins over every derived signal on lead **and non-lead** rows (window, used, fill and, for non-lead rows, the reported model); only stale or absent reports fall back to transcript/ledger/heuristic. `context_breakdown_json` is carried forward when the collector rebuilds a row, like `statusline_json`, except where `chooseBreakdown` writes a transcript-derived one (below). **Column-scoped writes (N3):** the collector never rewrites a whole row from a stale `Get`. `gauge.ColumnScopedWriter` splits ownership: hookd's `UpsertContextReport` owns the report columns (window/used/free/fill, `context_source`, `context_reported_at`, model, `statusline_json`, breakdown), `UpsertCollector` owns the rest and writes the report columns only while the stored `context_reported_at` still equals what it read (CAS); the breakdown column is guarded on its own prior value so a totals-only refresh cannot void it; `last_activity_*` are monotonic (an older timestamp never overwrites a newer one). A newer hookd write always wins. **Transcript breakdown (Claude Code 2.1.300+ `api-request` rows (any 2.1.x patch >= 300 passes the version gate); estimated):** `internal/transcript` rebuilds each request from the transcript and counts characters per category; a per-agent `Calibrator` (fixed per-category chars/token priors plus an online scale fitted to that agent's own exact usage) turns them into tokens anchored to the request's exact usage (`total_basis` `usage`) or, when a fresh mod/statusline total exists, scaled to it (`mod`). A version/shape/chain gate or a calibrator divergence (mean error > 15% over >= 5 samples; lead also vs the engine total) writes nothing, and the stored breakdown ages by its `measured_at`/`children_measured_at`; nothing is ever stripped. Who gets what (`chooseBreakdown`): a lead-like row (the lead, or a pane-backend teammate decided by the roster's stored `backend`, never the name) with an engine breakdown keeps it exact and only its `messages` row gains estimated `children` (scaled to sum to the engine's messages tokens); every other row, and a lead-like row without an engine breakdown (`claude -p`, mod inert), gets a full `source:"transcript"` envelope, which replaces an absent or transcript-sourced breakdown and also an engine breakdown on a non-lead non-pane row when its backend is KNOWN (a forged or misrouted one; an unknown backend after a failed roster lookup leaves it alone). The breakdown step also runs for a known row with no new ledger rows (an idle agent). **Tool-call counts:** `tool_call_counts_json`/`tool_calls_total` come from the agent's own transcript (assistant `tool_use` blocks deduplicated by tool_use id, cumulative per session and agent, rebuilt by re-walking after a restart) with `tool_counts_scope` `agent`; only an agent with no local transcript falls back to the Prometheus host+agent_name aggregate, stored with scope `host` (the metric has no session label, so every lead on a host shares one bucket and it resets with hookd); migration v83 backfilled pre-existing counts to `host`, and the collector never writes an empty scope. The lead's stored `context_source` may alternate between `mod` and `statusline` (the un-throttled statusline post overwrites the mod report every ~10 s): a label only, both are fresh reported sources. The collector also deletes a pane session's leftover `(session,"")` row (no `roster_id`; same `pane.TeammateName` predicate as hookd) once per session per process, and a transcript line over 16 MiB is skipped and counted instead of buffered. Codex-runtime rows instead keep the latest `codex_appserver` report from `codex-context-subscriber` regardless of age (`chooseCodexContext`), never the Claude default; no report yet = 0 with source `heuristic`. Agent-Teams teammates get context occupancy from their own transcript (`teammate_context.go`), since the statusLine channel only ever fires for Agent-tool subagents (`gauge.ContextSourceTranscript`/`Fallback`/`Unavailable`); the same file also locates subagent, pane and lead transcripts for the breakdown, by roster backend (in-process/subagent: `agent_id`; pane/lead: session id). The in-process transcript is located by the roster's `agent_id` (`findTeammateTranscript`: `<project>/<lead session>/subagents/agent-<agent_id>.jsonl`, newest match; the `.meta.json` sidecar supplies only the model and is neither a gate nor a name lookup — taskKind is absent for Agent-tool subagents), so an auto-numbered `@name-2` teammate resolves correctly; there is no name-based fallback, a row without a known `agent_id` or file simply has no transcript yet. The `agent_id` is cached from the same `GetRosterEntry` as the team name. Per-agent cost sums each new `token_ledger` row's own component token columns (input/output/cache-read/cache-write, split by 5m/1h TTL tier) via `costForRows`; `session_total_cost_usd` (lead's row only) is a stored-value `SUM(cost_usd)` over the whole session, immune to a stale pricing table. `--metrics-addr` serves Prometheus `/metrics`, including the pricing `Resolver` stats collector; empty (disabled) when the flag is absent, but the installer always passes `--metrics-addr=:<port>` in the systemd unit, the port being `teamster.yaml` `health-collector.metrics_port` (the one home for it, like the `mailbox.*` keys; `TEAMSTER_HEALTH_METRICS_PORT` carries it to `teamster`, which renders it into the `prometheus.yaml` scrape target). The default is 9126 (kept so existing scrape configs stay valid); on a fresh install or an install whose yaml has no value, if a listener that is not our own health-collector holds 9126 (e.g. another exporter) the installer picks the next free port, records it in the yaml and warns on stderr; an operator-set value is never changed, only warned about (with a free-port suggestion) when something else holds it, and an unidentifiable listener keeps the default with a warning. Our own collector is recognised by the listener's `/proc/<pid>/exe` matching `$BASEDIR/bin/health-collector`, never by the `ss` comm name, which the kernel truncates to 15 characters (`health-collecto`); only an unreadable `/proc` falls back to a >= 14-character prefix of the name. If the port cannot be bound at start the collector logs one WARN, serves no `/metrics`, and keeps running (the gauge never depends on it). |
| `ctop` | Muster: terminal fleet dashboard | Bubbletea TUI, `cmd/ctop/`; one fleet view (`fleet_view.go`): team tree, per-agent health/cost, activity log. Rows group by `parent_ref` lineage (`groupBySession` over `cmd/ctop/lineage.go`, shared `internal/lineage`.`Root` with hookd); `team_name` is never a merge key. **INVARIANT: `lineageIndex` is built from the complete, UNFILTERED poll result — filtering (`--team`) is a display concern and must never change identity resolution.** **Identity rule:** every `@nickname` colour (tree, activity pane, and `feed`) is salted with the full lineage-root session id; `#team` labels use the bare team name with an empty salt (#20). The activity pane prefers hookd's stamped `session_root`/`team` and resolves from the snapshot only when absent; `team` comes from the lineage root only. A blank team renders `?`/the root prefix8, which is the correct rendering of "no registered team name". Activity text for a row comes from `resolvedActivity` (health poll authoritative, SSE overlays only if strictly newer). Known residuals (header tint of duplicate-named teams and of teamless groups; a lead absent from the snapshot) are documented in `resolveRecord` and the fleet header code; do not "fix" them by reaching back into the filter. Session header rows are column-aligned across every header (label, age, `(user@host)` with user and host coloured by `EntityColor(x,"")`, a greedy GOAL column, session hash, collapsed-count); the GOAL text is the lead row's `session_goal`, a field `GET /health/api/agents` adds (`internal/server/health_focus.go`: the title of the session's strategic outcome, a work unit resolving to its parent outcome; memoised 10 s per session) and which never touches `current_focus` (the Grafana Fleet View and teamless session labels read that as free focus text). Truncation is cell-accurate (`truncCells`), so wide runes keep every column in place. The tree is built in one pass (`fleetTreeBuild`): the header connector is level one of the guide chain, children sit two cells in, an outer guide survives the depth cap, and a teammate with no `parent_ref` nests under its own session's lead (display only). Agent rows carry no runtime column; the glyph lives on the header row. `d` on an agent row replaces the activity log with that agent's snapshot detail (`esc` or `d` closes; it follows the cursor; PgUp/PgDn scroll it only when the content is still taller than the pane after collapsing). It is rendered by the pure `renderDetail` (`detail_view.go`; styles, gradients and bars in `detail_style.go`) as four aligned tables in fixed dark colours: a label/value summary grid (rule throughout: magnitude numbers carry the gradient, labels never do) (agent, model, liveness, ..., `focus`, `last req`), a context line (fill bar, `used / window`, free, `via <context_source> · <age>`, `[1m]`/`[reset?]` chips), an output-mix line (its bar is the same width as the context bar at every terminal width; segment names keep their segment colour, the percentages carry the share gradient), the context breakdown and the tool calls (side by side from 120 columns, else stacked). Breakdown: categories verbatim snake_case, used rows by tokens desc then name asc with a bar scaled to share of used context and a red-to-green positional gradient, the `window` % column beside it, then a rule and `autocompact_buffer` (`▒`), `free` (whole-bar colour from fill, reddening as free shrinks) and deferred rows (`not loaded`); labelled from the breakdown's own `source` (`[exact] via mod` for `engine`; `[est ±x%] via transcript` for `transcript`, `[est]` without `accuracy_pct`, plus ` · mod total` when `total_basis` is `mod`; never the row's last-writer `context_source`), with its age (`4s ago`, warn after 60 s, `stale 14m` after 10 min). An engine `messages` row's transcript `children` sit beneath it as `~ name  ~tokens` rows with half-height `▄` bars (tokens desc; display-only, never in any total or percentage base), and a `~ split est. via transcript` note on the parent row when it fits, else on its own line under it (so a wider terminal never shows less; the bar grows with the width, up to 56 cells); with no breakdown just a `context source` line. Tool calls: every tool (no top-N), count desc then raw name asc, MCP names shortened to `server·tool` (a repeated `server_` prefix dropped, server clipped before tool), bars scaled to each tool's share of all calls, with the same green-to-red gradient as the breakdown (the count and share numbers carry the row's colour, so a dominant tool is red); the header says `this session` for `tool_counts_scope` `agent` or absent and `host-wide · since hookd start` for `host`; the summary grid's `tools` number is the sum of those counts (the table total), falling back to `tool_calls_total` only when there are no counts. When the pane is too short it collapses in a fixed order (tool rows down to 3 plus `+k more`, children to 3, deferred merged, sub-1% rows merged, children dropped, tools to one line, `roster/session/parent` and `last req` dropped, output mix dropped) and re-grows the tool rows into whatever that freed, then scrolls. Every sort has a name tie-break so rows never swap between polls. The lead is titled `@lead`. The status bar shows `visible`/`active` counts, burn rate, sort, poll state and the key hints `d detail · m mail · f filter · q quit · ? help`; it drops its lowest-priority segments (hub, time, sort, burn, poll, sse) to fit the terminal width, and there are no closed/WARN/CRIT counts. `f` pins the activity log to the agent under the cursor (title `activity · @name (f clears)`, `filter @name` in the status bar): the whole buffered history is re-filtered, not just the visible rows, and live events for that agent keep arriving; identity is the lineage-root session plus the agent instance: `agent_id` when both the event record (hookd stamps it) and the pinned row carry one, else the normalised agent name (the pair the `@nickname` colour salt uses), never a bare name, so same-named agents in different sessions, or a respawn in the same one, never mix. `m` on an agent row replaces the log with that agent's undelivered mail, oldest first (`mail_view.go`; pure `renderMail`; mutually exclusive with `d`; `esc` or `m` closes; PgUp/PgDn scroll; refreshed on the poll tick): per mail a From (the tree's `@nickname` colour, `team-lead` shown as `@lead`), Date, live-ticking Age, `[STOP]`/WU chips, then the wrapped body behind a dim `│ ` gutter (so a body cannot imitate a header), with a rule between mails. It is a strictly read-only peek over `GET /health/api/agents/{roster_id}/mail` (`handleHealthAgentMailAPI`, `internal/server/health_mailbox.go`, reading `MailboxStore.History` and never `Checkin`, so nothing is marked delivered); bodies are returned only to a `peerIsHubLocal` caller, otherwise `body_withheld:true` and ctop shows `[body withheld]`; the response is `Cache-Control: no-store` and bodies are never logged. Mail bodies are untrusted agent text: ESC, C0 other than newline/tab, bidi controls and zero-width/format characters are stripped at the decode boundary. `f` is the only log filter (the old all/selected/alerts cycle was removed with the health view). The pin stays on the chosen agent while the cursor moves (following the cursor would make the log jump on every `j`/`k`); `f` again clears it, `esc` first closes an open detail pane (back to the filtered log) and then clears the pin; `f` on a team header does nothing. Pinning first shows what ctop's buffer already holds (the last 1000 displayable events), then fetches that agent's history from hookd (`GET /api/events?session_root=…&agent=…[&agent_id=…]&limit=500`, newest first) and merges it into the buffer, de-duplicated by event signature and re-checked against the pinned identity; the pinned agent's merged events are not evicted by live traffic (a cap of their own), and live events keep arriving. While the fetch is in flight the title says `loading history…`; on a hub error, timeout or bad body the buffer-only result stays with `history unavailable`. A late answer for a pin that was cleared or moved is dropped. The health list endpoint omits the breakdown by design; only `/health/api/agents/<id>` and `health_getAgentSnapshot` carry it (any agent now, not only the lead). |
| `feed` | Terminal activity viewer | Tails JSONL, ANSI colorizes. Built from `cmd/feed/`. |
| `activity-mcp` | MCP stdio (activity) | **No-op.** Tools just return confirmation strings. Real data extraction happens in the hook from PreToolUse payloads — that's how we get `agent_type` for teammate attribution. Includes `setMode` for session mode switching. |
| `wms-mcp` | MCP stdio (WMS) | Outcome/WorkUnit CRUD, tags, focus, dependencies over MySQL/MariaDB via `TEAMSTER_STORE_DSN`. Includes `wms_search`, exposing the `wms.Search` primitive as granular `[]Hit` (the same engine `teamster search sessions` groups into session rollups). Also includes `wms_renameOutcome`/`wms_renameWorkUnit` for title-only renames (no state-machine validation). `wms_claimWorkUnit` returns the WU's `brief`; the `pending`→`active` status transition is an atomic CAS, and the call also requests a focus interval alongside it — that open is hookd's, asynchronous and best-effort, and may be declined — see "dispatch-package" below. `wms_deliverResult` stores an agent's output durably in `wms_deliverables` and transitions the WU active→review; `wms_listDeliverables` reads back stored deliverables for a work unit (oldest first, last row is the current answer). `wms_addOutcomeParent`/`wms_removeOutcomeParent` restructure the Outcome DAG after creation; `wms_addRelation`/`wms_removeRelation`/`wms_listRelations`/`wms_listRelationKinds` manage typed post-delivery relation edges (`outcome_relations`) — see `skel/doc/specs/semantic-conventions.md` §4.6. State changes posted to hookd via `HookObserver` when `TEAMSTER_HOOK_SERVER_URL` is set. |
| `rollup` | Cost-attribution pipeline | Allocates token spend to WMS entities via focus intervals. Flags: `--reallocate`, `--recover-focus`, `--recover-warmup`, `--recover-gaps`, `--recover-directives` (focus-less remote teammates → entity named in their dispatch brief), `--repair-focus-intervals` (one-time fix of negative-width focus intervals from the dual-writer/async race), `--synthesize-remote-orphans` (remote sessions with no focus/directive/transcript → temporal correlation with concurrent focused sessions on the same host), `--synthesize-focus <file>`, `--sweep` (chains all deterministic passes; `--sweep --dry-run` writes nothing and makes no LLM calls (it skips the allocate pass and, with `--sweep-llm`, logs how many sessions it would have synthesized), `--sweep --reallocate` clears entity-less attribution rows before the allocate pass; the timer passes neither), `--sweep-llm` (adds LLM-assisted synthesis), `--count-orphans` (print processable orphan count; checks local transcript existence), `--reprice` (rate-card drift tool; mutually exclusive with every other rollup flag, and the `--reprice-*` flags require it). `--reprice` recomputes each `token_ledger` row with a non-NULL `rate_id` from that row's own rate and reports rows whose stored `cost_usd` differs by more than 0.000001; `--reprice-dry-run` (default true) writes nothing, `--reprice-apply` rewrites only `cost_usd` (never `rate_id`) and journals each change to `reprice_journal` (requires `--reprice-reason`; conflicts with an explicit `--reprice-dry-run=true`), `--reprice-repoint` instead moves stamped rows to the `rate_id` the shared resolver picks at each row's own timestamp (skipping class-estimate and unresolvable targets and sentinel rows), recomputes `cost_usd`, and journals old/new rate_id and cost (dry-run by default; apply needs `--reprice-reason`); `--reprice-revert --reprice-reason <original reason>` undoes those repoints for rows still at the journaled rate_id; `--reprice-backfill` instead stamps `rate_id` on NULL rows by resolving (runtime, model) at the seed `valid_from` without changing `cost_usd` (dry-run by default; unresolved models stay NULL), and `--reprice-session`/`--reprice-model`/`--reprice-since <duration>` filter either mode. Embedded-fallback sentinel rows are excluded from drift. See `docs/pricing-runbook.md`. Both the normal and `--sweep` paths end with `reconciler.ReconcileSince` (`cmd/rollup/reconcile.go`) as a non-fatal verification pass: it compares recent sessions' ledger cost against OTel and stores verdicts in `cost_verification`; a failure is logged and never fails the pass. Reversible: `--unrecover`, `--unrecover-warmup`, `--unrecover-gaps`, `--unrecover-directives`, `--unrepair-focus-intervals`, `--unsynthesize-remote-floor`, `--unsynthesize`. |
| `classify` | Interval phase + work-type classifier | Derives `phase` and `work-type` tags on intervals/workunits from rule-based signals. Recovers missing required lifecycle tags on work units (safety net for dispatch gaps). Run by systemd timer every 10 min. `--reclassify` re-derives from scratch. `--dry-run` logs lifecycle recovery intent without writing. |
| `token-scraper` | Session transcript scraper | Reads **Claude Code** session JSONL transcripts and POSTs per-message token usage to hookd's `/telemetry` endpoint. Codex has its own tailer (`codex-scraper`) — this one never reads Codex data. Prices via `pricing.Resolver` over the HTTP `RateSource` (hookd's GET `/rates`; no store connection), falling back to the embedded tables with a WARN. The Python port (`skel/lib/scripts/token-scraper.py`, remotes) also runs the transcript context-breakdown pass after telemetry and cursors are saved (so it can never delay `/telemetry`): the Go `internal/transcript` algorithm, gate, calibrator and envelope are the reference, pinned by `testdata/breakdown/parity.json` and `test_token_scraper_breakdown.py`; it POSTs `/context` with `source:"transcript"` for agents whose transcript only that host can read. Counts-only state lives under `<data_dir>/scraper-breakdown/`; `TEAMSTER_CONTEXT_BREAKDOWN=off` disables the pass and `TEAMSTER_CONTEXT_BREAKDOWN_LEAD=off` skips the lead's transcript only. |
| `codex-scraper` | Codex rollout-JSONL cost/ledger tailer | Oneshot (systemd timer, every 10 min), **not** a daemon. Tails `~/.codex/sessions/**/rollout-*.jsonl` (+ `archived_sessions/`) and is the **sole writer** of Codex cost data: POSTs per-`token_count` ledger rows to hookd's `/telemetry` (cost derived from `last_token_usage`) and upserts the Codex `sessions` row via hookd's `POST /session` (a second, identity-only writer of that row is `codex-context-subscriber`; the scraper is the sole *cost* writer; no direct store connection anymore — migrated so the hub binary and the Python remote port (`skel/lib/scripts/codex-scraper.py`, staged on remotes/client-mode installs) share one HTTP code path; hookd's hook pipeline never fires for Codex either way). Every row carries `runtime='codex'`. Codex 0.142.x `thread_spawn` subagents write their own rollout file whose `session_meta.session_id` is the **parent** thread's id, so subagent spend books under the root `session_id` (falls back to the file's own `id` on 0.137.0, which lacks `session_id`); `message_id` is keyed by the file's own thread id to avoid sibling collisions. Subagent files register with `relationship:"subagent"` + `agent_id` (the thread id); `agent_name` follows the identity rule in `skel/doc/specs/semantic-conventions.md` §10.3 (single definition; a nameless subagent is `@` + the last 8 id characters). A `thread_source=="guardian_review"` (0.174.0 auto-review) thread registers nothing: its rows are booked under the parent thread's `agent_name` and priced at the parent's model, waiting (logged once, retried) if the parent has not been scanned. Prices via `pricing.Resolver` over the HTTP `RateSource` (hookd's GET `/rates`), falling back to the embedded tables with a WARN. See `docs/specs/CODEX-INSTALL.md`. |
| `codex-context-subscriber` | Codex context-window reporter | Pure-stdlib Python daemon (`skel/lib/scripts/codex-context-subscriber.py`; systemd `Type=simple` on the hub, a launchd KeepAlive LaunchAgent on a macOS remote, `@reboot` cron plus an immediate background start on a Linux remote). Attaches passively (never answers approvals) to Codex's shared app-server daemon over its control socket (WebSocket over `$CODEX_HOME/app-server-control/app-server-control.sock`), subscribes only to Active threads (a resume pins a thread in the daemon: one-shot snapshot at startup / `thread/started`, unsubscribe on idle), and on each `thread/tokenUsage/updated` POSTs to hookd's `/context` with `runtime=codex`, `context_source=codex_appserver` (must be set together; pct clamped to [0,100] on both sides); fill = `last.totalTokens / modelContextWindow`. Same `session_id`/`host` and the same `agent_name` rule as `codex-scraper` (semantic-conventions §10.3). Also POSTs hookd `/session` when it learns a non-ephemeral thread and at most once per 60 s per active thread (heartbeat), so a subagent is visible in `ctop` immediately and its roster row stays live; it lands on the same gauge row (`codex-scraper` stays the sole *cost* writer; this is the second `/session` writer, a recorded exception). Idles with backoff when no Codex socket exists. On the hub the systemd unit is installed only when `--codex-mode` is not `none` (and hookd is in systemd mode), restarted on upgrade, and covered by `teamster stop`/`status`. On remotes it is installed by `remote-setup.sh` Step 9 when Codex is wired (`install-remote` forwards `--codex-mode`), and `teamster stop`/`status` do not cover it, because they do not exist on a remote (`bin/teamster` there is the Python hook client, `install-remote.sh:258`, not the Go CLI). `codex --no-daemon`/`--oss`/`--profile`/`-c` sessions run in-process and are invisible to it. See `docs/specs/CODEX-INSTALL.md`. |
| `mcp-scraper` | MCP tool-call telemetry tailer | Oneshot (systemd timer, every 10 min), not a daemon. Tails hookd's `events.jsonl`, filters to completed (PostToolUse) `mcp__*` tool calls, and ledgers one row per call into `claude_telemetry.mcp_tool_calls` — a call-volume instrument (WP11 §2), not an audit trail (no `tool_input`/entity-id capture). Cursor + copytruncate guard, generation recovery from `MAX(source_generation)+1`. Ledger table is created at install time under `--store-mode=install`; under `--store-mode=managed`/`external` the binary's own `CREATE TABLE IF NOT EXISTS` creates it on first enabled run (requires `CREATE` on `claude_telemetry`). Config-gated (`MCPScraper.Enabled` in `teamster.yaml`, or `TEAMSTER_MCP_SCRAPER_ENABLED=1`), mirroring the review-sweep pattern. Single-writer invariant: exactly one mcp-scraper process (the hub's) ever writes `mcp_tool_calls`, which is why `teamster-mcp-scraper.timer` is permanently masked on every `teamster clone` target — a clone ledgering its own local traffic would corrupt the hub's volume measurement. |
| `teamster-install` | Installer | Called by `lib/installrunner.sh`. Explicit `--basedir/--repo/--builddir` flags — no path inference. |
| `demogen` | Synthetic data generator | Creates correlated demo data across token_ledger/wms_intervals/usage_attribution/entity_tags/cost_rollup. `--clean` for teardown. |
| `backup` | Backup engine | Standalone binary for systemd timer. Takes timestamped snapshots of MySQL, OTel, and teamster config/state. No sudo. CLI also accessible via `teamster backup` and `teamster restore`. |
| `relay` | Event relay | Tails hub JSONL, POSTs each line to replica hookd `/event`. Built by installer when `--relay-mode=install`. See `docs/specs/replication.md`. |
| `teamster tags` | CLI tag management | Subcommands: `list`, `add-key`, `add-value`, `retire`, `unretire`, `retire-value`, `delete`, `delete-value`, `required`, `describe`. Built into `cmd/teamster/tags.go`. |
| `teamster setup tags` | TUI tag wizard | Bubbletea-based guided setup for tag keyspace. 8-screen wizard on first run, tree editor on subsequent runs. Built from `internal/tui/`. |
| `teamster search sessions <query>` | Find sessions by what they worked on | Session-centric: one row per session, matched via outcome/workunit title-description-focus, tag values, or focus intervals/session focus text (`--type`). Filters: `--user`, `--host`, `--status`, `--tag key=value`, `--since <dur>`, `--limit`; `--json` for scripting. Built from `cmd/teamster/search.go` over `wms.SearchSessions`. |
| `teamster clone <user>@<host>` | Stand up a disposable dev-peer instance | Runs from the source host (R9), pushes outward over SSH — never installs on, migrates, or mutates the source. Pipeline: resolve build → probe target → ship verified source (git archive + scp + content-manifest fingerprint gate) → translate topology (`internal/clonetopology`) → invoke `lib/installrunner.sh` → Stage A verify (`<binary> --version`, blocks the data leg on mismatch) → assert schema version → mask sweep/backup/review-sweep/mcp-scraper timers permanently, four units (R11) → transfer + restore data (`internal/clonedata`) → verify row counts via the `clone_verify_ro` read-only credential (I7) → `teamster start`. `--dry-run`/`--allow-dirty`/`--repo-dir`/`--github-repo`/`--source`/`--ref`/`--fresh-backup` flags. See `skel/doc/specs/architecture.md`'s "Clone" section for the isolation contract (I1–I7). Built from `cmd/teamster/clone.go`, `clone_install.go`, `clone_data.go`. |

### Systemd timers

| Unit | Schedule | Purpose |
|------|----------|---------|
| `teamster-rollup.timer` | Every 10 minutes | Runs `rollup --sweep` (full deterministic pipeline: entity hygiene + attribution recovery + aggregation) |
| `teamster-classify.timer` | Every 10 minutes | Runs `classify` to derive phase/work-type |
| `teamster-sweep.timer` | Every hour | Runs `claude --print /teamster:sweep` for LLM-assisted synthesis, gated on `--count-orphans` (skips when nothing to process) |
| `teamster-backup.timer` | Configurable (default 1h) | Runs backup to snapshot all stores |
| `teamster-codex-scraper.timer` | Every 10 minutes | Runs `codex-scraper` (oneshot) to tail Codex rollout JSONL and ledger Codex cost. Installed only when Codex is wired; a no-op on a host with no `codex` CLI (finds no rollout files, exits 0). |
| `teamster-codex-context-subscriber.service` | Long-running daemon (`Type=simple`, `Restart=always`) | Runs `codex-context-subscriber`; not a timer. Installed only when Codex is wired (`--codex-mode` not `none`) and hookd is in systemd mode; idles with backoff when no Codex app-server socket exists. |
| `teamster-mcp-scraper.timer` | Every 10 minutes (`OnBootSec=2min`, `OnUnitActiveSec=10min`) | Runs `mcp-scraper` (oneshot) to tail hookd's `events.jsonl` and ledger completed `mcp__*` tool calls into `claude_telemetry.mcp_tool_calls`. Config-gated (`MCPScraper.Enabled`). Permanently masked on `teamster clone` targets, same as `teamster-sweep.timer`/`teamster-backup.timer`/`teamster-wms-review-sweep.timer` — a clone must not ledger its own local traffic as if it were the hub's. |
| `teamster-wms-review-sweep.timer` | Nightly, 03:00 | Runs `teamster wms review-sweep` (oneshot): parks stale `review`-state WorkUnits and idle Outcomes to `on_hold`, then abandons only entities the sweep itself parked if still untouched past a second threshold. Name collides with `teamster-sweep.timer` above but the two are unrelated — this one is WMS lifecycle hygiene, not cost attribution. Config-gated (`ReviewSweep.Enabled`, `teamster.yaml`) at BOTH install time and run time: the `.service`/`.timer` files are always staged under `$BASEDIR/etc/` at install/upgrade, but `lib/installrunner.sh` only copies them into systemd's unit directory and enables the timer when `Enabled` was already `true` in `teamster.yaml` at that install — a fresh install (`Enabled: false`, the default) registers nothing with systemd at all, unlike `teamster-sweep`/`teamster-backup`, which install their units unconditionally and only gate whether they run. Flipping `Enabled: true` afterward needs an installer re-run (or a manual `install`/`daemon-reload`/`enable --now` of the two already-staged files) to register the unit; only the later `Confirm: true` flip is a pure config edit with no reinstall. Masked permanently on `teamster clone` targets, same as `teamster-sweep.timer`/`teamster-backup.timer`/`teamster-mcp-scraper.timer`. |

## Key conventions

- **Display strings use `__param__` markers** for dynamic values. The source
  decides what's a parameter; the renderer styles it. Never pattern-match
  verb prefixes at display time. (`__file__`, `__pattern__`, `__id__`.)
- **Entity naming**: `@agent`, `#team`, `<model>` — colorized in the stream.
- **Tag taxonomy** (see `skel/doc/specs/semantic-conventions.md` §3 for the
  full table): GOAL/THNK/DONE/RCAP come from MCP activity tools and Stop events; READ/EDIT/GREP/ACT/
  EXEC/TEAM/COMM/TASK/WEB/ASK/PLAN come from built-in Claude Code and Codex tool
  names (`TOOL_TAGS` map and `GetToolTarget` in `internal/hook`, including
  PowerShell, Skill, TaskStop, SubagentHandback and Codex apply_patch,
  view_image, update_plan, write_stdin, request_user_input_async,
  send_message_to_user_async, clockcurr_time, webrun and the
  `collaboration*` agent tools); TOOL is the fallback. `mcp__*` tool
  tags (TASK, CHRM, ` GIT`, GDRV, TEAM, and any suppressed tools) are no
  longer hardcoded — see the next bullet.
- **`interceptors.yaml` is the source of truth for `mcp__*` tool → tag/
  display mapping.** `$BASEDIR/etc/interceptors.yaml` (embedded default +
  file overlay; loads at hookd startup) defines tag labels/colors and
  per-tool match rules, compiled by `internal/intercept/` into a `Registry`.
  `hook.EnrichRecord` checks the registry first for every `mcp__*` tool name;
  the remaining hardcoded `mcp__activity__`/`mcp__wms__`/generic-MCP blocks
  in `enrich.go` only run when the registry has no match. The Go hook client
  itself defers `_tool_tag`/`_tool_display` enrichment for non-built-in
  (`mcp__*`) tool names to hookd — it still writes the special fields
  (`_focus` from `setFocus`/`setOverallIntent`, `_thought`, `_done`, the
  session mode marker from `setMode`) client-side, since those feed the
  focus-nudge and solo/team gates independently of display. Validate an
  edited `interceptors.yaml` with `teamster check-config` before restarting
  hookd.
- **MCP no-op + hook extraction**: MCP tools are callable surface area for
  the model only. The hook client pulls the actual args out of PreToolUse.
  This is how we attribute MCP calls to teammates (MCP servers can't see
  `agent_type`, hooks can).
- **JSONL is the contract** between hook client and feed. Enriched fields
  (`_tool_tag`, `_tool_display`, `_focus`, `_bash_cmd`, `_agent_name`) must
  be kept in sync across both sides of any change.
- **WMS entity model**: Outcome → WorkUnit (two-level). Both share
  statuses: `pending`, `active`, `review`, `done`, `blocked`, `on_hold`,
  `abandoned`. `done` and `abandoned` are both terminal; `done → review` is
  the sole reopen edge. The engine does not auto-close an Outcome when its
  WorkUnits (or child Outcomes) finish — closing is a deliberate act (see
  `session-protocol.md` Step 9). WorkUnits also carry `brief` (the full
  dispatch assignment text — returned only by
  `wms_claimWorkUnit`/`wms_getWorkUnit`, never by list tools, to keep list
  responses lean) and `claimed_at` (timestamp of the first successful claim,
  nil until then).
- **dispatch-package**: `wms_claimWorkUnit` is the preferred focus-attribution
  path for WU-scoped work — it returns the brief and transitions pending→active
  (or adopts an unowned active WU / no-ops on an idempotent re-claim by the
  same owner) as an atomic status CAS, and requests a focus interval alongside
  it. The interval open itself is hookd's separate, asynchronous, best-effort
  follow-on — it can decline (e.g. an identity race between two claimants),
  in which case a follow-up nudge tells the agent to call `wms_setFocus`
  itself. Replaces the old voluntary `wms_setFocus` pattern for dispatched
  work; `setFocus` remains for the lead's own Outcome focus and non-WU-scoped
  work.
  `wms_deliverResult` stores an agent's output durably in `wms_deliverables`
  (append-only, redelivery allowed — consumers take the last row, last-wins)
  and transitions the WU active→review — the lead reads stored deliverables
  instead of trusting final-message compression.
- **Tag keyspace** uses `product` and 9 work-scope slug keys (`feature`, `bug`, `refactor`, `polish`, `infra`, `docs`, `research`, `test`, `admin`) as core context keys. Slug keys are facets of `work-type` and share the `work-scope` exclusion group.
  Integration key namespaces (`github.*`, `jira.*`, etc.) are seeded at setup time via
  `teamster setup tags`. Phase/resolution/lifecycle keys have single cardinality.
- **Activity tag persists through the full read path**: `last_activity_tag`
  (the READ/EDIT/GOAL/... tag coloring an agent's activity text) flows
  `agent_health_gauge.last_activity_tool` (column name predates its current
  meaning) → health API's `last_activity_tag` JSON field → ctop's
  `resolvedActivity`. Any consumer that renders activity text must carry the
  tag alongside it — text without its tag renders dim/uncolored instead of in
  its canonical tag color.
- **Focus nudge**: hookd checks for any focus interval (open or closed) on
  PreToolUse and injects `additionalContext` if missing. Max 1 nudge per
  (session, agent) per turn. Cache-backed (`src/internal/server/nudge.go`).
- **Store construction**: every composition root builds its `store.Store` via
  `store.Open(ctx, dsn)` (`internal/store/factory.go`), never by naming a
  backend package directly. Backends self-register under a DSN scheme
  (`mysql`/`mariadb`, `sqlite`) from a blank import's `init()` — a composition
  root pulls in only the backend(s) it needs (e.g.
  `_ "github.com/bmjdotnet/teamster/internal/store/mysql"`). There is no
  `.DB()` escape hatch; callers consume `store.Store`'s role-based
  sub-interfaces (`SessionStore`, `IntervalStore`, `AllocationStore`, ...)
  rather than a concrete backend type.
- **Store error handling**: backends map driver errors onto three sentinels —
  `store.ErrNotFound`, `store.ErrConflict`, `store.ErrPrecondition`
  (`internal/store/errors.go`). Check with `errors.Is`, never a driver-specific
  error string or code. `ClaimWorkUnit`'s claim-state matrix adds two more
  specific sentinels, `store.ErrAlreadyClaimed` (WU active, owned by someone
  else — carries `.Owner` via `errors.As(&store.AlreadyClaimedError{})`) and
  `store.ErrNotClaimable` (WU in a terminal status — carries `.Status` via
  `errors.As(&store.NotClaimableError{})`); both also satisfy
  `errors.Is(err, store.ErrPrecondition)` so callers that only know the
  coarser sentinel keep working unchanged.
- **Admin-plane store capabilities** (`RawExecutor`, `BackupEngine`,
  `DemoSeeder`, `CredentialProber`) are optional and reached by type-asserting
  a `store.Store` — they are not part of the core `Store` interface, since a
  backend may legitimately lack them (e.g. `teamster sql` fails cleanly on a
  backend with no `RawExecutor`, rather than a compile break).
- **The protocol lives in the plugin**, not in code. The Eight Rules and
  Field Guide at `skel/lib/plugin/skills/bootstrap/references/` are the canonical
  source. `/teamster:start` is the front door; `/teamster:bootstrap` boots
  a team; `/teamster:solo` starts subagent mode.

## Pitfalls (collected from prior incidents)

- MCP config lives in `~/.claude.json` (`claude mcp add-json --scope user`),
  **not** `~/.claude/mcp.json` — that path is not read by Claude Code.
- On the **hub/Linux**, Agent-Teams teammate events mostly appear as regular
  tool calls within the lead's session_id, and identity comes from the
  `agent_type` field on hook payloads. But `SubagentStart` **does** fire for
  a teammate — on every turn-resume (mailbox wakeup), not just true Agent-tool
  spawns — carrying the SAME `agent_type` as the teammate's very first event.
  `agent_type` alone can't tell "new entity" from "known entity resuming," so
  hookd's `SubagentStart` handler checks the **persistent roster store**
  first (`ResolveRosterID`) before registering — the in-memory session
  tracker isn't a safe-enough guard either, since its own eviction sweep can
  make a long-idle teammate's resume falsely look brand new
  (`internal/server/server.go`'s `dispatchObservability`,
  `subagent_start_dedup_test.go`). Two more hook events exist purely for
  Agent-Teams awareness and carry `teammate_name` instead of `agent_type`:
  `TeammateIdle` (only push signal for a teammate's idle transition — without
  it turn state only flips on `Stop`) and `TaskCompleted` (per finished
  in-progress task at turn end, log-only).
- **Pane-backend teammates differ — separate top-level sessions, and `agent_type` is never the name.**
  The shape depends on Claude Code's `teammateMode` setting, not on the OS:
  with `teammateMode` set to `tmux` or `iterm2` (or `auto` while running inside
  tmux/iTerm2), on **any OS**, each Agent-Teams teammate runs as its own
  top-level Claude Code session (distinct `session_id`, its own
  `~/.claude/projects/<proj>/<session>.jsonl` transcript, NOT under
  `subagents/`). `auto` outside tmux/iTerm2 is in-process, which looks like
  the hub/Linux case above. The payload's `agent_type` varies by Claude Code
  version: the earlier macOS captures had **none**, while Claude Code 2.1.319
  in tmux mode on Linux sends the spawn's **`subagent_type`** (e.g.
  `general-purpose`). Neither is the teammate's name; storing it as one is
  the `@general-purpose` failure. The name comes from the teammate process's
  own argv (`--agent-name`, `--parent-session-id`): the Go client walks the
  process ancestry for it (`src/internal/hook/parentargs.go`) and marks the
  result `_agent_name_src=argv` so hookd never renames it. `teamster.py` ports
  the same bounded walk and agent_id guard (Linux `/proc`, macOS `ps`) and sets
  the same marker; `src/internal/hook/testdata/parentargs_parity.json` pins the
  two clients together. Separately, `teamster.py` derives `agent_type` from the
  transcript's top-level `agentName` only when the payload has none;
  `token-scraper.py` uses `agentName` so cost attributes to `@<name>` instead
  of the lead. `TEAMSTER_DEBUG_RAW=1` dumps raw payloads from `teamster.py`
  only; the Go client has no equivalent.
- **Identity flows through `resolveIdentity`, not per-consumer derivation.**
  New-agent registration classifies the backend once — via `resolveIdentity`
  in `dispatchObservability` (PreToolUse/UserPromptSubmit) and via inline
  classification in `registerNewSubagentInstance` (SubagentStart) — and stores
  it as `backend` (in-process, pane, subagent, lead) on the roster
  (src/internal/server/identity.go). Consumers read the stored backend; no
  package outside the resolver may read `agent_type`, a sidecar, argv or
  transcript `agentName` to decide identity.
- **Every surface that renders agent identity must resolve it the same way,
  and any test asserting two surfaces agree must be able to observe them
  disagreeing.** Resolve through `internal/lineage`.`Root` over the complete,
  unfiltered snapshot — never a filtered or partial view. For the test, the
  two moves that matter are: give the surfaces **different inputs** (a
  distinct session id per agent, so a fixture where everything shares one id
  cannot mask the bug), and add a **non-degeneracy assertion** that fails
  loudly when the two expected colours coincide (`identity_salt_test.go`).
  Without both, a passing test proves nothing.
  The evidence: for months ctop's tree walked `parent_ref` to a lineage root
  while the activity pane used each event's own raw session — correct
  grouping, wrong ids and wrong `@nickname` colours, on exactly the
  pane-backend separate-session teammates the bullet above describes. It survived review
  because the old colour test only covered the all-one-session case, so the
  two paths were structurally incapable of disagreeing in test. Note `feed`
  has no roster snapshot and therefore no second oracle at all — it depends
  entirely on hookd's stamped `session_root`/`team` — and a third surface
  (the web dashboard) would need the same treatment, not an exemption.
- **Two team-name namespaces; never adopt the harness's as a real name.**
  `sessions.team_name` (written by `registerPeer`) is the name Teamster shows
  as `#team`. Claude Code's launch-arg team (`--team-name`) is the harness's own
  implicit name (`session-<8hex>`, e.g. `~/.claude/teams/session-8aec830c/` for
  a team Teamster calls `doppelganger`) and the two never meet. Using the
  launch-arg value as a fallback team name produced meaningless
  `#session-<prefix>` labels (#43). With no registered name, `?` (ctop header)
  or the root prefix8 (activity column) is the correct, honest rendering, for
  solo and team sessions alike; nothing backfills it.
- The hub hook URL defaults to the hub **hostname** (`os.Hostname()`), not
  `localhost`. A `localhost` value breaks remote installs (`install.sh` probe
  warns); reinstall heals stale `localhost` but preserves a real hostname/FQDN
  or `--hookd-endpoint`. hookd binds all interfaces, so a hostname URL is
  correct for both hub-local and remote clients.
- hookd returns activity + team-dispatch `additionalContext` on UserPromptSubmit
  for remote Python clients; the hub Go client generates its own and ignores the
  field (no double-inject). hookd can't see a remote session's solo/team marker
  (client-local state), so it always sends **team** context to remotes.
- Claude Code fires both PreToolUse and PostToolUse for every tool, lead and
  teammate alike, and the Go client sends every event to hookd. It enriches
  PostToolUse for feed display only for the lead and never for Bash or PowerShell
  (`shouldEmit` in `internal/hook/hook.go`), and dedups display lines in
  `<DataDir>/dedup/<session12>.tool`. hookd's Agent-tool name FIFO
  (`resolveSubagentName`) depends on the spawner's `Agent` PreToolUse.
- `UpsertSession` (mysql `store.go`, sqlite `session.go`) COALESCE-protects nine
  columns from a blank-upsert wipe — `team_name`, `project_id`, `goal_id`,
  `task_id`, `workitem_id`, `focus`, `cwd`, `originator`, `cli_version`
  (`COALESCE(NULLIF(new,''), old)`): a re-post (e.g. the Codex subscriber's 60s
  heartbeat, or a hook-path refresh that builds a Session without the Codex
  metadata `POST /session` wrote) that omits them keeps the stored value. The same
  guard already covered `model`. A deliberate clear of one of those columns
  therefore cannot go through `UpsertSession`.
  `runtime` is sticky for `codex` in both `UpsertSession` and `UpsertRosterEntry`
  (`IF(runtime='codex', runtime, VALUES(runtime))`, sqlite `CASE`): a session never
  legitimately goes codex -> claude_code, and Codex remotes on a published release
  (v0.2.4-v0.3.1) send hook events without the `_runtime` marker, which default to
  claude_code. A deliberate demotion cannot go through these upserts.
- Team names are reused across sessions by design. ctop disambiguates by
  lineage (`groupBySession`, `#team·<prefix8>`), but the health API team
  endpoints (`GET /health/api/team/{team_name}`, `health_getTeamSummary`) still
  merge across sessions.
- The hook client must **never** block or crash. Exit 0 always, 2s HTTP
  timeout, swallow all errors. If it hangs, Claude Code hangs.
- Claude Code's `/goal` is a condition-based pass/fail gate. It is **not**
  the same as our `[GOAL]` tag, which is a free-text focus declaration
  from `setOverallIntent`. Different concepts despite the name collision.
- Installer must merge non-destructively. Never overwrite working settings.
  Dedupe by semantic identity, not exact string match. Back up before write.
- After changing `feed`, the user must restart it — it's a long-running
  process. Hook client changes take effect on next tool call (forked).
  `hookd` changes need a systemd restart.
- **`TEAMSTER_TEST_ALLOW_SKIP=1` makes the MySQL half of the suite vacuous.**
  Without `TEAMSTER_TEST_MYSQL_DSN`, `testguard.RequireDSN` fails every
  MySQL-backed test; `TEAMSTER_TEST_ALLOW_SKIP=1` turns those failures into
  skips, and `go test ./...` then reports green with the mysql half never
  having run (`internal/store` finishes in seconds instead of ~10 minutes) —
  the `sqlite` backend entry still runs and can mask a mysql-only regression.
  Never accept an ALLOW_SKIP run as evidence. Always export
  `TEAMSTER_TEST_MYSQL_DSN` (server-level connection, no database name — a
  pre-existing base database hides bugs) before trusting a "tests pass"
  result that touches `internal/store`. Dedicated test MySQL instance:
  `127.0.0.1:13306` (root/test).
- **The test MySQL instance is tuned for speed, not durability — it is
  disposable by design.** `scripts/test-with-mysql.sh` (both its ephemeral
  and `--persistent` modes) runs it with fsync/binlog/doublewrite disabled
  and the datadir on tmpfs, because every test creates a schema and runs the
  full migration chain, so DDL/fsync cost otherwise dominates wall-clock
  time. This means the container's data does not survive a restart and a
  crash mid-write can leave it corrupt — both are fine, since the fix is
  always `docker rm -f teamster-test-mysql && scripts/test-with-mysql.sh
  --persistent`, never manual repair. Never point `TEAMSTER_TEST_MYSQL_DSN`
  at a database whose data needs to survive.
- **`internal/hook`'s package `TestMain` isolates `$HOME` — do not remove it as
  redundant.** `ProcessEvent` writes `$HOME/.claude/current-session-id`
  unconditionally, and several tests in the package reach it, so without the
  scratch `$HOME` a plain `go test ./internal/hook/` overwrites the developer's
  live session id with a fixture value. That file is the fallback identity the
  wms, roster and health MCPs and the WMS hook observer read when a caller
  sends none, so the damage surfaces later as misattributed calls, not as a
  test failure. The same `$HOME` also fed tests whose events carry no
  `TranscriptPath` the developer's own configured model from
  `~/.claude/settings.json`, so a package fixture varied by machine without
  anything failing.
- **Worktrees need `GOFLAGS=-buildvcs=false`.** A `tm wt` worktree's `.git` is
  a pointer file, not a real repository, so Go's default `-buildvcs=true`
  fails trying to stamp VCS info. Required for any ad-hoc `go build`/`go
  vet`/`go test` run outside `lib/installrunner.sh` (which already sets it).
- `ts` in JSONL is an RFC3339 string, not an epoch float. Float64 mis-decode
  silently zeroes all classifier signals.
- Migration races: 5 callers can race `migrate()` on a fresh DB. The fix uses
  an advisory lock over the whole migration loop + `information_schema` column
  guards. Must work on both MySQL 8.0 and MariaDB 11.8.
- The hub's Grafana is `mode=external` (shared with other apps). Teamster is a
  tenant. The installer must never auto-restart a shared `grafana-server`.
- **`crontab` is not scoped by `$HOME` overrides.** Testing `remote-setup.sh`'s
  (or client-mode install's) cron-wiring step (`token-scraper`/`codex-scraper`
  registration via `crontab -l | ... | crontab -`) with a redirected `$HOME`
  for isolation does **not** prevent it from writing to the real, current
  OS user's crontab — `crontab` reads/writes the user's job table, not a path
  under `$HOME`. Any manual test of this step on a real host installs a REAL
  cron entry for that user. Container or VM isolation is mandatory for this
  test, not merely convenient.
- **`teamster stop` issues `systemctl stop` before any PID/port fallback.**
  `supervisorStop` used to fall through straight to `killByPort` whenever no
  PID file existed — the normal state under systemd — SIGKILLing the process
  behind systemd's back and racing `Restart=on-failure`. It now issues
  `sudo systemctl stop` for every supervisor-managed unit first (best-effort:
  errors are discarded, not fatal) before the PID/port fallback ever runs.
  `componentSupervisorManaged`/`hookdSupervisorManaged` are the single
  eligibility predicates called from both the start and stop paths — don't
  reimplement the "is this unit systemd-managed" check inline.
- A claimed WorkUnit's `agent_id`/`claimed_by` reads empty on today's stdio
  path regardless of who claimed it — `p.Meta.AgentType` is empty for a lead
  by design, but it is also empty for every teammate, because the wms-mcp
  stdio client sends no agent identity at all. hookd's identity recovery
  (the PreToolUse stash peek) fixes the *focus-interval* open, not this
  column — it deliberately never writes `WorkUnit.agent_id`, since a late
  async write would race the CAS that decides adoptability. So an empty
  `agent_id` on an active WU is not a data bug, but it is also not evidence
  the lead owns it — ownership on this row stays vacuous for every claimant
  until identity reaches the MCP process, which it does not yet.

## Documentation — what to trust

| File | Status | Use for |
|------|--------|---------|
| `README.md` | **Current** — user-facing quick start | What Teamster is, install, first team, dashboard, subagent-mode opt-in |
| `docs/specs/REMOTE-INSTALL.md` | **Current** | Hub/remote install model, incl. Codex support on remotes (direct-HTTP MCP transport, what's staged, OTEL scoping) |
| `docs/specs/replication.md` | **Current** | Hub→replica replication topology (relay + repl-push) |
| `docs/specs/CODEX-INSTALL.md` | **Current** | Codex CLI support: `--codex-mode` flag, MCP server wiring + default-approve audit-trail risk, OTEL, skills delivery, hooks channel + trust provisioning, codex-scraper (cost/ledger tailer + subagent→parent attribution, now HTTP-only via hookd `/session`), codex-context-subscriber (Codex context gauge via the app-server socket → hookd `/context`), `runtime` enum, deferred-MCP-tool-loading known limitation (newer Codex builds), remote Codex support (Python port, direct-HTTP MCP transport), uninstall (hub + remote) |
| `docs/pricing-runbook.md` | **Current** | Rate-card operations: `teamster pricing list/add/close`, close-and-insert rate changes, `rollup --reprice` drift validation and apply, `--reprice-backfill` rate_id stamping, `--reprice-repoint`/`--reprice-revert` correction of booked history |
| `docs/wizard.md` | **Current** | Guided interactive installer (`install.sh`) + tag setup TUI + per-project subagent-mode opt-in |
| `docs/session-explorer-guide.md` | **Current** | 9-point primer for driving programs via tmux |
| `skel/doc/specs/architecture.md` | **Current** — full system | Hub/remote topology, all components, data flows (incl. Codex runtime), env vars, operating modes, cost attribution, focus nudge, `teamster clone` pipeline + isolation contract |
| `skel/doc/specs/wms-dashboard-spec.md` | Forward-looking + implemented | What `/wms` should become (phases 2/3 not built) + implemented pages (cost-flow, tags, Grafana dashboards) |
| `skel/doc/specs/semantic-conventions.md` | **Current** | JSONL field conventions, tag taxonomy, WMS entity types, state machine, session mode / `setMode` signal, cost attribution methods, close-out warnings, two-focus distinction, Codex runtime conventions (`runtime` enum, session identity, subagent thread model) |
| `skel/lib/plugin/skills/bootstrap/references/dispatch-pack/eight-rules.md` | **Canonical protocol** | The Eight Rules |
| `skel/lib/plugin/skills/bootstrap/references/dispatch-pack/field-guide.md` | **Canonical lessons** | Practical operating and development lessons |
| `skel/lib/plugin/skills/bootstrap/references/dispatch-pack/muster-guide.md` | **Current** | Muster roster + health awareness for team leads |
| `skel/lib/plugin/skills/bootstrap/references/dispatch-pack/decomposition-guidance.md` | **Current** | How to split work by file independence, not domain grouping — added per field evidence of a lead colliding two agents on a shared file |
| `skel/lib/plugin/skills/bootstrap/references/implementation-pack/teammate-guide.md` | **Current** | Distilled teammate-facing protocol (Eight Rules subsets IV/VI/VIII, claim-first, execution-loop phase guidance, direct peer comms) — loads into teammate briefs, not the lead's own context |
| `skel/lib/plugin/skills/shared/session-protocol.md` | **Current** | Canonical intake mechanics (interview flow, mode selection, outcome creation, tag application), shared by `start`/`bootstrap`/`solo` instead of triplicated |
| `skel/lib/plugin/skills/seasoning/SKILL.md` | **Current** | Iterative spec refinement skill |
| `skel/lib/plugin/skills/solo/SKILL.md` | **Current** | Single-agent (subagent) mode — interview-driven selection; authoritative for the shipped solo mode |
| `skel/lib/plugin/skills/sweep/SKILL.md` | **Current** | Attribution sweep for `claude --print` |
| `skel/lib/plugin/skills/tags/SKILL.md` | **Current** | Tag steward — vocabulary refinement, merge/split, rollback |
| `skel/lib/plugin/README.md` | **Current** | Plugin overview, skills table, install instructions |

When updating any of the above, also update its row here if its status
changes.

## Working in this repo

- Edit `src/` for Go code; `skel/` for things that end up in `BASEDIR`;
  `install.sh` for the interactive installer; `lib/installrunner.sh` for
  build/install backend plumbing.
- Anything in `skel/` is shipped — treat it like production data, not
  scratch space.
- Follow the Agent Operating Protocol in `~/.claude/CLAUDE.md` (Eight Rules,
  activity reporting, agent teams). It's loaded into every session here.
- When testing installer or hook client changes, use a disposable test VM —
  never the live instance you're sitting inside.
