# Interactive Setup Guides

Teamster ships two interactive guided interfaces: `install.sh` for installation,
and `teamster setup tags` for tag vocabulary configuration.

---

# install.sh — Interactive Installer

`install.sh` is the main entry point for installing Teamster. It probes the
host for prior installs, port conflicts, and stale config, walks through all
install choices interactively, then calls the build backend
(`lib/installrunner.sh`) to compile and install.

**Linux only.** `install.sh` (and `lib/installrunner.sh`) hard-fail on macOS:
the hub requires apt-based Linux. macOS is supported as a **remote only** — do
not run this installer on the Mac. To enroll a Mac, run
`teamster install-remote <user>@<mac>` from your Linux hub over SSH. See
[specs/REMOTE-INSTALL.md](specs/REMOTE-INSTALL.md).

## Guided mode vs flags

- Run `./install.sh` with no flags for a guided first install or when you
  want guidance on service mode decisions.
- Invoke the build/install backend directly (e.g.
  `lib/installrunner.sh --basedir=PATH --wire`) when you know exactly what you
  want, are re-running an existing install, or are scripting from CI.
  `install.sh` itself accepts only `--debug-log`/`--help`; every install
  choice is a flag on `lib/installrunner.sh`.

## Pre-install probes

Before asking any questions the wizard runs read-only probes:

- **settings.json** — reads existing `TEAMSTER_STORE_DSN`, `TEAMSTER_HOOK_SERVER_URL`,
  `OTEL_EXPORTER_OTLP_ENDPOINT`, and port env vars from `~/.claude/settings.json`.
- **teamster.yaml** — reads `~/teamster/etc/teamster.yaml` (if present) to seed
  service mode and endpoint defaults from the prior install. On upgrade re-runs this
  prevents the wizard from losing config that was not written to settings.json
  (e.g. external-mode service ports). The hostname in the yaml's `health:` URLs is
  authoritative for endpoint defaults: it overrides the `localhost` URLs the
  systemd/TCP probes produce, so an external service that happens to run on this
  same host keeps its configured hostname across upgrades instead of being
  re-offered as `localhost`.
- **Port scan** — checks which Teamster ports are bound (`ss`).
- **TCP probes** — detects Prometheus (`:9090`), Grafana (`:3000`), and otelcol
  (`:4317`/`:4318`) by attempting a TCP connection.
- **systemd** — checks `systemctl is-active` for `prometheus`, `grafana-server`,
  `mysql`/`mysqld`/`mariadb`, and existing `teamster-*` units.

## What install.sh asks

The installer runs in two phases: pre-install probes (no user input), then an
interview:

**Q1 — Install mode**
- Hub: this host runs `hookd` locally (default)
- Client: this host points at an existing hub elsewhere (supply `host:port`)

**Q2 — Base directory** (`~/teamster` default)

**Q3 — hookd supervision mode** (hub only)
- `systemd` (default for hub installs)
- `supervisor` (for containers / hosts without systemd)

**Q4–Q6 — Per-service decisions** for `otelcol`, `prometheus`, `grafana`:
- If a server is already detected (from yaml, settings.json, systemd, or TCP probe):
  managed / install / external / none
- If not detected: install / external / managed / none

**Q7 — Store backend**: MySQL is the only supported backend. The wizard probes for a
running MySQL/MariaDB instance and, if found, offers managed (default) or fresh
install. If not found, offers install / external / managed. Prompts for the DSN
(`mysql://user:pass@host:port/db`).

**Q8 — Environment label** (`production` default)

**Q9 — Plane integration** (opt-in; prompts for URL + API key)

**Q10 — Prometheus retention** (only asked if prometheus is `install`; `365d` default)

**Q11–Q13 — Build from source?** (only for `install`-mode otelcol / prometheus / grafana; default N)

**Q14 — Auto-start?** Run `teamster start` after install (default Y,
only asked when at least one component is bundled)

**Replication relay** (hub installs only, opt-in, default N) — the wizard asks
whether to set up event relay to a read-only replica host. If yes, it collects
the replica hookd URL (`--relay-target`, e.g. `http://replica:9125/event`) and
the SCP destination for repl-push (`--repl-push-remote`, e.g. `user@replica`),
and emits `--relay-mode=install`. See
[specs/replication.md](specs/replication.md).

**Replica mode** (opt-in, default N) — the wizard asks whether this host is a
read-only replica that receives data from a hub. If yes, it emits
`--hookd-read-only`, which makes hookd reject MCP/telemetry/drain endpoints
while still serving reads and `/event`. See
[specs/replication.md](specs/replication.md).

## What flags it passes to lib/installrunner.sh

The installer passes flags to `lib/installrunner.sh` derived from your
answers:

| Answer | Flag emitted |
|--------|-------------|
| Hub mode | `--hookd-mode=systemd` (or `supervisor`) |
| Base dir | `--basedir=PATH` |
| MySQL DSN | `--store-dsn=mysql://user:pass@host:port/db` |
| Store mode | `--store-mode=install\|managed\|external` |
| otelcol mode | `--otelcol-mode=install\|external\|managed\|none` |
| otelcol URL | `--otelcol-endpoint=URL` |
| Prometheus mode | `--prometheus-mode=install\|external\|managed\|none` |
| Prometheus URL | `--prometheus-endpoint=URL` |
| Grafana mode | `--grafana-mode=install\|external\|managed\|none` |
| Grafana URL | `--grafana-endpoint=URL` |
| Client mode hub URL | `--hookd-mode=external --hookd-endpoint=URL` |
| Env label | `--env=LABEL` |
| Prometheus retention | `--prometheus-retention=365d` |
| Prometheus retention size cap (optional, scripted install only) | `--prometheus-retention-size=SIZE` |
| Plane URL | `--plane-url=URL` |
| Plane API key | `--plane-api-key=KEY` |
| Relay (replica opt-in) | `--relay-mode=install` |
| Relay target URL | `--relay-target=URL` |
| Repl-push destination | `--repl-push-remote=user@host` |
| Replica mode (read-only hookd) | `--hookd-read-only` |
| Wire (always for real installs) | `--wire` |

## Codex CLI wiring (automatic, not part of the interview)

If the `codex` CLI is on `PATH`, `lib/installrunner.sh` also wires OpenAI Codex
into Teamster — writing the `activity` and `wms` MCP servers, the Teamster
skills, hook registrations, and (when installing the OTEL collector) an OTEL
exporter into Codex's own `~/.codex/config.toml` and `AGENTS.md`. This is
**auto-detected**: a host with no `codex` binary installs exactly as before, and
the wiring is skipped informationally, not as an error.

The guided `install.sh` interview does **not** ask about Codex, and `install.sh`
accepts no Codex flag (only `--debug-log`/`--help`). The override is a
`lib/installrunner.sh` flag, for direct/scripted backend installs:

| Flag | Behavior |
|------|----------|
| (unset, default) | Auto-detect: wire Codex if `codex` is on `PATH`, else skip silently |
| `--codex-mode=install` | Force-wire; the install aborts if `codex` is not on `PATH` |
| `--codex-mode=none` | Skip Codex wiring even if `codex` is present |

See [specs/CODEX-INSTALL.md](specs/CODEX-INSTALL.md) for exactly what gets
written (MCP servers, skills, hooks, OTEL, the `AGENTS.md` merge) and the manual
uninstall recipe.

## Post-install tag vocabulary setup (fresh installs only)

`lib/installrunner.sh` auto-launches the `teamster setup tags` interview
after a fresh install (when stdin is a terminal) so a new hub starts with a
configured tag keyspace. **Upgrades skip this** — an existing install already
has a configured keyspace, and re-running the wizard mid-upgrade is
disruptive. The wizard can still be run manually any time:
`teamster setup tags` (editor) or `teamster setup tags --interview`.

## Post-install: customizing the activity feed

The installer writes `etc/interceptors.yaml` alongside `teamster.yaml`. This
config controls how MCP tool calls appear in the activity feed — which tools
show up, what tag they get (e.g. `[READ]`, `[ GIT]`, `[CHRM]`), and the
display text. It's yours to edit after install. Validate an edit with
`teamster check-config`, then restart `hookd` to apply it.

## Key invariant

The interview phase of `install.sh` mutates NOTHING on the host. All changes
— `settings.json`, systemd units, binaries — go through `lib/installrunner.sh`.
The interview only inspects and guides; `--wire` is passed to
`lib/installrunner.sh` based on your choices, not applied by the interview
itself.

## Debug logging

```bash
./install.sh --debug-log=/tmp/install.log
```

Writes structured trace to the log file. `lib/installrunner.sh` gets a
sibling log automatically when `--debug-log` is set.

---

# teamster setup tags — Tag Vocabulary Setup

`teamster setup tags` is a bubbletea TUI for configuring the tag vocabulary
that drives Teamster's cost attribution, dashboards, and drill-down analysis.

## Two modes

On **first run** (no product values exist in the vocabulary), it launches
the guided interview wizard. On **subsequent runs**, it opens the tree-based
tag editor.

To re-run the interview after initial setup:

```bash
teamster setup tags --interview
```

## Interview wizard (8 screens)

The wizard walks through tag vocabulary setup in eight steps:

| Screen | Title | What it does |
|--------|-------|-------------|
| 1 | Welcome | Explains what tags are and why they matter |
| 2 | Select Integrations | Checkbox selection of external systems (GitHub, GitLab, Jira, Local Git, Redmine, OpenProject, Plane, Taiga) — seeds their tag keys |
| 3 | Universal Context Keys | Education screen showing the default context keys that will be seeded |
| 4 | Add Your Products | Text input for product slugs (the primary aggregation axis) |
| 5 | Universal Key Review | Browse seeded keys, toggle inclusion, view descriptions |
| 6 | Integration Keys Review | Review the keys seeded by your integration selections |
| 7 | Lifecycle Tags | Read-only orientation on engine-managed tags (work-type, phase, status) |
| 8 | Summary + Apply | Review all choices and commit to the database |

Navigate with arrow keys, Enter to proceed, Esc to go back.

### Default context keys

These are always seeded regardless of integration choices:

| Key | Description |
|-----|------------|
| `product` | The ongoing product or area of work. Primary aggregation axis. |
| `feature` | The specific feature being built. |
| `bug` | The specific bug being fixed. |
| `component` | Subsystem within a product (e.g. networking, harness, ui). |
| `priority` | Urgency: p0=critical, p1=high, p2=normal, p3=low. |
| `product-version` | Version or milestone being targeted. |

### Integration keys

Selecting an integration seeds its namespace of keys. For example, selecting
GitHub seeds: `github.owner`, `github.repo`, `github.pr`, `github.issue`,
`github.milestone`.

## Tag editor

After initial setup, `teamster setup tags` opens the full-screen editor:

- **Tree pane (left)** — groups (Context, integration namespaces, Lifecycle)
  containing keys, which contain values. Navigate with arrow keys; `→`/`←`
  expand and collapse, `/` filters, `r` hides or shows retired values (shown by
  default; retired keys are always shown, dimmed with `[retired]`).
- **Detail pane (right)** — metadata for the highlighted node. `tab` focuses
  it so it can scroll.
- **Form modal** — `enter` or `e` opens an edit form for the highlighted key
  or value; `a` adds a value, `A` adds a key, `t` toggles the required flag (clearing it is refused on the engine-managed keys).
  In a form, `ctrl+s` saves and `esc` discards. Press `?` for the full key
  list. Description fields are multi-line, and a help panel in the form
  explains the focused field.
- **`d` on a key is usage-driven.** A key with no current bindings gets a
  delete confirmation and is permanently removed (including its values). A key
  with bindings gets a retire confirmation naming the binding count; the
  bindings, rollups and cost history are kept. A retired key is restored
  immediately, with no confirmation, except when it is still marked seed and
  has retired values (a key the shipped vocabulary yaml declares, once an
  install-time reconcile has re-declared it, stays in this state, so expect the
  confirm every time for such keys; also a key whose values were all retired
  individually): then a confirm says how
  many retired values the restore will clear. This is a heuristic, because key
  and value retirement share one column; a user-added key whose values were all
  retired individually restores without the confirm. "No current bindings" is not "never
  used" — bindings are deleted when an entity is untagged, so a key that was
  once used and later untagged is deletable. The editor refuses `d` on any key whose
  category is lifecycle (the CLI's `retire` and `delete` refuse only the four
  engine-managed keys by name), and a required key is refused until required is cleared with
  `t` (or `teamster tags required <key> off`). On a value, `d` retires or restores that value, and refuses
  with a status line when the value's key is retired; restore the key first.
- **Retire is sticky.** Re-declaring a retired key (`wms_defineTag`, or the
  shipped vocabulary yaml at install-time reconcile) does not restore it: the
  key stays retired and shows dim `[retired]`. Restore it explicitly. Restoring
  a key also clears the retired flag on values that were retired individually
  beforehand, and marks every restored row as seed (`is_seed=1`), including
  values that were originally operator-added rather than seeded; the original
  flag is not recoverable. Both are accepted trade-offs of key and value state
  sharing one column, so check the values after a restore.
- **No promotion from `d`.** `d` no longer promotes a non-seed key into the
  seed vocabulary; use `teamster tags add-key` (or `wms_defineTag`).
- **Known limitation.** Tagging an entity with a retired key or value is not
  refused; the binding does not restore the key, but it is accepted.

A **key description** says what the dimension is for; a **value description**
says when to apply that value. They are stored separately. Lifecycle keys are
engine-managed: their vocabulary is locked, but descriptions are
editable, and on the four engine-managed keys (`phase`, `work-type`,
`resolution`, `lifecycle`) the required flag can be set but not cleared (the classifier's
done-gate depends on it).

## Related: teamster tags CLI

For scriptable (non-interactive) tag management, use `teamster tags`:

```bash
teamster tags list                           # list all keys (retired keys hidden; add --show-retired to find one to restore)
teamster tags list --key product             # list values for a key
teamster tags add-key mykey                  # add a new key
teamster tags add-key mykey --category context --cardinality single --description "..."
teamster tags add-value product:myproduct    # add a value
teamster tags add-value product:myproduct --description "..."
teamster tags retire mykey                   # retire a key: leaves search and required checks, bindings kept
teamster tags list --show-retired            # include retired keys and values
teamster tags unretire mykey                 # restore a retired key (also clears individually retired values)
teamster tags retire-value mykey:myvalue     # retire one value
teamster tags delete mykey                   # permanently delete a key; cascades to entity bindings
teamster tags delete-value mykey:myvalue     # permanently delete one value; cascades to bindings
teamster tags required mykey off            # set (on) or clear (off) the required flag; clearing is refused for the engine-managed keys
teamster tags describe mykey "new desc"      # update key description
```

---

# Single-agent (subagent) mode — interview-driven selection

Subagent mode is a **runtime, per-session choice**, not an install option.
There is no installer flag and no install prompt for it: the same install
serves both team mode and subagent mode, and the installer writes nothing for
it. Mode selection happens through an **interview** at the start of each
session.

## Starting a session: /teamster:start

Run `/teamster:start` at the beginning of any session (team *or* subagent):

```
/teamster:start
```

The skill gathers your objective and context, recommends team vs subagent with a
one-line rationale, and on your confirmation calls
`mcp__activity__setMode("solo"|"team")`. The Teamster hook intercepts that MCP
call and writes a **per-session mode marker** (keyed on the session id) that the
hook reads on every subsequent event. The mode is sticky for the whole session —
no restart needed after the interview.

If you already know the mode, skip the interview and invoke directly:

```
/teamster:start       # recommends team or subagent based on your objective
/teamster:solo        # subagent — WMS bookkeeping, no team
```

Both named skills also call `setMode` on entry, so the marker is always set
regardless of how you launch.

## How the session mode marker works

The marker is a small file written by the hook (not by the skill) under a path
keyed on the Claude Code session id. Because the hook writes it using the
authoritative session id from the event payload, there is no concurrency race —
each session's marker is isolated. The hook refreshes the marker's mtime on
every event so it stays fresh as long as the session is active; if a session
crashes or is abandoned, the marker ages out after 12 hours and the next session
starts fresh (defaulting to team mode).

The effective mode for each event is:

1. `"solo"` marker present and fresh → subagent mode
2. `"team"` marker present and fresh → team mode (beats the env default)
3. No marker → `TEAMSTER_SOLO` env var (if set)
4. Neither → team mode (the enforcing default)

## Optional pre-launch default

If a project is *always* solo you can commit a one-line env to its
`.claude/settings.json` as a pre-seed:

```json
{ "env": { "TEAMSTER_SOLO": "1" } }
```

This acts as the fallback when no marker is present (case 3 above). The
`/teamster:start` interview can override it: choosing "Team" writes a `team`
marker that beats the env for the current session. Without running any
`/teamster:*` skill, the env var alone determines the mode (as before).

`TEAMSTER_SOLO` rides the same settings-precedence path Teamster already uses
for `TEAMSTER_HOOK_SERVER_URL` and `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS`:
Claude Code merges the project `.claude/settings.json` `env` block over
user-global `~/.claude/settings.json` and injects the result into the hook
subprocess environment. The env value is resolved once at session launch
(fixed-at-launch) and cannot be changed mid-session — use the marker (via the
interview) for in-session control.

## Scope and defaults

- **Default (no marker + no env)** = team-first behavior, byte-identical to
  before. Sessions that never run any `/teamster:*` skill are untouched.
- **Per-session**, not host-global: the marker is keyed on session id; a team
  session in one project does not affect a subagent session in another.
- A session that never runs `/teamster:start` or `/teamster:solo` stays in the
  enforcing default — team mode is never silently relaxed.

## What changes in subagent mode

| Behavior | Team mode (default) | Subagent mode |
|----------|---------------------|---------------|
| Bare `Agent` call | hard-blocked | allowed (subagents are the mechanism) |
| Team-mode nudge | injected when no team | suppressed |
| "MUST use Agent Teams" dispatch prose | injected | suppressed |
| Activity reporting | on | on (identical) |
| WMS / cost attribution / dashboards | on | on (identical) |
| Review/quality gate | separate reviewer teammate | fresh review subagent and/or `/code-review` |

Observability is not a team feature — WMS, cost attribution, the activity
stream, and the dashboards work the same in both modes.
