# Muster — Agent Roster + Health Awareness

Muster gives you visibility into who is running and how they are doing.
Use it as part of your normal dispatch/monitor cycle, not as a separate
activity.

## What muster tracks

**Roster** — every agent registered on the hub: leads, teammates, subagents,
Codex sessions. Each has a roster_id, relationship (lead/teammate/subagent/peer),
liveness (live/idle/stale/closed/unbound), and parent linkage. Agents appear
on the roster automatically when their first hook event arrives — no
explicit registration step. A teammate that spawns its own Agent-tool
subagent registers the sub-subagent with relationship "subagent" and
parent_ref pointing to the spawning teammate (not the lead), enabling
ctop's fleet view to render a nested tree. CC currently blocks `name` from
teammate-spawned Agent tool calls, so these sub-subagents would otherwise
collide on identity; hookd auto-numbers same-type siblings (`@Explore`,
`@Explore-2`, etc.) to keep roster identities unique regardless. The Agent
tool's `description` is stored on the roster (health API `description`),
and ctop shows it as a dim label after the name on subagent rows (Agent-tool
spawns — not Agent-Teams teammates, which have their own names), so a
sub-subagent appears as `@<type>-N  <description>`
(`@Explore-4  Scout macOS identity pipeline`).

A respawned teammate that reuses a dead predecessor's name gets a fresh
auto-numbered identity (`@redteam-2`) with fresh gauges, rather than
inheriting the old agent's context fill and tool counts. Expect the
numbering after a crash/respawn, or use a distinct name. Fleet grouping
follows parent_ref lineage; a team name reused across sessions is shown as
`#name·<prefix8>` (first 8 chars of the lead's session id) so dead sessions
don't merge into the live tree.

**Health** — per-agent context-window usage, token totals, last activity,
and pressure level. Updated by the health-collector daemon every 15 seconds.
Context occupancy for the lead comes from Claude Code's own statusLine
channel — exact and plan-aware — and, where the plugin's mod is installed,
from the mod too. The mod also reports every other agent (teammates and
Agent-tool subagents), using Claude Code's own window and token figures;
Claude Code's `subagentStatusLine` it replaces is deprecated. A report younger
than 60 seconds wins on every row. When none is fresh (older Claude Code, mod
unavailable, remote agent), in-process **Agent-Teams teammates** fall back to
their own transcript JSONL + `.meta.json` sidecar under `subagents/agent-<id>.*`
(same formula as statusLine: most recent assistant usage row's input +
cache-read + cache-creation tokens, not a cumulative sum). A row's health data
carries a `context_source` of `mod` or `statusline` (reported by Claude Code),
`scraper` (reported by a remote's token-scraper), `transcript` (its own signal),
`fallback` (borrowed from the lead's same-model window when its own is
unreadable), `token_ledger`, or `unavailable`. Rows may also carry a context
breakdown by category: the lead's is exact (system prompt, tools, memory,
skills, messages, free), with an estimated split of messages into tool
results, tool calls, thinking and text; subagents' and teammates' are
estimated from their transcripts. Press `d` in ctop's fleet view to see it.

## MCP surfaces

Muster exposes two hookd HTTP-MCP endpoints alongside the existing surfaces:

| Endpoint | Tools | How agents reach it |
|----------|-------|-------------------|
| `/mcp/roster` | 7 roster tools | Registered as `roster` stdio MCP server (`roster-mcp` binary, agent-callable). |
| `/mcp/health` | 4 health tools | Registered as `health` stdio MCP server (`health-mcp` binary, agent-callable). |
| `/mcp/wms` | WMS tools | Registered as `wms` stdio MCP server (agent-callable). |
| `/mcp/activity` | Activity tools | Registered as `activity` stdio MCP server (agent-callable). |

All four are registered the same way (`registerMCPServer` in
`cmd/teamster-install`, `claude mcp add-json --scope user`) — call the
`mcp__roster__*`/`mcp__health__*` tools directly like any other deferred
tool (load via `ToolSearch` first). The web dashboard and internal hookd
consumers read the same underlying data.

### Roster tools (7)

| Tool | What it does |
|------|-------------|
| `roster_listAgents` | List agents with optional filters (host, bus_team, runtime, relationship, liveness). Default scope: live/idle/unbound — closed agents excluded unless requested. |
| `roster_getAgent` | Single agent detail by roster_id. |
| `roster_resolveId` | Look up roster_id from (session_id, agent_name). |
| `registerPeer` | Register a new agent. Returns roster_id; it issues no credential. session_id optional (unbound peer). |
| `verifyToken` | Verify a bearer token. Returns identity if valid. |
| `roster_bindSession` | Bind an unbound roster entry to a session_id. |
| `getRosterEntry` | Get roster entry by roster_id or bus_team. |

### Health tools (4)

| Tool | What it does |
|------|-------------|
| `health_listAgents` | Per-agent health snapshot: context fill %, tokens, pressure, collector freshness. Filters by host, runtime, roster_id. |
| `health_getAgentSnapshot` | Detailed health for one agent by (host, session_id, agent_name). |
| `health_getTeamSummary` | Aggregate health for a team: total tokens, average context fill, agents in warning/critical. |
| `health_getPressureAlerts` | Agents in warning or critical pressure. |

## When to query muster

Weave these checks into your dispatch/monitor cycle:

**Before dispatching to an existing teammate.** Check its context fill. An
agent above 70% fill is approaching the ceiling where output quality
degrades. Spawn a fresh replacement and hand off context rather than
pushing a near-full agent further.

**When a teammate goes silent.** Check liveness: `idle` means between turns
(normal — it finished its last turn and is awaiting your next message),
`stale` means no activity for 5+ minutes (probably stuck or crashed). For
a stale agent, check whether its work is salvageable before spawning a
replacement.

**Periodically during long sessions.** Pressure alerts show anyone in
warning or critical. Don't wait for degradation to become visible in the
output — by then you've wasted tokens on low-quality work.

**When assembling a team.** The roster shows who is already registered,
their relationships, and parent linkage. Don't spawn duplicates of agents
that are already live.

**After completing a batch of work.** A team summary gives aggregate token
spend and context pressure across the team — useful for the operator and
for deciding whether to continue or close out.

## Liveness tiers

Liveness is computed at query time. `live`/`idle`/`stale` derive from
`last_seen` recency; `closed` instead reads the session's stored status,
which only the staleness reaper writes (see below) — `Stop` no longer marks
a session closed:

| Tier | Meaning |
|------|---------|
| `live` | Active within the last 15 seconds. |
| `idle` | 15 seconds to 5 minutes since last activity. Between turns or waiting on a long tool call. |
| `stale` | Over 5 minutes since last activity, session not yet marked closed. Probably stuck, crashed, or just idle past the reaper's threshold. |
| `closed` | The staleness reaper marked the session closed (`TEAMSTER_GC_STALE_HOURS`, default 2h, checked every `TEAMSTER_REAPER_INTERVAL`, default 15m). `Stop` fires at the end of every assistant turn, not at session end, and writes nothing durable — it is not what produces this tier. |
| `unbound` | Registered but session_id not yet known (spawn-time peer). |

## Turn state

hookd tracks whether each agent is `processing` (mid-turn, between
UserPromptSubmit and the next idle point) or `idle` (turn complete). This is
exposed as `is_processing` on every `health_listAgents`/`health_getAgentSnapshot`
row. For an in-process Agent-Teams teammate, `TeammateIdle` is the only push
signal for the idle transition — without it a teammate between turns would
read as `processing` for its entire life (turn state otherwise only flips on
`Stop`). `TaskCompleted` (a finished in-progress task at turn end) is
log-only — it updates no roster/session state.

## Context pressure — self-monitoring

The lead is not exempt from context ceilings. In long sessions:

- Track your own context usage. When approaching 70% fill, externalize
  accumulated context to a handoff doc before quality degrades.
- Consider whether to continue or spawn a fresh lead session with the
  handoff doc as input.
- A teammate at 70%+ fill should be reaped: externalize its knowledge,
  spawn fresh, route by affinity to the new agent.
