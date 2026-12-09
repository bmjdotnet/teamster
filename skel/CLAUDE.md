# Teamster

This is your Teamster install directory. Teamster provides observability,
workflow enforcement, and work management for Claude Code Agent Teams.

## Getting started

1. **Start a session:** Run `/teamster:start` in Claude Code. It interviews
   you on the session's focus, recommends team vs solo mode, sets up WMS
   tracking, and ensures your token spend is attributed.

2. **Configure tags:** Run `teamster setup tags` to set up your tag vocabulary
   via the TUI wizard (guided on first run, editor on subsequent runs).

3. **Open the dashboard:** The web dashboard runs at the hookd URL shown by
   `teamster status` (default port 9125). Grafana dashboards are provisioned
   alongside it.

4. **Watch the activity stream:** Run `feed` in a terminal to see real-time
   agent activity.

## Key commands

| Command | What it does |
|---------|-------------|
| `teamster status` | Show service health, ports, and store connectivity |
| `teamster check-config` | Validate `etc/interceptors.yaml` without restarting hookd |
| `teamster tags list` | Show the tag vocabulary |
| `teamster sql` | Credential-safe database queries |
| `teamster pricing` | Model rate card: `list`, `add` (requires `--source-url` and all five rates), `close` |
| `teamster wms drain` | Close dangling focus intervals |
| `teamster wms list` | List open outcomes and work units |
| `teamster wms close` | Close an outcome or work unit |
| `teamster wms review-sweep` | Nightly lifecycle-hygiene sweep: parks stale `review` work units/idle outcomes to `on_hold`, later abandons only what it parked itself. Off and dry-run by default (`review-sweep:` in `teamster.yaml`). |
| `teamster backup` / `list` / `status` | Take a backup, list backups, show timer status |
| `teamster restore <path>` | Restore from a backup directory |
| `feed` | Real-time terminal activity stream |

## Architecture at a glance

| Component | Role |
|-----------|------|
| `hookd` | HTTP event server + web dashboard. Receives POST `/event`, serves SSE at `/events/stream`. Also serves POST `/telemetry`, POST `/session`, POST `/context` (context-window gauge reports), GET `/rates` (model rate table for scrapers without a store connection), POST `/mcp/roster` (agent roster, 7 tools), and POST `/mcp/health` (agent health, 4 tools). Auto-registers agents on roster from first hook event. Tracks per-agent turn state (processing/idle). Loads `etc/interceptors.yaml` at startup — the config that maps MCP tool calls to activity-feed tags and display text; a restart picks up edits. |
| `activity-mcp` | MCP server: `reportActivity`, `setOverallIntent`, `completeActivity`, `setMode`. |
| `wms-mcp` | MCP server: outcome/work-unit CRUD, rename, tags, focus, dependencies. |
| `feed` | Terminal activity viewer (tails JSONL, colorizes). |
| `rollup` | Cost-attribution pipeline. Allocates token spend to WMS entities. Runs on a systemd timer. |
| `classify` | Phase and work-type classifier. Derives tags from activity signals. Runs every 10 minutes. |
| `codex-scraper` | Codex cost/ledger tailer. Reads Codex CLI rollout JSONL and writes Codex token/session data via hookd's `/telemetry` and `/session` endpoints. Runs on a systemd timer (every 10 min) here on the hub; present only when Codex is installed. A pure-Python port of this same tailer runs on remotes/client-mode installs via cron (Linux) or launchd (macOS), on the same 10-minute cadence — see `doc/specs/CODEX-INSTALL.md`'s Remote Codex support section. |
| `codex-context-subscriber` | Codex context-window reporter. Long-running daemon (a systemd unit on the hub, a launchd or cron-started process on a remote; present only when Codex is installed or wired) that listens to Codex's app-server socket and POSTs per-thread context fill to hookd's `/context`, plus thread registration (and a 60 s heartbeat) to `/session`. |
| `health-collector` | Agent health gauge collector. Hub daemon, 15s poll interval. Reads `token_ledger` for per-agent token usage, computes context-window fill, writes `agent_health_gauge` rows. |
| `backup` | Backup engine. Snapshots MySQL, OTel config, and teamster state to timestamped directories. Runs on systemd timer. |
| `teamster` | Hook client + CLI. Forked per hook event; also the CLI entry point for status/tags/wms/sql. |

Configuration lives in `etc/teamster.yaml`. Activity-feed tags and display
text are configured in `etc/interceptors.yaml`. Systemd units and timers are
in `etc/`.

## Directory layout

```
bin/          Compiled binaries (hookd, feed, teamster, MCPs, rollup, classify)
doc/          Specs and architecture docs
etc/          Config (teamster.yaml, interceptors.yaml), systemd units, Grafana provisioning
lib/          Plugin, scripts, hook client
var/          Runtime data (events.jsonl, Grafana data, Prometheus data)
```

## Troubleshooting

**Services not running?**
Run `teamster status` to see health. Restart hookd with
`sudo systemctl restart teamster-hookd`.

**No events appearing?**
Check that the hook is configured in `~/.claude/settings.json` — look for
`teamster` in the `hooks` section. Verify hookd is reachable at its port.

**Dashboard empty?**
Confirm the Grafana datasource points at the correct MySQL instance. Run
`teamster status` to verify store connectivity.

**Cost not attributed?**
For work scoped to a WorkUnit, call `wms_claimWorkUnit` at the start of each
work session — it requests a focus interval as part of the claim, though the
open itself is asynchronous and best-effort (call `wms_setFocus` yourself if
it doesn't land). `wms_setFocus` is also the fallback for work that isn't
WU-scoped. Without a focus interval, token spend lands in `unallocated`. Run
`teamster wms drain` to close stale
intervals.

**Feed showing wrong tags or a generic `[TOOL]`?**
The activity feed's tags and display text come from `etc/interceptors.yaml`.
Edit it to add or change how a tool call is shown, then validate with
`teamster check-config` before restarting `hookd` to apply the change.

## Further reading

- `doc/specs/architecture.md` — full system architecture, data flows (incl. Codex runtime), env vars
- `doc/specs/semantic-conventions.md` — JSONL fields, tag taxonomy, WMS entities
- `doc/specs/wms-dashboard-spec.md` — dashboard design and implemented pages
- `lib/plugin/skills/` — available `/teamster:*` slash commands
