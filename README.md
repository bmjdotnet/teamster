# Teamster

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
![Platform: Linux](https://img.shields.io/badge/platform-linux-lightgrey.svg)


Teamster is a self-hosted **AI observatory** and **cost-attribution system** for
Claude Code and OpenAI Codex. It records what every agent does in real
time, attributes per-message token spend to declared work items, and presents
both through Grafana dashboards and terminal utilities. Every dollar lands
somewhere visible: attributed cost carries its attribution method, and whatever
cannot be attributed is shown as a residual, not hidden.  Teamster allows you
to perform ad-hoc, multidimensional analysis to link AI spend to actual work and
determine how effectively your agents are being used.

See the creator's personal Teamster dashboard at **[teamster.bmj.net](https://teamster.bmj.net)**:

![Fleet View](img/fleet_view.png)

![AI Spend Overview](img/where_spend_goes_small.png)

1. **Where is the AI spend going?** — by product, work type, component, phase
2. **Who is spending it?** — engineers, and the agents they run
3. **What outcomes is it producing?** — cost per delivered unit of work
4. **Is it being used effectively?** — model fit, iteration rate, cache
   economics, healthy team patterns

## What makes it useful

**Know what everything costs — by any dimension you care about.**
Tag your work with whatever matters to you: product, feature, work type,
component, team, engineer. Teamster joins per-message token spend to those
tags automatically. Change the tags later and the numbers update retroactively.

**Ask questions like:**
- "How much did we spend on feature X across all engineers?"
- "Which models produce the least iteration per dollar?"
- "What share of our Opus spend goes to routine docs and tests?"
- "How much of this outcome's cost was design vs build vs iterate?"
- "Which agents are bloating context and burning cache tokens?"

**Know why work came back.**
Typed relations record *why* post-delivery work exists — a bug, a design
limitation, a spec gap, or a revert — each tagged with a `miss_class` (code,
design, or spec) so you can see where rework is actually coming from, not
just that it happened.

**See everything happening, live.**
A real-time activity stream — in your terminal or a web panel — shows what
every agent is reading, editing, running, and thinking, as it happens.
A team of agents stops being a black box behind the lead's summary.

**Know who's running and how they're doing.**
An agent roster tracks every agent on the hub — leads, teammates, and
subagents — with liveness, relationship, and parent linkage, and reflects
the model each agent is actually using, even after a mid-session `/model`
switch. A health collector monitors per-agent context-window usage, token
totals, and pressure level so you can reap near-full agents before quality
degrades. `ctop` is the terminal fleet dashboard: one view showing the full
multi-team hierarchy — subagents and sub-subagents, their models, cost,
activity, and context pressure — for every session on the hub. Per-agent context comes
from the Teamster mod in interactive sessions, and pressing `d` in `ctop`
opens an agent's context breakdown by category: exact for the lead, estimated from the
transcript for everyone else. (Claude Code
only for now; Codex integration is pending.)

**Let Teamster run the session.**
Type `/teamster:start` before your prompt and Teamster interviews you, recommends
team vs single-agent mode, sets up work tracking, and coaches the lead
on model selection, agent naming, and peer review — so you get the
orchestration benefits without memorizing the playbook.

## The dashboards

Grafana dashboards ship with Teamster. The ones below are what you'll use
daily; the rest are specialized explorers and system health.

### AI Spend Explorer

The executive home page. Headline spend for the selected period with
period-over-period comparison, month-to-date projection, outcomes delivered,
and attribution confidence — all filterable by product, team, and engineer.
Below the headline: daily spend stacked by product, a pie chart breakdown,
and spend by work type. A "Who" section shows spend by engineer, by agent
team, and lead vs teammate split (a >60% lead share signals a coordination
anti-pattern). A live panel shows what's running right now.

### Cost Explorer

The deep analysis tool. Pick any three tag dimensions as facets — product,
work type, phase, component, engineer, or any custom key you've defined —
and the dashboard builds:

- A **Sankey flow diagram** showing how spend moves across your chosen
  dimensions (e.g. product → work type → phase)
- **Stacked time series** of cost by your primary facet
- A **cross-tabulation matrix** (facet 1 × facet 2) with drill-down filtering
- **Model mix** charts showing cost by model and over time
- **Cache economics**: hit ratio, estimated savings, cost-per-message trend

This is where you answer "how much did feature X cost" or "where is the
Opus spend going." Change the facet dropdowns and the whole dashboard
reconfigures instantly.

![Cost by feature and phase](img/cost_by_feature_phase.png)

### AI Usage & Effectiveness

The efficiency dashboard. Answers "are we using AI well?"

- **Model fit**: model mix over time, a heat matrix of model × work type
  (instantly shows if expensive models are doing routine work), and a
  premium-model-on-routine-work percentage
- **Adoption**: spend by engineer, lead vs teammate cost ratio and trend,
  active agents per day, sessions per day
- **Flow**: status transitions, workunit cycle time, outcomes completed,
  stall table for stuck work
- **Iteration rate**: iteration + review share of attributed cost over time
  (not a quality penalty by itself — rising iteration can mean either
  coordination friction or healthy pre-delivery correction; read alongside
  cycle time), phase cost breakdown table
- **Agent economics**: top agents by cost with context-bloat signals
  (high cache-read-per-message = agent is carrying too much context)

![Model fit and work-type matrix](img/model_fit.png)

![Work progress — status transitions, cycle time, outcomes delivered, stall table](img/work_progress.png)

### Multidimension Cost Explorer

A composable OLAP tool. Pick any two tag dimensions as hierarchy levels
(e.g. product → work type, or component → phase) and instantly get:

- Stacked bar charts showing the full decomposition
- A cost matrix with heat-colored cells
- A drill-down table filtered to a specific Level 1 value
- Cost over time by your chosen dimension
- A **phase cost waterfall** (design → build → test → review → iterate)
  with iterate highlighted in red — the quickest way to see iteration share
- Burn-rate projection from month-to-date daily cost

![Cost over time by component](img/cost_by_component.png)

![Cost by work-type and phase](img/work_type_by_phase.png)

### Work Entity Explorer

Explore costs entity by entity — every outcome and work unit, individually.
A treemap visualization sizes rectangles by cost and colors them by status
(green = done, blue = active, yellow = review, red = blocked). Below it:
cost by entity over time, model breakdown, attribution coverage trend,
and per-agent cost with entity breadth (how many entities each agent touched).

![Entity cost over time](img/entity_cost_over_time.png)

### Outcome Accounting

Built to survive an invoice review. Total attributed spend, outcomes delivered,
mean cost per delivered outcome, and attribution confidence breakdown
(what fraction was direct join vs each recovery method). An outcome ledger
table gives one row per outcome sorted by cost — designed for export to a
spreadsheet or budget review. Drill into any single outcome to see its work
units, engineers, agents, phase mix, and duration.

### Other dashboards

| Dashboard | Purpose |
|-----------|---------|
| **Landing Page** | Welcome/index page linking to the other dashboards |
| **Outcome Cost Explorer** | Per-outcome cost drill-down with agent and phase breakdown |
| **Realtime Fleet View** | Grafana mirror of `ctop`'s agent hierarchy — model, cost, activity, and context pressure per agent |
| **Realtime Activity Feed** | Live agent activity stream in Grafana (mirrors the terminal `feed`) |
| **Simple Cost Explorer** | Single-dimension cost breakdown — pick one tag key, see cost by its values |
| **Claude Code Metrics** | Anthropic's OTEL metrics: sessions, tokens, commits, PRs, active time, tool decisions |
| **Codex Metrics** | OpenAI Codex CLI's OTEL metrics: sessions, tokens, cost, tool decisions |
| **System Health** | Pipeline health, attribution coverage, sweep freshness, tag hygiene, stale sessions |

## Real-time activity stream

Every agent's reads, edits, shell commands, plans, and completions stream
to two places as they happen:

- **`feed`** — a terminal viewer with color-coded entities (`@agent`, `#team`,
  `<model>`) and tool tags. Run it in a side terminal while your session works.
- **Web dashboard** — the same stream rendered in Grafana, with time-range
  selection and auto-refresh.

When you're running a team of 5 agents, `feed` is how you know what each one
is doing without reading the lead's token-expensive summaries.

![Terminal activity feed](img/activity_feed.png)

How tool calls map to feed tags (`[READ]`, `[EXEC]`, `[ GIT]`, ...) and their
display text is driven by `etc/interceptors.yaml` — an editable config file,
not hardcoded. Customize which tools show up, what tag they get, and how
they're described; validate an edit with `teamster check-config` before
restarting `hookd` to apply it.

## Quick start

```bash
git clone https://github.com/bmjdotnet/teamster.git && cd teamster
./install.sh             # interactive guided installer
teamster start           # start services
teamster setup tags      # define your reporting dimensions (guided TUI)
```

Then start a Claude Code session with:

```
/teamster:start <your prompt here>
```

Teamster interviews you, recommends an operating mode, sets up work tracking,
and you're running. Watch activity from a separate terminal with `feed`, or
open Grafana for the dashboards.

## How attribution works (briefly)

Agents declare what they're working on via built-in MCP tools. A pipeline
joins per-message token spend to the declared work item. When work is
dispatched through work units, agents call `wms_claimWorkUnit` to pick up
their assignment — the claim atomically returns the brief, opens a focus
interval, and transitions the work unit to active, so attribution is
mechanical rather than depending on a voluntary `wms_setFocus` call.
Sessions that didn't declare focus are recovered after the fact —
deterministically from transcripts and session shape, or with optional
LLM-assisted synthesis. Every attributed dollar records how it was
attributed, so confidence is always inspectable. A scheduled sweep runs
all recovery passes automatically.

## Codex CLI support

Teamster also records **OpenAI Codex CLI** sessions alongside Claude Code.
Every session and cost-ledger row carries a `runtime` (`claude_code` or
`codex`), so Codex spend lands in the same dashboards and outcome ledgers as
everything else — slice or filter by runtime wherever you already slice by
product or engineer.

This is a **solo-only overlay** (v1): a Codex session has no Agent Teams layer,
so the team rules and `/teamster:*` slash commands don't apply. Codex's own
subagents are supported, and their cost attributes correctly.

**Enabling it.** Codex wiring is **auto-detected** at install — if the `codex`
CLI is on `PATH`, the installer wires it; if not, it's skipped silently (a host
without Codex installs exactly as before). The installer writes into Codex's
own `~/.codex/config.toml` and `AGENTS.md`: the `activity` and `wms` MCP
servers, the Teamster skills, hook registrations, and (when Teamster installs
the OTEL collector) an OTEL exporter. To force or suppress wiring regardless of
detection, pass `--codex-mode=install` or `--codex-mode=none` to
`lib/installrunner.sh` — an advanced/scripted flag; the guided `install.sh`
interview doesn't ask.

**Starting a session.** In a Codex session, invoke `$start` — the Codex
counterpart of `/teamster:start`. It hands off to `$teamster-solo`, which
creates the WMS Outcome, runs the tag interview, and sets focus.
`$teamster-status`, `$teamster-tags`, and `$teamster-review` are also
installed. Skills are invoked by name with a leading `$`; only `$start` and
`$teamster-status` appear in a generic "what skills do you have" listing —
the other three are explicit-invocation-only by design, so invoke them by
name when you need them.

**Cost shows up on a delay.** Codex spend is scraped from Codex's session logs
on a 10-minute timer and rolled up on another, so a fresh Codex session's cost
can take up to ~20 minutes to appear in the dashboards. That lag is expected,
not a sign anything is broken.

For the full picture — MCP wiring, the cost tailer, OTEL, hooks, uninstall, and
a known limitation where newer Codex builds defer-load MCP tools behind an
internal tool search (Teamster doesn't pin the Codex CLI version) — see
[docs/specs/CODEX-INSTALL.md](docs/specs/CODEX-INSTALL.md).

## Requirements

- **Linux** — required for the hub
- **macOS 10.13+** — supported as a remote only (see [Remote install](#remote-install))
- **Go 1.25+** — to build the binaries (hub install only)
- **MySQL or MariaDB** — backs the work-management store
- **Grafana** — local or external; the installer provisions dashboards either way
- **Claude Code CLI** (`claude`)
- **OpenAI Codex CLI** (`codex`) — *optional*; auto-detected and wired if present
  (see [Codex CLI support](#codex-cli-support))
- **python3** — used by the installer for JSON parsing and config detection
- **unzip** — required for extracting Grafana plugin archives
- **Node.js / npm** — required for `ccusage` (token usage scraping)

The installer auto-installs missing apt packages (`curl`, `tar`, `unzip`,
`git`, `make`, `golang-go`, `nodejs`, `npm`) when running on a Debian/Ubuntu
host with sudo access.

A remote (client) install needs only **Python 3** and **Claude Code** — it runs
a lightweight hook client and points at a hub.

## Remote install

One hub runs the collector, database, and dashboards; any number of remote
hosts run only the Python hook client and participate in the same fabric:

```bash
teamster install-remote user@host
```

The hub's `TEAMSTER_HOOK_SERVER_URL` is written using the hub's **hostname**
(not `localhost`), and `teamster install-remote` derives the remote's `--server`
from it — so remotes get a hub address they can actually reach. If your hub URL
is still `localhost` (an older install), pass `--server <hub-host>:9125`
explicitly, or reinstall the hub to heal it.

**macOS hosts** are supported as remotes only. The hub installer hard-fails on
macOS — run it on your Linux hub instead, then enroll the Mac over SSH with
`teamster install-remote user@mac` from that hub. On macOS the token-scraper
runs as a launchd LaunchAgent rather than cron, and Agent-Teams teammates run as
separate top-level sessions, so the remote clients derive each teammate's
identity (and cost) from its transcript. See
[docs/specs/REMOTE-INSTALL.md](docs/specs/REMOTE-INSTALL.md) for details.

**Codex on remotes** gets the same treatment as Codex on the hub (see
[Codex CLI support](#codex-cli-support) above): auto-detected on the remote
(override with `--codex-mode=install|none`), wired straight at the hub's MCP
servers over HTTP (Codex speaks the same HTTP MCP transport remote Claude Code
already uses — no extra process, no proxy), plus its own cron/launchd job
tailing the remote's Codex session logs. Same delay characteristics as
hub-local Codex: allow up to ~20 minutes (scraper cadence + rollup cadence)
for a fresh remote Codex session's cost to reach the dashboards — an empty
panel right after the session isn't a broken install. See
[docs/specs/CODEX-INSTALL.md](docs/specs/CODEX-INSTALL.md#remote-codex-support)
for the full wiring detail.

## Replication

A hub can push its data to one or more read-only **replica** hosts — a full
mirror (hookd, MySQL, Prometheus, Grafana) for DR/standby, staging,
stakeholder dashboards, or public-facing demos. The hub pushes events and
database state; the replica never connects back. See
[docs/specs/replication.md](docs/specs/replication.md).

## Backup and restore

Teamster can snapshot its data stores to timestamped directories and restore from them.

```bash
teamster backup          # take a backup now
teamster backup list     # list available backups (most recent first)
teamster backup status   # show timer status and last run
teamster restore <path>  # restore from a backup directory
teamster restore <path> --dry-run   # preview without restoring
teamster restore <path> --force     # skip confirmation
```

Set `backup.backup_dir` in `teamster.yaml`, then enable the timer:

```bash
sudo systemctl start teamster-backup.timer
```

What gets backed up is configurable per store (`mysql`, `grafana`, `otel`, `teamster`). Prometheus is opt-in (ephemeral data). Grafana is skipped in external mode. Retention defaults to 7 days (`backup.retention.keep_for`).

## Cloning

Stand up a disposable Teamster instance — the same commit, a copy of the same
data — on a fresh target host reached over SSH:

```bash
teamster clone --repo-dir=/path/to/repo user@target-vm
```

Runs from the source and pushes outward: ships verified source code,
installs the full managed stack (MySQL 8.x, Grafana, Prometheus, OTEL,
hookd) on the target, and restores a copy of the source's data. The sweep,
backup, review-sweep, and mcp-scraper timers are masked permanently on the
clone, and the source is never modified. See [docs/clone.md](docs/clone.md)
for prerequisites, all flags, and exactly what the target gets.

## Finding sessions

Claude Code's `--resume` picker can't find a session by what it was *about* —
it only matches the session name or first message. `teamster search sessions`
externalizes that discovery to the WMS store: find the session id by topic,
then `claude --resume <id>`.

```bash
teamster search sessions gastown
```

```
USER  HOST    SESSION                               MATCHED                              WHEN
bj    hub01   45cc474f-f08d-4988-b60c-d3f33e9d3bab   outcome:gastown-integration (+2)     12h ago
bj    studio  892e1187-6361-4a2e-9f0c-1b2c3d4e5f60   workunit:gs-events-costagg           3d ago
2 sessions · 2 hosts
```

Matches outcome/work-unit titles, descriptions, focus, and tag values (a
query for `gastown` also finds entities tagged `research=gastown`), plus
each session's own focus text; sessions tie to matched entities through
their focus intervals. Narrow with `--type outcomes,workunits,focus,all`
(default `all`), `--user`, `--host`, `--status`, `--tag key=value`
(repeatable, ANDed), and `--since <dur>` (e.g. `72h`); cap rows with
`--limit` (default 50); `--json` for scripts.

## Data & privacy

Everything stays on your infrastructure. Events, token counts, work items,
and costs are stored in your MySQL instance and served by your Grafana.
Nothing is sent to any third party. The only external API call is the optional
LLM-assisted recovery pass, which uses your own Anthropic credentials.

## Status

Early alpha, but built for multi-user environments and trustable data.


## CLI reference

| Command | Purpose |
|---------|---------|
| `teamster start` / `stop` / `status` | Manage services |
| `teamster version` | Print build version and exit |
| `teamster setup tags` | Guided tag vocabulary setup (TUI wizard) |
| `teamster tags list` / `add-key` / `add-value` / `retire` / `unretire` / `retire-value` / `delete` / `delete-value` / `required` / `describe` | Non-interactive tag management |
| `teamster wms list` / `drain` / `close` / `gc` | WMS entity management |
| `teamster wms review-sweep` | Nightly two-stage lifecycle-hygiene sweep: parks stale `review` WorkUnits/idle Outcomes, then abandons only what it parked itself. Disabled and dry-run by default. |
| `teamster search sessions <query>` | Find sessions by what they worked on, across hosts and operators |
| `teamster sql` | Credential-safe database queries |
| `teamster backup` / `list` / `status` | Take a backup, list backups, show timer status |
| `teamster restore <path>` | Restore from a backup directory |
| `teamster install-remote user@host` | Install the client on a remote host |
| `teamster clone [OPTIONS] user@host` | Stand up a disposable instance running the same commit and data on a remote host |
| `feed` | Terminal activity viewer |
| `ctop` | Terminal fleet dashboard — agent hierarchy, cost, activity, context pressure |
| `rollup --sweep` | Run the attribution pipeline manually |

## Slash commands

| Command | Purpose |
|---------|---------|
| `/teamster:start` | Front door — interview, mode selection, work tracking setup |
| `/teamster:solo` | Single-agent mode directly (skip the interview) |
| `/teamster:status` | Show team state and work items |
| `/teamster:tags` | Tag steward — refine vocabulary, merge, roll back |
| `/teamster:review` | Readiness assessment before presenting work |
| `/teamster:sweep` | Autonomous data-quality sweep |
| `/teamster:bootstrap` | Team bootstrap — spawns domain agents and wires the team (invoked by `/teamster:start`) |
| `/teamster:plan` | Collaborative planning — structure outcomes and work units (invoked by `/teamster:start`) |
| `/teamster:seasoning` | Iterative spec refinement — converge on a design through rounds of critique |

## Further reading

- [docs/quickstart.md](docs/quickstart.md) — fresh clone to running dashboard
- [docs/wizard.md](docs/wizard.md) — installer and tag setup walkthrough
- [docs/clone.md](docs/clone.md) — `teamster clone`: stand up a disposable instance on a remote host
- [docs/specs/CODEX-INSTALL.md](docs/specs/CODEX-INSTALL.md) — Codex CLI support: install wiring, cost tailer, known limitations
- `skel/doc/specs/architecture.md` — system design and data flows
- [docs/specs/replication.md](docs/specs/replication.md) — read-only replica topology
- `skel/lib/plugin/skills/bootstrap/references/eight-rules.md` — the team protocol

These `skel/` paths are relative to the repo root. After installation, find
them under your Teamster base directory (default `~/teamster/`).

## License

Teamster is released under the [MIT License](LICENSE).
