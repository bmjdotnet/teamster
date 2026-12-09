# Semantic Conventions

This document is the normative reference for all field names, tag constants,
and entity conventions used in Teamster's JSONL activity stream. It covers
every field a consumer (feed, dashboard, analytics) may encounter.

---

## 1. Core Event Fields

These fields are present on every record in the JSONL stream. They are set by
the hook client (`teamster` binary on hub, `teamster.py` on remotes) before
the record is POSTed to hookd.

| Field | Type | Description | Source | Stability |
|-------|------|-------------|--------|-----------|
| `hook_event_name` | string enum | Claude Code hook event that triggered this record. Values: `PreToolUse`, `PostToolUse`, `PostToolUseFailure`, `Stop`, `UserPromptSubmit`, `SubagentStart`, `SubagentStop`, `TeammateIdle`, `TaskCompleted`, `WMSStatusChange`, `WMSFocusChange` | Claude Code / hookobserver | stable |
| `session_id` | string | Opaque Claude Code session identifier. Falls back to `"unknown"` if absent. | Claude Code | stable |
| `tool_name` | string | Name of the Claude Code tool being called (e.g. `Bash`, `PowerShell`, `Read`, `SendMessage`; Codex adds `apply_patch`). Absent on `Stop` and WMS synthetic events. | Claude Code | stable |
| `tool_input` | object\|string | Raw tool input as provided by Claude Code. May be a JSON object or a string-encoded JSON object. | Claude Code | stable |
| `tool_response` | string | Tool output returned to Claude Code. Present on `PostToolUse` only. | Claude Code | stable |
| `agent_id` | string | Opaque agent identifier assigned by Claude Code to a teammate. | Claude Code | stable |
| `agent_type` | string | Human-readable agent name as set when the agent was spawned (e.g. `store`, `engine`). Used to derive `_agent_name`. On the hub/Linux this is inline in the payload; on pane-backend teammate payloads (see §1.1) it is **absent** and the Python hook client backfills it from the transcript's `agentName` (see §1.1). | Claude Code / teamster.py | stable |
| `cwd` | string | Working directory of the Claude Code process at the time of the hook event. | Claude Code | stable |
| `transcript_path` | string | Filesystem path to the JSONL transcript for this session. Present on `Stop` events. | Claude Code | stable |
| `stop_response` | string | Final assistant message from a `Stop` event, if available. | Claude Code | stable |
| `last_assistant_message` | string | Fallback final message used when `stop_response` is empty. | Claude Code | stable |
| `host` | string | Originating hostname, set by the Python hook client on remote installs. The Go client uses `_host` instead. | Python hook client | stable |
| `ts` | string | RFC3339 UTC timestamp of the event (`2006-01-02T15:04:05Z`). Set by WMS synthetic events; Claude Code events carry their own timestamps. | hookobserver / hookd | stable |

### 1.1 Agent identity: `agent_type` derivation (in-process vs pane backend)

How a teammate's identity reaches the stream differs by teammate backend,
because Claude Code's Agent-Teams runtime structures teammate sessions
differently depending on its `teammateMode` setting (`auto | tmux | iterm2 |
in-process`), not on the operating system. `tmux` and `iterm2` select the pane
backend; `auto` selects it only when the lead runs inside tmux/iTerm2 and
otherwise resolves to in-process.

- **In-process backend** (the hub/Linux default). Dispatched teammates share the **lead's `session_id`**, and
  each teammate's hook payload carries an inline **`agent_type`** field. The
  lead has no `agent_type`. `_agent_name` is derived directly:
  `"@" + agent_type` (empty for the lead).

- **Pane backend** (`teammateMode` `tmux`/`iterm2`, or `auto` inside
  tmux/iTerm2; any OS — the Mac remotes simply had `teammateMode: "tmux"`
  configured). Each teammate runs as a **separate top-level session** —
  its own `session_id`, its own transcript at
  `~/.claude/projects/<proj>/<session>.jsonl` (**not** under a `subagents/`
  subdirectory). Its payload's `agent_type` varies by Claude Code version:
  absent in the earlier macOS captures, the spawn's **`subagent_type`** (e.g.
  `general-purpose`) under Claude Code 2.1.319 tmux on Linux. Neither is the
  teammate's name. The name is on the teammate process's argv
  (`--agent-name`) and in the transcript's top-level **`agentName`** field
  (e.g. `{"agentName":"PizzaDude",...}` near the head of the file). Lead
  sessions have no `agentName`.

  The Go hook client walks the process ancestry for the argv identity
  (`parentargs.go`) and sets `_agent_name`, `_agent_name_src = "argv"` and
  `_parent_session_id`; hookd never renames an argv-sourced name. To keep the
  stream and cost attribution correct where that walk is unavailable, the
  Python clients derive identity from the transcript:

  - **`teamster.py`** (hook client): when a payload has no `agent_type` but
    carries `transcript_path`, it scans the transcript head (bounded to
    256 KB) for the first non-empty `agentName` and sets `event["agent_type"]`
    to it — so hookd's `EnrichRecord` then produces `_agent_name = "@<name>"`
    as usual. Fork-per-event, so no caching.
  - **`token-scraper.py`**: for each top-level session transcript it scans the
    head for `agentName` and attributes that session's cost to `@<agentName>`
    rather than the lead. Memoised per process **only when non-empty** — an
    empty result (the `agentName` record not yet written when the scraper
    polls) is not cached, so the next poll retries instead of permanently
    misattributing the teammate's cost to the lead.

  Both scans are best-effort and never raise. Use `TEAMSTER_DEBUG_RAW=1`
  (which makes `teamster.py` dump verbatim hook stdin to
  `~/teamster/var/raw-hook-debug.jsonl`) to confirm what a pane-backend payload
  actually contains.

  hookd classifies the backend at registration time (`resolveIdentity` on the
  PreToolUse/UserPromptSubmit path, inline classification on the SubagentStart
  path; `src/internal/server/identity.go` defines the constants: in-process,
  pane, subagent, lead) and stores it in the roster's `backend` column.
  Consumers read the stored value rather than re-deriving identity from
  `agent_type`, sidecars, argv or the transcript.

### 1.2 UserPromptSubmit `additionalContext` (nudge parity for remotes)

On the hub, the Go hook client injects the activity-reporting reminder and the
team-dispatch mandate locally from constants. The remote Python client has no
copy of that text, so **hookd returns it in the HTTP response**: on a
`UserPromptSubmit` event, hookd sets `additionalContext` in its JSON response to
`ACTIVITY_INSTRUCTION + TEAM_DISPATCH_INSTRUCTION`, and `teamster.py` echoes it
back as `hookSpecificOutput.additionalContext` (it echoes `additionalContext`
on both `PreToolUse` and `UserPromptSubmit`). The hub Go client ignores this
response field — no double-injection.

**Limitation:** hookd cannot observe a remote session's solo/team marker (it is
client-local state, never sent over the wire), so hookd always returns the
**team** context on `UserPromptSubmit`. A solo remote session will still see the
team-dispatch text; this is the least-harm default since the common remote case
is team work and the text is guidance, not enforcement.

---

## 2. Enriched Fields

These fields are added by the hook client (Go or Python) during enrichment, or
by hookd's `EnrichRecord` on the hub side for records that arrived without
enrichment. All names begin with `_` to distinguish them from raw Claude Code
fields.

`EnrichRecord` is idempotent: if a field is already set (client-side
enrichment), the hub does not overwrite it.

| Field | Type | Description | Source | Stability |
|-------|------|-------------|--------|-----------|
| `_agent_name` | string | Display-ready agent identity: `"@" + agent_type`. Example: `@store`. Empty for the lead (no `agent_type`). On a pane backend the argv-derived name (`_agent_name_src = "argv"`) wins; a payload with no `agent_type` is backfilled from the transcript's `agentName` before this is derived (see §1.1). | hook client / EnrichRecord | stable |
| `_host` | string | Canonical hostname for the originating machine. Derived from `os.Hostname()` on the hub client; WSL hosts append `-wsl`. On remotes, copied from the `host` field. | hook client / EnrichRecord | stable |
| `_session_id` | string | Copy of `session_id`, normalized to `"unknown"` if blank. Written to `~/.claude/current-session-id` so wms-mcp can read it. | Go hook client | stable |
| `_model` | string | Model identifier read from `~/.claude/settings.json`, or extracted from the session transcript on `Stop`. | hook client / EnrichRecord | stable |
| `_tool_tag` | string | Display category tag (4-char code). One of the 19 values in the tag taxonomy (section 3). | hook client / EnrichRecord | stable |
| `_tool_display` | string | Human-readable description of the tool call. May contain `__param__` markers (rendered in cyan by feed) and entity references (`@agent`, `#team`, `<model>`). Max 256 chars. | hook client / EnrichRecord | stable |
| `_bash_cmd` | string | Raw shell command for a Bash or PowerShell tool call. Set alongside `_tool_display` for `bash_split` results (where description differs from command), or alone for `bash_exec_only`. | hook client / EnrichRecord | stable |
| `_thought` | string | Activity message from `reportActivity` MCP tool. Represents what the agent is doing right now. | hook client / EnrichRecord | stable |
| `_focus` | string | Mission text from `setOverallIntent` MCP tool, or from `wms_setFocus`. See note on two-focus distinction below. | hook client / EnrichRecord | stable |
| `_done` | string | Completion message from `completeActivity` MCP tool. | hook client / EnrichRecord | stable |
| `_team` | string | Team identifier for the session. Implicit in Claude Code v2.1.178+; one team per session. | hook client / EnrichRecord | stable |
| `_usage` | object | Token usage summary extracted from the session transcript on `Stop`. Fields: `input_tokens` (int), `output_tokens` (int), `cache_creation_tokens` (int), `cache_read_tokens` (int), `model` (string). | hook client / EnrichRecord | stable |
| `_warn_msg` | string | Operator warning message. Emitted for orphan dispatch events (no WMS task tracked for the session). Rendered as `[WARN]` display line in feed. | server (dispatchObservability) | stable |
| `cost_details` | object | Per-model USD cost breakdown computed from token counts via `knownModelPricing` / `computeCostDetails`. Fields: `input_cost_usd`, `output_cost_usd`, `cache_read_cost_usd`, `cache_write_cost_usd` (all float64). Written to WMS entities via `SetCost` on `Stop` events. | server (writeCostForSession) | stable |
| `usage_details` | object | Token usage extracted from `_usage` on `Stop` events. Fields: `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens` (all float64). Written alongside `cost_details` to WMS entities. | server (extractUsageDetails) | stable |

### Event-record identity fields (`session`, `session_full`, `session_root`, `team`)

hookd stamps these on every JSONL / SSE record. `session` (12-char prefix) and
`session_full` are the emitting agent's own session id and are unchanged. Two
fields are resolved server-side from the roster and are **additive**:

| Field | Meaning |
|-------|---------|
| `session_root` | Full session id of the lineage root (walk `parent_ref`, 16-hop cap; a broken chain stops at the last resolvable ancestor, a cycle keeps the row itself). A pane-backend teammate runs as its own top-level session, so this differs from `session_full`. |
| `team` | The lineage root's registered team name: its roster row's `team_name`, else its sessions row's `team_name` (durable across a swept roster row). Never an auto `session-<prefix>` name (`roster.IsAutoTeamName`) and never a client hint: `--team-name` is Claude Code's implicit namespace, which never meets `registerPeer`'s. |

**Absent means unresolved, not "no parent" and not a placeholder.** Both fields
are omitted when hookd cannot resolve them (the emitter has no roster row yet,
or the root has no registered team name; an auto name does not count), and consumers must resolve client-side from the
roster/health snapshot. Records written by an older hub never carry them.
Client-supplied `_session_root` / `_team` are discarded; the roster is
authoritative.

### Two-focus distinction

`_focus` carries two conceptually distinct values that happen to share the
same field:

1. **Cosmetic activity focus** — set via `setOverallIntent(message)`. Records
   what the agent is working on *right now* for the activity stream display.
   This is cheap, frequent, and affects no cost attribution.
2. **Cost-bearing WMS focus** — set via `wms_setFocus(entityID)`. Opens (or
   moves) the agent's focus interval in `wms_intervals` (`kind='focus'`), which
   the cost allocator queries to attribute spend to a WMS entity. Omitting this
   call means cost lands in `unallocated`.

Both calls write to `_focus` in the JSONL record, so the activity stream
cannot distinguish them. The critical operating point: **only `wms_setFocus`
and a successful `wms_claimWorkUnit` affect cost attribution**. In a solo
session, the primary agent must call `wms_setFocus` for its work to appear in
the Sankey and entity cost tables.

**Write-time attribution via claim.** For WU-scoped work, `wms_claimWorkUnit`
(§4.7) is now the preferred cost-bearing path: on a successful claim that
performs a real `pending`→`active` transition, hookd auto-opens a focus
interval off the resulting `WMSStatusChange` event — the agent never needs a
separate `wms_setFocus` call to attribute its own assignment. This is
success-gated: a claim that returns `ErrAlreadyClaimed`/`ErrNotClaimable`
(the loser of a claim race) fires no status-change event and opens no
interval. `wms_setFocus` remains the fallback for non-WU-scoped work — the
lead's own focus on the strategic Outcome between dispatches, or an
ephemeral subagent with no WorkUnit of its own.

### Notes on `_tool_display` markers

Display strings use `__param__` double-underscore markers for dynamic values.
The source sets what is a parameter; the renderer applies styling. The feed
renders `__param__` content in cyan (#51). Never pattern-match verb prefixes
at display time.

Examples:
- `Reading __enrich.go__`
- `Created goal __int-proto__: __integrate prototype__`
- `Updating task __t-42__ → __complete__`

---

## 3. Tag Taxonomy

The 20-tag taxonomy is the primary display-category system. Each JSONL record
carries exactly one `_tool_tag` value (or none, if the event is not a tool
call). Tags are 4 characters wide (some have a leading space) so they align
in monospace columns.

Tags from MCP activity tools are set directly; built-in Claude Code tool
tags are derived by the hook client from the tool name via the `TOOL_TAGS`
map, with `TOOL` as the fallback. **`mcp__*` tool tags (`TASK`, `CHRM`,
` GIT`, `GDRV`, `TEAM`, and any suppressed tools) are not hardcoded** — they
are defined in `$BASEDIR/etc/interceptors.yaml` (embedded default + file
overlay), compiled by `internal/intercept/` into a `Registry` that
`EnrichRecord` checks first for every `mcp__*` tool name, before falling
back to the legacy hardcoded `mcp__activity__`/`mcp__wms__`/generic-MCP
blocks. See `CLAUDE.md`'s Key Conventions for the full mechanism.

| Tag | Width | Source tools / events | Description | Color (RGB) | Stability |
|-----|-------|-----------------------|-------------|-------------|-----------|
| `GOAL` | 4 | `setOverallIntent` (MCP) | Mission declaration — agent's overall intent for the session | 255,200,60 (warm gold) | stable |
| `THNK` | 4 | `reportActivity` (MCP) | Transient activity report — what the agent is doing right now | 140,170,130 (sage) | stable |
| `DONE` | 4 | `completeActivity` (MCP); `TaskUpdate` status=completed; `Stop`, `SubagentStop` (real), `TaskCompleted` events | Completion signal — task finished or turn concluded | 0,102,0 (deep green) | stable |
| `RCAP` | 4 | Phantom `SubagentStop` event (no `agent_type`, recap heuristic match) | Idle recap — Claude Code's context summary after ~3 min inactivity | 100,160,180 (muted teal) | stable |
| `READ` | 4 | `Read`, `Grep`, `Glob`; Codex `view_image`, `clock` `curr_time` | Passive file or code read | 0,0,255 (deep blue) | stable |
| `EDIT` | 4 | `Edit`, `Write`, `NotebookEdit`; Codex `apply_patch` | Active file write or edit | 128,128,0 (olive) | stable |
| `GREP` | 4 | (reserved; `Grep` maps to `READ`) | Search variant — reserved in color table | 120,140,200 (periwinkle) | experimental |
| ` ACT` | 4 | `Bash`, `PowerShell` (with description); `Skill` | Shell tool with intent description — human-readable action | 230,150,50 (amber) | stable |
| `EXEC` | 4 | `Monitor`; Codex `write_stdin` (mapping is dormant: Codex 0.174.0 fires no PreToolUse for it) | Background process monitoring | 180,160,60 (olive dim) | stable |
| `TEAM` | 4 | `Agent`; `SubagentHandback`; `SubagentStart` event; Codex `spawn_agent` and `collaboration` `spawn_agent`/`wait_agent`/`list_agents`/`interrupt_agent` | Agent lifecycle — spawning teammates | 180,120,220 (purple) | stable |
| `COMM` | 4 | `SendMessage`; Codex `collaboration` `send_message`/`followup_task`, `send_message_to_user_async` | Inter-agent or agent-to-human communication | 150,140,210 (lavender) | stable |
| `TASK` | 4 | `TaskCreate`, `TaskGet`, `TaskList`, `TaskUpdate`, `TaskStop`; Codex `update_plan`; all `mcp__wms__*` tools | Work management operations | 240,110,170 (vivid pink) | stable |
| ` WEB` | 4 | `WebSearch`, `WebFetch`; Codex `web` `run` | External web access | 210,130,180 (dusty rose) | stable |
| ` ASK` | 4 | `AskUserQuestion`; Codex `request_user_input_async` | Human attention required | 255,100,100 (coral red) | stable |
| `PLAN` | 4 | `EnterPlanMode`, `ExitPlanMode` | Plan mode entry/exit | 160,160,220 (cool lavender-grey) | stable |
| `CHRM` | 4 | `mcp__claude-in-chrome__*`, `mcp__playwright__*`, `mcp__chrome-devtools__*` | Browser automation — three MCP servers unified under one namespace-level tag in `interceptors.yaml` | 80,180,220 (bright cyan) | stable |
| ` GIT` | 4 | `mcp__github__*` | GitHub operations | 220,130,70 (burnt orange) | stable |
| `GDRV` | 4 | `mcp__claude_ai_Google_Drive__*` | Google Drive operations | 60,160,100 (sea green) | stable |
| `WARN` | 4 | `_warn_msg` field (server-side) | Operator warning — orphan dispatch or structural issue. Display-layer label (like `[EXEC]`), not a `_tool_tag` value. | 255,160,40 (orange) | stable |
| `TOOL` | 4 | Any unrecognized tool name | Fallback for tools not in the taxonomy | 160,160,160 (neutral grey) | stable |

### Tag assignment notes

- `Grep` and `Glob` both map to `READ` in `TOOL_TAGS`, not `GREP`. The `GREP`
  tag exists in the color table but is not currently assigned by any tool
  mapping. It is reserved for future use (e.g., if grep-family tools warrant
  distinct display).
- ` ACT`, ` WEB`, ` ASK`, and ` GIT` each have a leading space in their
  4-char string. This is intentional: the space is part of the tag value
  used as a map key (`TOOL_TAGS` for built-in tools, the `tags:` block of
  `interceptors.yaml` for MCP-derived tags like ` GIT`).
- `TASK` is also the fallback tag `interceptors.yaml`'s WMS namespace
  (`mcp__wms__*`) assigns per-rule; `wms_tagEntity`/`wms_untagEntity` are the
  exceptions — both are `suppress: true` in `interceptors.yaml`, so they
  produce no feed line at all (noise reduction — tagging is frequent
  bookkeeping, not an activity worth surfacing). `mcp__health__*` and
  `mcp__roster__verifyToken` are suppressed the same way (internal
  telemetry, not user-facing activity), and `mcp__activity__setMode` is
  suppressed because its effect (the session mode marker) is handled by
  dedicated Go code, not a display line.
- `DONE` is emitted from five distinct sources: `completeActivity` MCP,
  `TaskUpdate` with `status=completed`, the `Stop` and `SubagentStop` (real,
  with `agent_type`) hook events (first sentence of the final assistant
  message), and the `TaskCompleted` hook event (`completed #<task_id>:
  <task_subject>`).
- `RCAP` is emitted from phantom `SubagentStop` events: Claude Code fires
  `SubagentStop` with no `agent_type` for suggested next prompts (suppressed)
  and idle recaps (tagged `RCAP`). The heuristic (`isRecapText` in
  `internal/hook/hook.go`): text is classified as a recap only if it starts
  with an uppercase letter, contains a space, is at least 24 runes long, and
  ends in terminal punctuation (`.`/`!`/`?`) — a plain uppercase-plus-space
  check alone matched most well-formed English, including short suggested
  prompts like "Go ahead".
- `SubagentStart`/`SubagentStop` fire for Agent-tool (Task tool) subagent
  spawns and also for Agent Teams teammates. For a teammate both fire again on
  every turn-resume (with `TeammateIdle` once per turn), so they are per turn,
  not once per teammate. Their `agent_type` is the teammate's name, so it
  cannot by itself tell a new entity from a known one resuming; hookd checks
  the roster first (see the main repo's CLAUDE.md Pitfalls section).
  `TeammateIdle` (teammate idle transition) and
  `TaskCompleted` (per in_progress task at turn end) carry `teammate_name`/
  `team_name` instead of `agent_type`; `TeammateIdle` sets no `_tool_tag` —
  its only effect is refreshing the health dashboard's per-agent turn state.
- `ToolSearch` is explicitly skipped — it is internal plumbing and never
  produces a tag.
- `PowerShell` (the native-Windows Claude Code shell tool) is the Windows
  sibling of `Bash` and shares its mapping: same tag, same `bash_split` /
  `bash_exec_only` behaviour, same `_bash_cmd`. Codex on any OS reports its
  shell as `Bash`; its `apply_patch` maps to `EDIT` with the file names parsed
  from the patch headers. Codex `collaboration` tool names are the namespace and tool name joined with no
  separator (`collaborationspawn_agent`). `ToolSearch`, Codex `tool_search` and
  events with no tool name are skipped.
- When a Bash or PowerShell tool call omits the `description` parameter (`bash_exec_only`
  path), no `_tool_tag` is set. The event renders in the feed as `[EXEC]`-only
  (from `_bash_cmd`) with no `[ACT]` line. This is by-design — see field-guide
  lesson 19.
  Exception: Codex never sends a description, so hookd's `EnrichRecord` (event
  `_runtime == "codex"`) tags a descriptionless shell call ` ACT` with the first
  non-blank command line (120 runes, `...` suffix) as `_tool_display`, alongside
  `_bash_cmd`.
- The `[EXEC]` display label appears in two contexts: (1) as a tag for
  `Monitor` tool calls, and (2) as a hardcoded display-layer label for the
  `bash_cmd` field — rendered for ALL Bash and PowerShell tool calls regardless of tag,
  independently of the tag line.
- `[WARN]` is a display-layer label (like `[EXEC]` for bash_cmd), not a
  `_tool_tag` value. It renders from the `warn_msg` JSONL field, which is
  set server-side by `dispatchObservability`.

---

## 4. WMS Event Fields

WMS synthetic events (`WMSStatusChange`, `WMSFocusChange`) are posted directly
by `HookObserver` (in `wms-mcp`) rather than by the hook client. They follow
the same JSONL wire format but have a distinct `hook_event_name` and carry
additional WMS-specific fields.

### 4.1 WMS Entity Types

The entity model uses a two-level hierarchy.

| Constant | String value | Description |
|----------|-------------|-------------|
| `EntityOutcome` | `"outcome"` | Top-level initiative or goal |
| `EntityWorkUnit` | `"workunit"` | Atomic agent-level assignment under an outcome |
| `EntityInterval` | `"interval"` | Tag-target type for a `wms_intervals` row |

### 4.2 WMS Status Strings

Both Outcome and WorkUnit share the same status set:

| Status | Description |
|--------|-------------|
| `pending` | Initial state — not yet started |
| `active` | Work is in progress |
| `review` | Work complete, awaiting review |
| `done` | Terminal — work finished |
| `blocked` | Progress blocked by external dependency |
| `on_hold` | Paused — not stuck on a dependency, just not being worked right now. Set by a human choosing to pause, or by the nightly `wms review-sweep` timer parking a stale `review`-state WorkUnit or idle Outcome (§4.8). The two are distinguished by the entity's latest `field='status'` `wms_journal` row's `agent_id`: `wms-review-sweep` means the sweep parked it and it is eligible for later automatic abandonment; anything else means a human parked it and it is never touched by the sweep, at any age. |
| `abandoned` | Terminal — work was dropped, not finished. A second terminal status alongside `done`, not a `resolution` tag on it. |

### 4.3 Valid State Transitions

Only the transitions listed here are permitted by the engine. Illegal
transitions are rejected with an error. Both entity types share identical
transition rules.

**Outcome and WorkUnit:** `pending→active`, `pending→blocked`,
`active→review`, `active→blocked`, `active→done`,
`review→active`, `review→done`, `review→blocked`,
`blocked→pending`, `blocked→active`, `blocked→review`, `blocked→done`

**`on_hold`** mirrors `blocked`'s position in the graph — reachable from
`pending`/`active`/`review`/`blocked`, and returns to each of those:
`pending→on_hold`, `active→on_hold`, `review→on_hold`, `blocked→on_hold`,
`on_hold→pending`, `on_hold→active`, `on_hold→review`, `on_hold→blocked`.

**`abandoned`** is terminal and reachable one-way from every non-terminal
status: `pending→abandoned`, `active→abandoned`, `review→abandoned`,
`blocked→abandoned`, `on_hold→abandoned`. There is no `done→abandoned` or
`on_hold→done` edge, and no exit from `abandoned` — same as `done` today.

**`done→review`** is the sole reopen edge — the only way back out of a
terminal status. It reuses `review`'s existing exits (`active`, `done`,
`blocked`) rather than duplicating them as separate `done→*` edges.
Creating a WorkUnit under a `done` or `abandoned` Outcome is rejected with
a message pointing at this edge — the Outcome must be reopened
deliberately, not extended silently.

**Removed in the WMS hygiene kit (R1):** the engine no longer transitions
an Outcome to `done` on its own — not when every WorkUnit under it
finishes, and not when every child Outcome under it finishes. Closing an
Outcome is a session-based "reason, recommend, ask" step (see
`session-protocol.md` Step 9) or a deliberate `teamster wms close`/`wms
gc` action, never an automatic side effect of a WorkUnit or child Outcome
reaching `done`.

Parentage can also be set or changed after creation with
`mcp__wms__wms_addOutcomeParent` (parentID, childID) and
`mcp__wms__wms_removeOutcomeParent` — used to reparent an Outcome under a
larger initiative once one is recognized (rather than only at creation via
`parentOutcomeIDs`), and for error recovery when an Outcome was created
with the wrong parent or as an accidental duplicate.

### 4.4 WMS Synthetic Event Fields

These fields appear only on `WMSStatusChange` and `WMSFocusChange` records.

| Field | Type | Description | Stability |
|-------|------|-------------|-----------|
| `wms_entity_type` | string | One of `outcome`, `workunit` | stable |
| `wms_entity_id` | string | The entity's ID string | stable |
| `wms_old_status` | string | Status before the transition | stable |
| `wms_new_status` | string | Status after the transition | stable |

`WMSFocusChange` records carry `_focus` (section 2) but no `wms_*` fields.

### 4.5 Terminal States

The `IsTerminal` predicate determines whether a `DONE` tag is emitted instead
of `TASK` for a status change event.

| Entity | Terminal statuses |
|--------|-------------------|
| outcome | `done`, `abandoned` |
| workunit | `done`, `abandoned` |

### 4.6 Typed Relations (`outcome_relations`)

Distinct from the Outcome-DAG parent/child edges in §4.3: a **relation**
records *why* new work exists relative to **prior delivered work** — not a
decomposition edge, a correction edge. Every relation carries a `kind` drawn
from `relation_kinds`, a seeded (not code-enum) vocabulary, so a new kind is
a migration, not a schema change.

**The vocabulary split this closes.** "Rework" now means exactly one thing
system-wide:

| Term | Means | Axis | Taxed? |
|---|---|---|---|
| **Iteration** | Correction *before* delivery — the build→test→fix loop within a WorkUnit | `phase` (interval column, value `iterate`) | No — the ordinary cost of doing the work |
| **Rework** | Correction *after* delivery — a new effort because shipped work was wrong | `outcome_relations` (this section) | Yes, for taxable kinds |

**The eight relation kinds** (`relation_kinds` table — `taxable`, `miss_class`,
and `lineage` are per-kind properties read by the cost-rollup build pass, not
per-edge choices):

| Kind | Taxable | `miss_class` | Lineage | Meaning |
|---|---|---|---|---|
| `remediates` | yes | `code` | yes | Fixes a defect in delivered work — it did not do what it was specified to do. |
| `addresses-limitation` | yes | `design` | yes | Removes an unintended functional constraint — the work did what was asked, but the result couldn't be used as needed. |
| `fulfills-realization` | yes | `spec` | yes | Supplies a requirement the delivered work should have had but nobody identified at the time. |
| `reverts` | yes | `code` | yes | Undoes delivered work because shipping it was itself the error. |
| `supersedes` | no | — | yes | Replaces delivered work because requirements, scale, or environment changed — the prior work was right for its time. |
| `follows-up-on` | no | — | yes | A planned continuation of delivered work that was complete and correct. |
| `discovered-during` | no | — | no | Work surfaced while doing the target, but not a correction of it — provenance only. |
| `duplicate-of` | no | — | no | The same work tracked twice — an intake error; flags a merge candidate. |

The **taxed set** is `remediates`, `addresses-limitation`,
`fulfills-realization`, `reverts` — everything else records a relationship
without charging for it. `lineage=0` kinds (`discovered-during`,
`duplicate-of`) are excluded from cycle checking and transitive closure —
they describe circumstance, not derivation.

**Direction.** `from` is the new work, `to` is the prior work — read as a
sentence: "`from` **remediates** `to`." `to_type='external'` marks an
antecedent not tracked in WMS (pre-WMS code, work never given its own
Outcome); `to_id` is then free text rather than an entity ID.

**MCP surface** (`internal/mcp/wms/`): `wms_addRelation` (record an edge at
intake — `kind`, `fromType`/`fromID`, `toType`/`toID`, optional `note`),
`wms_removeRelation` (hard delete by identity), `wms_listRelations`
(`entityType`, `entityID`, optional `direction` — `from`/`to`/`both` — and
`kind`), `wms_listRelationKinds` (no args — returns `kind`, `taxable`,
`miss_class`, `description`; call this before picking a kind rather than
guessing).

### 4.7 Dispatch Package: WorkUnit Claim and Delivery

The dispatch package adds two `WorkUnit` fields, one new table, and two MCP
tools (`wms_claimWorkUnit`, `wms_deliverResult`) that give an agent a durable,
atomic claim-and-deliver cycle in place of the voluntary `wms_setFocus` +
manual status-update pattern.

**New `WorkUnit` fields:**

| Field | Type | Description |
|-------|------|-------------|
| `brief` | MEDIUMTEXT, nullable | The full dispatch assignment text. Set via `wms_createWorkUnit(brief=...)` at creation, or `UpdateWorkUnitBrief` afterward. Returned only by `wms_claimWorkUnit` and `wms_getWorkUnit` — list tools (`wms_listWorkUnits`, ready-filtered included) omit it to avoid pulling a potentially large value into every list row. |
| `claimed_at` | DATETIME(6), nullable | Timestamp of the WorkUnit's first successful claim. Set atomically by `wms_claimWorkUnit`; `NULL` until claimed. |

**`wms_claimWorkUnit(id)`.** Agent self-assigns a WorkUnit. The claim and any
resulting `pending`→`active` transition happen atomically in one store call.
On success, returns JSON with `brief`, `tags`, `claimed_by`, `claimed_at`, and
`focus_interval` status — the agent's full assignment payload, not just a
confirmation string. The claim state matrix:

| WU state | Claim result |
|---|---|
| `pending` | claim: set owner + `claimed_at`, → `active` |
| `active`, `agent_id` empty | adopt: set owner + `claimed_at`, no status change |
| `active`, owned by caller | idempotent success (safe re-claim after a crash) |
| `active`, owned by another agent | `ErrAlreadyClaimed{Owner}` |
| `review`/`done`/`blocked` | `ErrNotClaimable{Status}` |
| no such id | `ErrNotFound` |

Only the first row is a real status transition — see §2's "write-time
attribution via claim" for why the other four rows fire no `WMSStatusChange`
event and open no focus interval.

**`wms_deliverResult(id, summary, result, artifact_paths?)`.** Agent submits
a deliverable. Inserts an append-only row into `wms_deliverables` (redelivery
is allowed — a reclaimed WorkUnit can deliver again) and transitions the
WorkUnit `active`→`review`. Validates ownership: the caller must be the
WorkUnit's `agent_id`, unless the caller is the lead (no `agent_type`).

**`wms_createWorkUnit`** now accepts an optional `brief` argument, stored at
creation time alongside `title`/`description`/`outcomeID`.

**`wms_deliverables` table.** Append-only deliverable storage — one row per
delivery, not per WorkUnit; redelivery adds a new row rather than overwriting
the prior one.

| Column | Type | Description |
|--------|------|-------------|
| `id` | PK | Auto-increment row id |
| `entity_type` | string | Currently always `workunit` |
| `entity_id` | string | The WorkUnit's ID |
| `agent_id` | string | Caller's `agent_type` (empty for the lead) |
| `session_id` | string | Caller's session id |
| `summary` | TEXT | Headline summary of the result |
| `result` | MEDIUMTEXT | Full deliverable text |
| `artifact_paths` | TEXT, nullable | Newline-separated file paths, if any |
| `created_at` | DATETIME(6) | Row insertion time |

Indexed on `(entity_type, entity_id)` for the `ListDeliverables` read path.

### 4.8 Review sweep (`wms review-sweep`, agent id `wms-review-sweep`)

The nightly `teamster-wms-review-sweep.timer` (03:00, config-gated — see
`architecture.md`'s Configuration table) runs `teamster wms review-sweep`,
a store-level command that bypasses the WMS engine entirely — the same
family as `wms_gc.go` (agent id `wms-gc`) and `wms_close.go` (agent id
`wms-close (<user>)`). It closes WorkUnits and Outcomes nobody has looked
at in a long time, deliberately and reversibly first, in two stages:

**Sweep Stage 1 — park (`→ on_hold`).** A WorkUnit sitting in `review`, or
an Outcome with no live WorkUnit or child Outcome under it (`isLive`: not
terminal, and not itself a sweep-parked `on_hold`), idle past
`ReviewSweep.OlderThan` (default 168h/7 days):

| Rule id | Fires on | Disposition |
|---|---|---|
| `wu-review-undelivered` | Idle `review` WorkUnit, no `wms_deliverables` row | `status → on_hold` |
| `wu-review-delivered` | Idle `review` WorkUnit, has a `wms_deliverables` row | `status → done`, `resolution:swept-unreviewed` (never detours through `on_hold` — `done` is already reversible via `done → review`) |
| `wu-review-skipped` | A `wu-review-*` candidate no longer satisfies the candidacy check when the sweep gets to it (someone acted on it between the list and the write) | no status change; `field='sweep_evaluated', new_value='skipped'` |
| `outcome-idle` | Idle Outcome, no live direct child, and a full downward descendant-safety walk finds no live descendant Outcome or WorkUnit anywhere in its subtree (a terminal Outcome can still be hiding a live descendant under it — the walk exists for exactly that case) | `status → on_hold` (never `done` — nothing in WMS gives the sweep positive evidence an Outcome, as opposed to a delivered WorkUnit, actually finished) |
| `outcome-idle-skipped` | The Outcome candidate no longer qualifies at write time, or the walk finds a live/human-parked descendant, or the walk itself can't finish (its own operation-budget backstop or a store error) | no status change; `field='sweep_evaluated', new_value='skipped'` |

**Sweep Stage 2 — abandon (`on_hold → abandoned`), a second and
independent threshold.** An entity **the sweep itself parked** — never one
a human parked, at any idle duration — sitting in `on_hold` with no
journal, interval, or deliverable activity from anyone but the sweep since
the parking row's own timestamp, for `ReviewSweep.AbandonAfter` (default
720h/30 days) more:

| Rule id | Fires on | Disposition |
|---|---|---|
| `wu-onhold-abandon` | Sweep-parked WorkUnit, untouched past `AbandonAfter` | `status → abandoned` |
| `outcome-onhold-abandon` | Sweep-parked Outcome, untouched past `AbandonAfter`, interlock and descendant-safety walk re-verified clean at this later point in time | `status → abandoned` |
| `onhold-evaluated-skipped` | A sweep-parked entity no longer a Stage-2 candidate at disposition time, or (Outcomes only) the re-verified walk finds a live/human-parked descendant or can't finish | no status change; `field='sweep_evaluated', new_value='skipped'` |

Minimum total silence before anything irreversible: 168h + 720h = 37 days,
and only ever on an entity the sweep itself flagged — `abandoned` remains
a strict one-way status (§4.3) with no reopen edge; recovering a
wrongly-abandoned entity is a manual database fix, not an MCP call.

**The `agent_id` discriminator is load-bearing, not just an audit trail.**
Every write this command makes — status changes and skip records alike —
journals through `wms.RecordMutation` with `agent_id = "wms-review-sweep"`
(a positive match, never a not-empty test — `wms-gc` and
`wms-close (<user>)` also write non-empty, non-sweep `agent_id` values, and
treating "not empty" as "the sweep did this" would wrongly exempt their
closes from the interlock too). The Stage-1 interlock, the descendant-safety
walk, and every Stage-2 candidacy check all read this same field on an
entity's latest `field='status'` journal row to tell "the sweep parked
this" from "a human parked this."

**`notes` grammar** — the rule id is always the first token, so
`SUBSTRING_INDEX(notes, ' ', 1)` gives a rule-level breakdown of
`wms_journal` with no regex: `<rule-id> (threshold <duration>): <one-clause
entity-specific detail>`. The threshold text is whatever the run's
`--older-than`/`--abandon-after` string was — on the unattended timer path
(no flags passed) that string comes from `time.Duration.String()` on the
config default, which renders `168h` as `168h0m0s` and `720h` as
`720h0m0s`, not the bare hour count. A real unattended-run row therefore
reads `wu-review-undelivered (threshold 168h0m0s): idle 42d, no deliverable
on file, parked to on_hold` — an operator passing `--older-than=168h` by
hand gets the shorter form back verbatim instead.

**Notification and interval drain.** Each close (not each skip) posts a
`WMSStatusChange` to hookd via a standalone `HookObserver`, under the
fixed identity `AgentName`/`SessionID: "wms-review-sweep"` — never a live
interactive session's id — so the entity-count gauge stays live without a
`hookd` restart; `ReviewSweep.NotifyHookd` / `--no-hookd` disables this per
run. After a run's writes complete, `CloseIntervalsOnTerminalEntities`
drains any open focus interval on an entity the run just made terminal
(`done`/`abandoned`) — Stage 1's `on_hold` parking is not terminal, so a
parked entity's interval, if any, survives until Stage 2 (or a human)
eventually makes it terminal.

**`StatusSummary` gains `OutcomesOnHold`/`WorkUnitsOnHold`, additive, not a
redefinition.** `on_hold` already landed in `OutcomesOpen`/`WorkUnitsOpen`
before this feature (both backends' `GetStatusSummary` bucket every
non-`done`/non-`abandoned` status into `Open`) and still does — the new
fields are a breakdown layered on top, so `Open`'s numeric value does not
change the day Sweep Stage 1 goes live. A caller that wants "genuinely
active work" rather than "everything non-terminal" now needs
`Open − OnHold`, not `Open` alone.

**Config** (`teamster.yaml`'s `review-sweep:` block, env overrides, CLI
flags): see `architecture.md`'s Configuration table for the full key list
and defaults. `ReviewSweep.Enabled` defaults `false` and gates two
independent things, not one: `teamster-install` writes the rendered
`teamster-wms-review-sweep.{service,timer}` files under `$BASEDIR/etc/` on
*every* install or upgrade regardless of `Enabled` (the same pass that
materializes `teamster.yaml` itself), but `lib/installrunner.sh` only
copies those two files into systemd's unit directory and runs `systemctl
enable --now` on the timer when `Enabled` was already `true` in
`teamster.yaml` at that install/upgrade — unlike `teamster-sweep`/
`teamster-backup`, this timer is skipped at the systemd-registration step
entirely, not merely installed-but-unstarted. So flipping `Enabled` from
`false` to `true` on an existing hub needs either an installer re-run or a
manual `sudo install`/`daemon-reload`/`enable --now` of the two
already-staged unit files — a config edit alone does not register anything
with systemd. `ReviewSweep.Confirm` defaults `false` and behaves
differently: once the timer is registered, every run is a dry-run listing
until an operator flips `Confirm` in `teamster.yaml`, which takes effect on
the very next scheduled run with no restart or reinstall, because the
command re-reads config at the start of every run rather than baking the
flag into the unit at install time. **Do not flip `Confirm`
on a pre-existing hub before reviewing its current stale-`review`/idle-Outcome
backlog by hand** — the population this sweep acts on and a one-time legacy
drain's population overlap heavily, and Stage 1 parks are visible and
reversible but still worth a first look before automating.

### 4.9 Outcome cost tables: additive vs per-anchor

**Normative rule.** Keywords MUST, MUST NOT and MAY are used as in RFC 2119.

1. Outcome dollars are carried only by `token_ledger`, `cost_rollup` and
   `outcome_cost_rollup`, all additive. `outcome_closure` carries no dollars.
   An inclusive figure is `outcome_cost_rollup` joined to `outcome_closure`.
   A query, panel or report MUST NOT apply `SUM` (or `AVG`, or any other
   aggregate of dollars or tokens) to `outcome_cost_rollup` joined to
   `outcome_closure` unless the join has one of four shapes, whatever else
   the query groups or filters by:
   - **anchored**: a top-level conjunct binds the closure to one anchor,
     `outcome_closure.anchor = <one value>`;
   - **decomposed table**: a per-anchor listing grouped by
     `outcome_closure.anchor` that shows own spend (rule 2) beside the
     inclusive figure and does not total the inclusive column (rule 3);
   - **per-anchor bars**: the same per-anchor listing drawn as bars, one
     bar per anchor, under the conditions of rule 3;
   - **set-consumed**: the closure is consumed only as a set, via
     `IN (SELECT node ...)` or `EXISTS`, or via a derived table or CTE
     that selects `DISTINCT` over `outcome_closure.node` (or groups by
     `node` alone, which is the same set) and projects no other closure
     column, with the following limits. The derived table MAY
     filter on closure columns (for example `pure_dag = 1`) as long as it
     does not project them. It MAY also project a column of another table
     only as a bucketing dimension, under all of the following conditions;
     a set that fails any of them is not set-consumed.

     - *What a bucketing dimension is.* A dimension of the admitting
       taxable edge: the (remediator, target) relation through which the
       node entered the taxable set T. That is `relation_kinds.kind`,
       `relation_kinds.miss_class`, `outcome_relations.to_type` and
       `outcome_relations.to_id`. Nothing else is one. A WorkUnit id joined
       one-to-many to the node, for example, is not: grouping by it makes
       every bucket the parent node's entire own spend, and the buckets sum
       to a multiple of the tax. R10 licenses class and kind membership,
       and the other dimensions listed belong to the same admitting edge;
       another dimension needs an amendment to this section backed by a
       counterexample.
     - *Grouping.* Every such column MUST appear in the `GROUP BY` of every
       scope that consumes the set (joins it to dollars), named by its
       output name. `GROUP BY 1` (positional) and a consumer that re-aliases
       the key fail closed: they do not count as grouping.
     - *No re-aggregation.* The buckets MUST NOT be reduced across rows by
       the consumer: no sum reducer or total, no pie chart (which presents
       buckets as a partition of a total and hides the surplus), no total
       legend calculation, no stacking, no table footer sum, no `GROUP BY
       ... WITH ROLLUP` or `ROLLUP(...)` (its super-aggregate row is the
       total), and no Grafana `transformations` entry that reduces, groups
       or accumulates rows (rule 3 lists the ones the lint flags). Each
       bucket is correct; the surplus that R10 licenses is safe only while
       the buckets stay bars.
     - *Limit of the gate.* The dashboard SQL lint checks that the
       `GROUP BY` of each scope that joins the set names each projected
       column as a whole item. It does not resolve qualifiers, so a
       same-named column of another table (`z.bh` for the set's `bh`)
       passes as the set's column. It does not see a sum taken one derived
       table or CTE level outside the scope that joins the set, and it
       cannot verify that the column is a bucketing dimension under the
       definition above. These are the obligation of the author and of the
       reviewer.

     A projected column that is not grouped by (a `to_id`, a `bucket_hour`
     or any timestamp) is a fan-out. This concerns a column projected into
     the set. Grouping the consuming scope by the dollars table's own
     `bucket_hour`, with a set that projects `node` alone, is legal, and is
     how a fleet rework-tax time series is built.

     `IN (SELECT ...)` and `EXISTS` need no further condition: they have
     set semantics, so duplicate rows produced by a fan-out join inside the
     subquery are discarded by the `IN` or `EXISTS` evaluation itself. A
     derived table or CTE has no such protection, because its rows are
     joined to the dollars as they are.

     Why. `DISTINCT` over (`node`, extra column) keeps one row per pair, so
     a node with several values of the extra column survives once per value
     and the join to dollars counts its spend once per value in a single
     figure. For example `SELECT DISTINCT c.node, r.to_id FROM
     outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor`,
     joined to `outcome_cost_rollup` and summed without grouping by `to_id`,
     counts a node once per relation row: this is the fan-in of §4.9.3,
     and it inflates the tax. The same holds for a timestamp or any other
     multi-valued column, and for any closure column other than `node`
     (`anchor`, `depth`, `pure_dag`, `dag_depth`, `any_rework`,
     `rework_hops`, `c.*`), whose values differ for the same node under
     different anchors. A projection of the closure that is not `DISTINCT`
     fans out the same way.

     An exception to this rule is a correctness change, not a convenience.
     The hazard has returned through its own safeguards more than once, and
     twice in the same shape: a correct result set wrongly re-summed by its
     consumer. An exemption MUST come with a counterexample showing that the
     shape it admits cannot fan out, and the rule concerns the presentation
     of a figure as much as the SQL that produces it.

   A join restricted to the self row (`c.depth = 0`) adds no node and is
   additive. Aggregates that do not add up dollars or tokens, such as
   `COUNT(DISTINCT node)` or `MAX(depth)`, are not covered by this rule.
   Any query over `outcome_cost_rollup` that never references
   `outcome_closure` is additive and unrestricted.
2. Own spend of an Outcome is its `outcome_cost_rollup` rows; in a closure
   join, the self row (`c.depth = 0`, always qualified by the closure
   alias). `c.node = c.anchor` selects the same row, but `c.depth = 0` is
   the form the dashboard SQL lint recognises as own spend. Own spend is
   additive across Outcomes.
3. An inclusive figure for an anchor is valid only when bound to that
   single anchor. A per-anchor listing MAY show one inclusive figure per
   anchor, and MUST NOT total them: a table footer sum, a `GROUP BY ...
   WITH ROLLUP` (or `ROLLUP(...)`) whose super-aggregate row is the total,
   and a totalling transformation all total them. `anchor IN (...)` with
   more than one value is not anchored. Such a listing MAY bucket by
   `anchor` and be drawn as bars (operator ruling R15, 2026-11-01): an
   un-totalled, un-stacked barchart or bargauge grouped by
   `outcome_closure.anchor` alone (no other `GROUP BY` key), one bar per
   anchor and each bar that anchor's inclusive figure. The query MUST NOT
   join a table that gives a node more than one row (a WorkUnit table, for
   example), since each bar would then count that node's spend once per
   row. The bars MUST NOT be presented through anything that re-aggregates
   them: a total, a `ROLLUP` row, a legend sum, stacking, a pie chart, a
   stat or gauge reducing the rows, or a Grafana `transformations` entry that
   reduces, groups or accumulates rows. Why: the bars overlap whenever one
   anchor's closure contains another anchor, as when a remediator sits
   inside another remediator's subtree or a parent is listed beside its
   child, so the same node's spend stands under every anchor that reaches
   it. The figure on each bar is valid and their sum is not. This is
   the principle of rule 7 (R10) applied to anchors: the bars MAY sum to more
   than any total, and that is safe only while they stay bars. The dashboard
   SQL lint admits this shape as the named exemption `anchor-bucket`. The
   transformations it flags are `reduce`, `groupingToMatrix`, `groupBy` and
   `groupToNestedTable` with an aggregation, `timeSeriesTable` with a
   summarising statistic, and `calculateField` in `reduceRow`,
   `cumulativeFunctions` or `windowFunctions` mode. Any other transformation
   that reduces, groups or accumulates rows is forbidden all the same. The
   lint does not examine a join that gives a node more than one row under
   a single anchor bar, and it does not resolve qualifiers: a column named
   `anchor` from a subquery or another table passes as the closure's
   `anchor`. Nor does it inspect `fieldConfig.overrides`, so stacking or a
   reducer set per field through an override passes. These are the
   obligation of the author and of the reviewer.
4. A fleet-wide or multi-Outcome figure of Outcome spend MUST be read from
   `outcome_cost_rollup` (or `cost_rollup`), or from a set-consumed join
   under rule 5.
5. The rework tax over more than one Outcome is the sum of
   `outcome_cost_rollup.cost_usd` over the taxable node set T (§4.9.3): the
   `DISTINCT` set of nodes with `pure_dag = 1` under some remediator anchor.
   It MUST NOT be a sum of per-anchor figures (such as a sum of Q1′ rework
   figures), and it MUST NOT exclude a remediator's descendants.
6. `depth` is distance, for display and for the recursion cap, and MUST NOT
   be used to classify rework. `rework_hops` classifies it: `1` is direct
   rework and `>= 2` is transitive. `pure_dag` selects an anchor's
   decomposition subtree and `any_rework` marks a node as rework for an
   anchor. A row with both `pure_dag = 1` and `any_rework = 1` is booked as
   rework in a per-anchor partition (any-path taint, operator ruling R6; see
   the recorded decisions below).
7. Per-class and per-kind rework bars (Q4′) count a node once in each class
   (or kind) it is taxable under (operator ruling R10; for one remediator
   carrying edges of two classes, design §6.4), and so MAY sum to more than
   the rework tax. That is correct, not a double-count, and a consumer MUST
   NOT "fix" it.

**Source.** The contract originates in the design package
`WP3-relations-reporting.md` (§5.1, §5.3, §6.1, §6.2, §6.4, §8.2), which is
not in this repository; quoted passages below are from it, quoted rather
than paraphrased on purpose. Four points depart from or extend the design
package by operator ruling of 2026-10-31: the rework tax includes a
remediator's subtree (R1); a mixed-path node is rework, any-path taint (R6);
a node taxable under two classes is counted in each class bar (R10); and the
closure holds no dollars (R2). The reference consumer of the original
design is the stage-2 `outcome-true-cost.json` dashboard:
`git show 9d69810:skel/etc/grafana/dashboards/outcome-true-cost.json`.

**State of the schema.** `outcome_closure` exists from MySQL schema v80
(SQLite v79). The same migration renames the earlier dollars-carrying table
`outcome_true_cost_rollup` to `archived_v3_outcome_true_cost_rollup` and a
later migration (planned as v81) is to drop it. In the interval the renamed
table is still in the schema, is no longer built, and is not granted to
Grafana. It is summable and wrong to sum: a consumer MUST NOT read it.

#### 4.9.1 Which outcome cost tables are additive

| Table | Additive across rows? | What a row is |
|---|---|---|
| `token_ledger` | Yes | One priced message. |
| `cost_rollup` | Yes | Attributed cost per (hour, `entity_type`, `entity_id`, agent, model). Each message is attributed to its most specific covering entity (§7.2), so an Outcome's WorkUnit cost is in the WorkUnit's row, not also in the Outcome's. |
| `outcome_cost_rollup` | Yes | `cost_rollup` regrouped by Outcome: `source_type='direct'` (cost attributed to the Outcome itself) and `source_type='workunit'` (a WorkUnit's cost, keyed to the WorkUnit's Outcome). Each `cost_rollup` row lands in exactly one row. **No child-Outcome rows.** |
| `outcome_closure` | n/a, no dollars | One row per (anchor, node) reachable from the anchor through the Outcome DAG and taxable relations. The join key for every inclusive read. |

The design package's own account of why inclusive cost must not live in the
additive table (§5.1): "`outcome_cost_rollup` keeps its exact meaning
permanently, zero panel edits, and true cost gets new panels that can be
titled honestly from day one." The inclusive figure is therefore computed at
read time from `outcome_closure` and `outcome_cost_rollup`, so that exactly
one table of Outcome dollars exists, and it is additive.

#### 4.9.2 Reading a row of `outcome_closure`

`BuildOutcomeClosure` (`internal/store/mysql/allocation.go`, with a SQLite
twin) rebuilds the table by `AtomicReplace` on every rollup pass. For each
Outcome (the anchor) it walks the Outcome DAG (`outcome_edges`, parent to
child, transitively) and the taxable `outcome_relations` edges (§4.6,
backwards from the reworked Outcome to its remediator), and writes one row
per node reached. A node reachable by several paths (a diamond) is one row.
The walk stops at 20 hops: a node further than 20 hops from an anchor is
absent from that anchor's closure.

| Column | Meaning |
|---|---|
| `anchor` | The Outcome whose inclusive view this row belongs to. |
| `node` | An Outcome reachable from the anchor; the anchor itself on the self row. |
| `depth` | The minimum over all paths of total hops, DAG and rework hops alike. `0` only on the self row. Display and the recursion cap only. |
| `pure_dag` | `1` when some path from the anchor to the node uses `outcome_edges` hops only, that is, the node is in the anchor's decomposition subtree. `1` on the self row. |
| `dag_depth` | The minimum number of hops over pure-DAG paths; `NULL` when `pure_dag = 0`. |
| `any_rework` | `1` when some path crosses at least one taxable `outcome_relations` edge. |
| `rework_hops` | The minimum number of taxable edges over such paths; `0` when `any_rework = 0`. |

Invariants of every row: `node = anchor` if and only if `depth = 0`, and
that self row has `pure_dag = 1`, `dag_depth = 0`, `any_rework = 0`;
`pure_dag = 1` if and only if `dag_depth` is not `NULL`, and then
`depth <= dag_depth`; `any_rework = 1` if and only if `rework_hops > 0`;
`any_rework = 0` implies `depth = dag_depth`; at least one of `pure_dag` and
`any_rework` is `1`.

`pure_dag` and `any_rework` are independent path properties and can both be
`1` in one row: a node that is a child of a remediator R and also of a
descendant Y of the anchor X is both X's decomposition descendant and inside
a remediated subtree. The closure carries no relation kind and no miss
class. Those are properties of a remediator's own taxable edges
(`outcome_relations`), not of the hop that reached a node under some anchor,
and they are read from `outcome_relations` at query time (§4.9.3).

`depth` and `rework_hops` are independent. For an ancestor P of a reworked
X, X's remediator R is at `depth 2` and `rework_hops 1`, which is direct
rework for P. R's descendants are tainted too, since taint is inherited down
the DAG walk: they have the same `rework_hops` as R and a greater `depth`.
Their `pure_dag` under P and X is `0` when every path to them crosses a
rework hop; it is `1` as well (a mixed row) when another path reaches them
through DAG hops only.

For a drill-down, a three-way label can be derived at read time:
`CASE WHEN depth = 0 THEN 'self' WHEN any_rework = 0 THEN 'descendant' WHEN
pure_dag = 0 THEN 'rework' ELSE 'both' END`. It is an expression, not a
column, so that it cannot drift from the facts.

Worked example (`A -> B -> C` in `outcome_edges`, own spend A=1, B=20,
C=300, constructed). Every row has `any_rework = 0`:

| anchor | rows (`node`, `depth`, `pure_dag`) |
|---|---|
| A | A 0, 1; B 1, 1; C 2, 1 |
| B | B 0, 1; C 1, 1 |
| C | C 0, 1 |

Joined to `outcome_cost_rollup` and anchored, the inclusive figures are
A=321, B=320, C=300. The same join with no anchor predicate sums to 941
against a real total of 321. That is the non-additivity demonstration: it
is a property of the query, not of a stored table. The primary key
`(anchor, node)` guarantees one row per node within an anchor only; across
anchors, the set reduction of rule 1 is the guard. A parent with no own
spend and a single child reads the same inclusive figure as that child; both
are correct, which is why a flat list of anchors with no own-spend column is
not safe to total.

#### 4.9.3 Rework: the taxable node set

Rework (§4.6) is added to a closure by following taxable `outcome_relations`
edges backwards from every node already in it: if R remediates X, R is in
X's closure; if P is an ancestor of X, R is in P's closure too. R's own
descendants are in the closure of each of those anchors, tainted. R's
dollars therefore appear under every such anchor. That repetition is why
per-anchor rework figures are unsafe to total across anchors, and why the
rework tax is a set.

**Definitions.**

- Remediators M: the distinct `from_id` of `outcome_relations` rows whose
  `from_type` is `outcome` and whose kind is taxable (`relation_kinds.taxable
  = 1`).
- Taxable node set T: the distinct `node` of `outcome_closure` rows whose
  `anchor` is in M and whose `pure_dag` is `1`, that is, the union of the
  remediators' decomposition subtrees. A node reached from a remediator only
  through a rework hop has `pure_dag = 0` there. It is itself a remediator
  and enters T through its own anchor.
- Rework tax: the sum of own spend (`outcome_cost_rollup`) over T.
- Taxable (node, class) set TC: the distinct pairs (`node`, `miss_class`)
  with `node` in the `pure_dag = 1` subtree of a remediator that carries a
  taxable edge of that class; TK is the same for `relation_kind`. A bar for
  a class is the sum of own spend over the nodes paired with that class.

A remediator is in T only if it has a row in `outcomes`, because closure
anchors are the rows of `outcomes`. A remediator whose id has no `outcomes`
row has no anchor, so its `outcome_cost_rollup` spend is outside the tax and
the class and kind bars; the earlier own-spend definition counted it. That is
the same class of gap as spend attributed to an Outcome that does not exist
(`rollup-orphan-id-spend-gap`), and is tracked there.

A node in two remediators' subtrees, or a remediator inside another
remediator's subtree, is one element of T. No per-anchor inclusive figure
is formed, so none can be summed.

Constructed example. `P -> X` in `outcome_edges`; R remediates X; R has a
child Outcome C. Own spend P=1, X=20, R=300, C=40. The closure of R has C
with `pure_dag = 1`; the closures of X and P have R and C with `pure_dag =
0`, `any_rework = 1`, `rework_hops = 1`. T = {R, C} and the tax is 340.
Anchored at X, `rework_direct` is 340; anchored at P, it is also 340. The
sum of the per-anchor rework figures is 680, twice the tax.

Why T selects `pure_dag = 1` and why the classes are read from each
remediator's own edges: R remediates X (class `code`); D is a child of R; W
remediates D (class `design`); Wc is a child of W. The `code` bar is
own(R) + own(D) and the `design` bar is own(W) + own(Wc); the tax counts
R, D, W and Wc once each. In the closure of R, W and Wc are reached through
a rework hop (`pure_dag = 0`), so they are not in R's subtree and do not
land in the `code` bar. They are in W's subtree, which is where the `design`
bar counts them.

**The sanctioned rework-tax figure** (Q2′), a set-consumed join:

```sql
WITH remediators AS (
  SELECT DISTINCT r.from_id AS outcome_id
    FROM outcome_relations r JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
   WHERE r.from_type = 'outcome'
),
taxable_nodes AS (                       -- a SET: DISTINCT is load-bearing
  SELECT DISTINCT c.node
    FROM outcome_closure c JOIN remediators m ON m.outcome_id = c.anchor
   WHERE c.pure_dag = 1
),
tax AS (
  SELECT COALESCE(SUM(ocr.cost_usd), 0) AS c
    FROM outcome_cost_rollup ocr JOIN taxable_nodes t ON t.node = ocr.outcome_id
   WHERE ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
),
tot AS (
  SELECT COALESCE(SUM(cost_usd), 0) AS c FROM cost_facts
   WHERE timestamp BETWEEN $__timeFrom() AND $__timeTo()
)
SELECT ROUND(tax.c, 2) AS rework_tax_usd, ROUND(tot.c, 2) AS total_spend_usd,
       ROUND(100 * tax.c / NULLIF(tot.c, 0), 3) AS pct_of_all_spend
FROM tax, tot;
```

The design's notes on the tax carry over: "**Two denominators exist. Publish
one and name it.**" (`cost_facts`: share of all spend;
`SUM(outcome_cost_rollup.cost_usd)`: share of delivered work.) The residual
for `to_type='external'` targets (design §6.3, Q3′) is the same construction
with `r.to_type = 'external'` selecting the remediators.

**Superseded definition.** Design §6.2 computed the tax over the
remediators' own `outcome_cost_rollup` rows only, and so left out a
decomposed remediator's child Outcomes. It is superseded by an operator
ruling R1, 2026-10-31 (a remediator's subtree counts toward the tax); Q2′
above is the special case of §6.2 when no remediator has a child. §6.2's
reasons for the `DISTINCT` stand, in its words: "DISTINCT is load-bearing.
An outcome that remediates three originals is ONE piece of remediation
spend, not three." The failure that motivates it was measured (design §8.2):
a remediation outcome pointing at two originals, joined directly, gave
$4.50 against $2.25 for the distinct set, "the single most likely way this
report ships broken."

**Miss class and relation kind.** The split of the tax by `miss_class` (and
by `relation_kind`) is also a set-consumed join (Q4′), over the set TC of
(`node`, class) pairs:

```sql
WITH taxable_class AS (                  -- a SET of (node, class) pairs
  SELECT DISTINCT c.node, k.miss_class
    FROM outcome_closure c
    JOIN outcome_relations r ON r.from_type = 'outcome' AND r.from_id = c.anchor
    JOIN relation_kinds k    ON k.kind = r.kind AND k.taxable = 1
   WHERE c.pure_dag = 1
)
SELECT tc.miss_class, ROUND(SUM(ocr.cost_usd), 2) AS cost_usd
  FROM taxable_class tc JOIN outcome_cost_rollup ocr ON ocr.outcome_id = tc.node
 WHERE ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
 GROUP BY tc.miss_class;
```

For `relation_kind`, select `k.kind` in place of `k.miss_class`.

A node is counted once per class (and once per kind). A node whose
remediators carry taxable edges of two classes is in both buckets. Design
§6.4: "an outcome with taxable edges of both classes is counted in each.
Unlike Q2 the DISTINCT cannot save you here, because the row is genuinely in
both buckets." That sentence covers one remediator carrying edges of two
classes. Before R1 it was the only way a node could be taxable under two
classes. Since a remediator's subtree counts, a node can also sit in the
subtrees of two different remediators of different classes, and the operator
ruled (R10) that it is counted in each class bar. So the class bars and the
kind bars MAY sum to more than the rework tax. Examples (constructed):
(i) W remediates D1 (`remediates`, class `code`) and D2
(`addresses-limitation`, class `design`); W's own spend is $300. The tax is
300, the `code` bar is 300, the `design` bar is 300, and the bars sum to 600.
(ii) D is a child of both R (class `code`) and R2 (class `design`); D's own
spend is $50. D is in T once, and contributes $50 to the `code` bar and $50
to the `design` bar. In both cases the result is correct, not a
double-count, and a consumer MUST NOT "fix" it.

The behaviours of R1, R6 and R10 are specified by fixtures, not by live
data. A data set may not exercise them (no decomposed remediator, no node
under two classes), in which case a figure computed under them agrees with
the figure computed without them. That agreement is neither required nor
evidence that the rule is unnecessary. A
panel showing the bars MUST be titled "cost of outcomes carrying each miss
class" (or kind), not "cost split by miss class", and MUST say that the bars
need not sum to the tax. That the bars equal the tax on a given data set is
a property of that data (no remediator then carries two classes), not a
guarantee.

**Divergence from design §6.4.** Design §6.4's query joins
`outcome_relations` to `outcome_cost_rollup` with no `DISTINCT`, so a
remediator with several taxable edges of the *same* `miss_class` (or the same
`relation_kind`) is counted once per edge within that bucket. A consumer
MUST count a node once per `miss_class` and once per `relation_kind`, by
deduplicating (`node`, class or kind) pairs before joining to
`outcome_cost_rollup`. Minimal demonstration: R remediates X1 and X2 and
reverts X3 (all class `code`), R's own spend $300. The §6.4 form reports
`code` = 900; the deduplicated form reports 300. The §6.4 form returns a
plausible positive number, not an error, so agreement with another figure
on some data set is not evidence that the deduplication is unnecessary; do
not revert it on that basis.

#### 4.9.4 Sanctioned per-anchor read, and rules for consumers

Design §6.1 (Q1, "true cost of ONE Outcome") is the sanctioned inclusive
read, here re-expressed over `outcome_closure` (Q1′). The four buckets
partition the anchor's closure, so they sum to `true_cost_total`.
`WHERE c.anchor = <one>` is part of the query, not an optional filter:

```sql
SELECT
  ROUND(SUM(CASE WHEN c.depth = 0                              THEN ocr.cost_usd ELSE 0 END), 2) AS build_cost,
  ROUND(SUM(CASE WHEN c.depth > 0 AND c.any_rework = 0         THEN ocr.cost_usd ELSE 0 END), 2) AS build_cost_children,
  ROUND(SUM(CASE WHEN c.any_rework = 1 AND c.rework_hops = 1   THEN ocr.cost_usd ELSE 0 END), 2) AS rework_direct,
  ROUND(SUM(CASE WHEN c.any_rework = 1 AND c.rework_hops >= 2  THEN ocr.cost_usd ELSE 0 END), 2) AS rework_transitive,
  ROUND(SUM(ocr.cost_usd), 2)                                                                     AS true_cost_total,
  MAX(c.depth) AS max_depth, MAX(c.rework_hops) AS max_rework_hops
FROM outcome_closure c
JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node
WHERE c.anchor = '$outcome_id'
  AND ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo();
```

The accepted query shapes are Q1′ (anchored), Q2′, Q3′ and Q4′
(set-consumed), a per-anchor listing grouped by `c.anchor` with own spend
beside the inclusive figure (decomposed table), and the same listing drawn
as un-totalled bars (per-anchor bars, rule 3 of §4.9). Under the operator's
any-path-taint ruling (R6), a mixed row (`pure_dag = 1` and `any_rework =
1`) is booked as `rework` here, by the `any_rework = 1` test, so the
buckets partition. `rework_direct` for X includes R's whole decomposition subtree
(`rework_hops = 1` at any `depth`).

1. A fleet or multi-Outcome total of Outcome spend is
   `SUM(outcome_cost_rollup.cost_usd)`. Never an unanchored sum over a
   closure join.
2. A per-Outcome table of inclusive figures MUST show own spend
   (`c.depth = 0`) beside the inclusive figure, so that equal parent and
   child rows are explainable, and MUST NOT total the inclusive column.
   The same listing drawn as per-anchor bars (rule 3 of §4.9) needs no
   own-spend column and is bound by that rule's conditions instead.
3. A rework figure over more than one Outcome comes from §4.9.3 (rule 5),
   never from summing per-anchor rework figures.
4. Denominate in `cost_usd`, never `tokens`; `cost_rollup.tokens` is
   context-window occupancy, "not cost-shaped" (design §9d).
5. A templating variable used as an anchor predicate must not offer an
   "All" position (`includeAll: false`, `multi: false`): "All" turns an
   anchored read into a fleet-wide inclusive sum.
6. A consumer being replaced must be compared against this section before
   the replacement, and a brief that rewrites a consumer must point at this
   section rather than restate it. Design Q1 is "true cost of ONE outcome";
   a brief that restates it as a fleet-wide figure has changed the question.

**History of the inclusive table.** From 3cc7052 (2026-08-16) until schema
v80, where it was renamed `archived_v3_outcome_true_cost_rollup` (see "State
of the schema" above; the archived table is not granted and MUST NOT be
read), inclusive cost was materialised as dollars in `outcome_true_cost_rollup`,
one row per anchor and contributing node, in a shape indistinguishable from
the additive tables. That table is why this section exists: a sum over it
across anchors read as obviously right and was wrong. It was replaced by the
dollar-free `outcome_closure` because the only thing it added over a
read-time join was a summable column. The position stated in
`internal/rollup/rollup.go`'s `entitySpecificity` comment, "ancestor rollup
is a read-time concern", is true again: `outcome_cost_rollup` and
`cost_rollup` attribute each message to the most specific entity and
ancestor rollup happens at read time. The codex-scraper ruling in `a0aaf1f`
(session-identity resolution stays at the scraper; no rollup-side
child-to-parent mapping, because of "double-attribution risk") concerns
session identity, not the Outcome DAG, and names the same hazard: a second
layer that restates spend the first layer already booked.

**Recorded decisions and ambiguities.**

- *Any-path taint (operator ruling R6, 2026-10-31; a reversal).* A node
  reachable from an anchor both as a plain descendant and inside a
  remediator's subtree is `rework` for that anchor. This reverses the
  earlier build-pass guard (`via_rework = 1 AND is_child = 0`, "descendant
  wins"), on which the design's acceptance text and its own SQL disagreed.
  The reason is consistency with T: a node in any remediator's subtree is
  taxable in the fleet-wide figure, and a per-anchor read that classified
  the same node as build would disagree with it. Do not restore the earlier
  guard on the grounds that it was the design's "conservative direction":
  the operator was shown the reversal and chose this. The consequence that
  stays: a node that is a child of a remediator R and also of a descendant
  Y of the anchor X is reported as rework under X even though part of its
  work was build work for Y. The alternative (a node is rework only if every
  path is tainted) was rejected.
- *Historical note: the design never stated that a cross-anchor `SUM` is
  invalid.* Its §5.1 describes a bare `SUM(cost_usd)` that "silently
  becomes true cost" as the hazard of adding `source_type` values to the
  additive table; it does not say the same `SUM` over the separate table is
  wrong. The normative rule at the top of this section supplies it.

---

## 5. Entity Naming Conventions

These conventions govern how agents, teams, and models are referenced in
display strings and in communication between agents.

| Sigil | Form | Example | Rendering |
|-------|------|---------|-----------|
| `@` | `@agent-name` | `@store`, `@engine`, `@alice` | Bold, deterministic color derived from MD5(salt+name) |
| `#` | `#team-name` | `#wms-build`, `#proto-forge` | Bold, deterministic color derived from MD5(salt+name) |
| `<` | `<model-id>` | `<sonnet>`, `<opus>`, `<haiku>` | Dimmed, in base tag color |

Entity colors are derived via `EntityColor(name, salt)`: MD5 of salt+name
produces an RGB triple clamped to 60–210, then the dominant channel is boosted
+40 (cap 230) and the weakest channel is dimmed -30 (floor 40). The salt is
per-session so the same agent name gets consistent color within a session but
may vary across sessions.

The `nameRe` pattern that identifies entities in display text is:
```
([@#][\w-]+|<[\w.-]+>)
```

---

## 6. Inconsistencies and Open Questions

The following were observed during the audit and may warrant future cleanup:

1. **`GREP` tag is dead code.** It appears in `tagColors` (display.go:19) but
   `Grep` maps to `READ` in `TOOL_TAGS` (hook.go:46). The `GREP` color entry
   is unreachable through normal tag assignment. Either `Grep` should be
   reassigned to `GREP`, or the color entry should be removed.

2. **Leading-space tags.** ` ACT`, ` WEB`, and ` ASK` have a leading space as
   part of their tag string. This is functional (map keys match exactly) but
   fragile — a consumer normalizing whitespace would break. The convention is
   not documented anywhere in the codebase. Consider right-padding the others
   instead: `ACT `, `WEB `, `ASK `.

3. **`_session_id` vs `session_id`.** The Go client writes both `session_id`
   (raw Claude Code field) and `_session_id` (enriched copy, normalized to
   `"unknown"`). The Python client and `EnrichRecord` may not write `_session_id`.
   Feed consumers should treat `session_id` as canonical.

4. **`_model` set from two sources.** On `Stop`, `_model` is extracted from
   the session transcript and may override a value already set from
   `settings.json`. Both paths write the same field; the last write wins.
   The transcript value is preferred because it reflects the actual model used.

5. **`host` vs `_host`.** The Python client sends `host` (no underscore); the
   Go client sends `_host`. `EnrichRecord` bridges this by copying `host →
   _host` when `_host` is absent. Downstream consumers should read `_host`
   as the canonical field.

6. **`mcp__wms__listBlockers` and `mcp__wms__listDependents`** have no display
   case in either `ProcessEvent` (hook.go) or `EnrichRecord` (enrich.go). They
   will be emitted with no `_tool_tag` or `_tool_display`. This is likely an
   oversight — they should emit `TASK` tag like the other list operations.

---

## 7. Session Mode and Subagent Attribution

### 7.1 `setMode` signal and `.mode` marker

`mcp__activity__setMode(mode)` is a no-op MCP tool (like the existing activity
tools) whose real work is hook-side. When the hook client sees this call in
`PreToolUse`, it writes a per-session mode marker at
`$TEAMSTER_DEDUP_DIR/<sid[:12]>.mode`. The marker content is exactly `"solo"`
or `"team"`. Only the hook writes this file — skills emit the signal; they do
not write the file directly.

The hook reads the marker once at the top of `ProcessEvent` into `effectiveSolo`:

```
effectiveSolo = true   if marker content == "solo"  (relax all three gates)
              = false  if marker content == "team"   (enforce, beats TEAMSTER_SOLO env)
              = cfg.Solo (from TEAMSTER_SOLO env)    if no marker / stale / garbage
              = false (enforce)                      if neither source set
```

Safety invariant: only an exact `"solo"` value relaxes. Garbage, empty, or
stale content (mtime > 12h TTL) is treated as absent. A corrupt marker cannot
flip a team session to solo.

The marker is refreshed (mtime touched) on every honored read so an active
session never ages past the TTL. It is NOT removed on `Stop` (which fires
per-turn); the TTL is the sole crash-cleanup path.

### 7.2 Cost attribution in subagent mode

The cost allocator in `src/internal/rollup/rollup.go` records a `method`
value in `usage_attribution.method` for every attributed message:

| Method | Meaning |
|--------|---------|
| `temporal_join` | Agent has a direct covering focus interval at message time |
| `temporal_join_lead_fallback` | Agent had no own focus interval; cost inherited from the lead's (`""`) focus in the same session |
| `temporal_join_lead_session_fallback` | Lead had no own focus interval; cost attributed to the entity the session held focus on at that instant under any agent, preferring strategic-tier entities (Outcomes) over a teammate's narrow WorkUnit |
| `transcript_focus_recovery` | Unallocated message re-attributed by the recovery pass using the agent's intended-focus timeline from `.claude` transcripts (most-recent `wms_setFocus` at-or-before message ts, same thread). Reversible; weight stays 1.0 |
| `admin_warmup` | Pre-first-`setFocus` warmup cost re-attributed to the session's resolved Outcome under `phase=admin`. Covers the `[session start, first setFocus)` interval. Provenance in `warmup_evidence`. Reversible via `--unrecover-warmup` |
| `synthesized_outcome` | No-focus session cost re-attributed to an LLM-synthesized Outcome (produced by the orchestrator, consumed by `--synthesize-focus <mapping-file>`). Lower fidelity than `transcript_focus_recovery`. Provenance in `synthesis_evidence`. Reversible via `--unsynthesize` |
| `gap_recovery` | Lead/teammate thread gap attributed to the session's strategic Outcome by inference from other attributed messages in the same session. Provenance in `gap_evidence`. Reversible via `--unrecover-gaps` |
| `brief_directive_recovery` | Focus-less **remote teammate** cost attributed to the exact entity its dispatch brief named — the mandated `wms_setFocus(entityType, entityID)` directive the teammate was told to call first but never did. The remote scraper parses the directive from the teammate's own transcript head and ships it to `/focus-timeline` as a `brief_directive` focus interval; `--recover-directives` resolves it and re-attributes the session's `unallocated`/`sweep_skipped` cost. Deterministic (no LLM, protocol-grounded link), so higher fidelity than `synthesized_outcome`. Provenance in `directive_evidence`. Reversible via `--unrecover-directives` |
| `synthesized_remote_floor` | Remote-orphan session cost attributed by **temporal correlation** — the session had no focus interval, no brief directive, and no accessible transcript, so the hub attributed it to whatever WMS entity concurrent sessions on the same host were focused on. Lowest-fidelity deterministic method (Step 8, after `brief_directive_recovery`). Provenance in `synthesis_evidence` with `mapping_source='temporal_correlation'`. Reversible via `--unsynthesize-remote-floor` |
| `sweep_skipped` | The sweep gave up on attributing the session — either the LLM sweep examined it and found no objective (reason in `synthesis_evidence.evidence_excerpt`) or `--count-orphans` found no local transcript to synthesize from. A "tried, still unallocatable" marker: it always carries `entity_type=''` (it is written off an `unallocated` row without setting an entity). Excluded from future `--count-orphans`. Reclaimable by `brief_directive_recovery` or `synthesized_remote_floor` when a directive or concurrent focus is later found, and re-derived by `--reallocate` — whose clear-set is every entity-less row (`entity_type=''`), so a `sweep_skipped` message whose covering focus was materialized by a later identity backfill is recovered on the next allocate; otherwise re-examine manually if needed |
| `unallocated` | No covering interval found anywhere |

`temporal_join_lead_fallback` fires only when `agentName != ""` (so the lead's
own misses are not re-queried against itself) and only when the agent's own
`focusAt` returned no cover. Named teammates in team mode that have their own
focus intervals land in `temporal_join` and are never re-queried.

`temporal_join_lead_session_fallback` is the symmetric case for the lead itself
(P1a). It fires on an otherwise-unallocated lead message (`agentName == ""`)
when the lead's own `focusAt` missed. The session's covering focus under any
agent is used as the fallback, preferring strategic-tier entities (Outcomes)
over narrow WorkUnits — consistent with the lead's cross-cutting coordination
role. Runs every allocator pass; no transcript dependency. The
`usage_attribution.method` column is `VARCHAR(48)` to accommodate this label's
length.

`transcript_focus_recovery` is written by the standing re-attribution pass
(`--recover-focus` flag on `cmd/rollup`). It reads `wms_setFocus` `tool_use`
blocks from the `.claude` session transcript and re-attributes a
`method='unallocated'` row to the most-recent setFocus at-or-before the
message's timestamp on the same thread (lead thread = `agent_name=""`; optional
teammate→lead chaining mirrors `temporal_join_lead_fallback`). Replaces the
`unallocated` row for the same `message_id` (weight=1.0, never adds a second
row). Reversible: `DELETE FROM usage_attribution WHERE
method='transcript_focus_recovery'` followed by a normal allocate pass restores
the prior state. **Transcript scoping — host and username play different roles**
(`token_ledger.host` + `token_ledger.username`; `username=''` treated as the
current user for legacy rows):

- **host** is a hard filter. A session on a different host (`token_ledger.host
  != cfg.Host`, where `cfg.Host` = `TEAMSTER_HOST` else `os.Hostname()`) is
  **deferred**: the transcript is on another machine and cannot be read here.
  Recovered later by (a) running `--recover-focus` on that host, or (b) a
  future fetch-based pass.
- **username** selects the home this pass reads. A session is local when its
  `token_ledger.username` equals `cfg.User` (where `cfg.User` = `TEAMSTER_USER`
  else `os/user.Current()`) **or is `''`** — the LENIENT rule (`localToUser`):
  unstamped rows on a single-user host are the operator's own,
  and the live backlog is entirely `username=''`, so a strict match would defer
  the whole historical recovery. A local session reads `$HOME/.claude/projects`
  directly. A genuinely different **non-empty** user on the same host is
  **deferred** — its transcript lives in a home this pass does not read; the
  pass makes no speculative `/home/<username>` read (dropped in `959cfae`).

Both defer cases (other host, and same-host different non-empty user) land in
one residual: `RecoverStats.Deferred` / `DeferredMessages`, counted and logged
(`WARN` per distinct `host\x00username` with message count) — no silent swallow.

The residual categories the operator observes: **recovered** (transcript-
based), **admin_warmup** (warmup interval attributed to session Outcome under
`phase=admin`), **synthesized_outcome** (LLM-mapped no-focus sessions),
**sweep_skipped** (LLM examined, no attributable objective),
**unallocated** (no attribution source available), and **deferred** (other
host, or same host with a different non-empty user).
**Provenance:** each recovered row has a corresponding entry in the
`recovery_evidence` table (keyed by `message_id`) recording the
matched setFocus timestamp and entity — so the operator can answer "why is this
$0.16 on outcome X" with the exact transcript signal that placed it there.
Similarly, `warmup_evidence` records the warmup interval bounds
(`warmup_start`, `first_focus_at`) per `admin_warmup` message,
`synthesis_evidence` records the mapping source, confidence level, and
evidence excerpt per `synthesized_outcome` message, `gap_evidence`
records the inferred entity, thread context, and evidence count per
`gap_recovery` message, and `directive_evidence` records the brief-named
entity per `brief_directive_recovery` message.

**Brief-directive recovery (focus-less remote teammates).** A teammate
dispatched by a lead receives a `teammate-message` brief whose first
instruction is the protocol-mandated `wms_setFocus(entityType, entityID, …)`
directive (see the bootstrap skill, §"Write the technical brief"). A teammate
that does work but never actually calls `wms_setFocus` produces a focus-less
session; on a **remote** host the hub can't read its transcript, so its cost
would stay `unallocated` forever (`--recover-focus`/`--recover-warmup` defer it,
and the LLM sweep — also host-local — marks it `sweep_skipped`). The remote
`token-scraper` closes this gap deterministically: when a session has **no**
real `setFocus` but its brief carries the directive, the scraper parses the
named entity from its own transcript head and POSTs it to `/focus-timeline`
with `directive: true`. The hub writes it as a `kind='focus'` interval with
`identity_source='brief_directive'`, **subordinate** to any real focus (it is
inserted only when the session+agent has no focus interval of any source, and
the allocator's `focusAt`/`focusInSession` and `--recover-warmup`'s DB-interval
reader all **exclude** `brief_directive`, so a real `setFocus` always wins).
`rollup --recover-directives` then resolves the directive's named entity
(skipping a dangling entity) and re-attributes the whole session's
`unallocated`/`sweep_skipped` cost to it with method
`brief_directive_recovery`. It needs no transcript and is host-neutral, so it
runs on the hub for remote sessions. Reversible via `--unrecover-directives`
(deletes the attribution + `directive_evidence`; the durable `brief_directive`
interval is retained as provenance, and a follow-up allocate leaves the rows
`unallocated` because the allocator never consults directive intervals).

**Focus-interval ordering safety (dual-writer fix, extended to all closers).**
A focus interval is written by up to two paths: the hub wms-mcp
(`OpenFocusInterval`, `identity_source='direct'`, hub wall-clock ts) and — for
remotes — the token-scraper via `/focus-timeline` (`writeFocusInterval`,
`identity_source='remote_scraper'`, transcript ts). Both formerly ran an
unconditional "close any open focus interval for (session, agent) at MY ts",
so when the two ts were skewed/out-of-order (dual-writer remote) — or when the
hub's own async focus opens raced (single-writer) — one close could stamp
`ended_at < started_at`, a negative-width interval `focusAt` can never cover,
silently dropping the session's cost. The fix: (1) **all** focus-interval
closers (`closeOpenFocusIntervals`, `CloseFocusIntervalForEntity`,
`CloseSessionIntervals`) are now scoped `AND started_at <= <close-ts>`, so a
close that predates an interval's start is ignored (the interval stays open for
a later valid close) — never negative width; (2) both writers re-check the
latest open interval under `FOR UPDATE` and no-op when it is already the same
entity, so one logical setFocus yields one open interval regardless of
writer/arrival order. Hub single-writer behavior is unchanged (the lock is
uncontended; closes always follow the prior open's start). The
already-corrupted rows are healed once by `rollup --repair-focus-intervals`,
which recomputes each inverted interval's `ended_at` from its successor in the
`(session, agent)` focus chain (last one reopened), releases the affected
sessions' dropped `unallocated`/`sweep_skipped` cost, and reallocates —
idempotent, and reversible via `--unrepair-focus-intervals` (prior `ended_at`
saved in `focus_interval_repair`).

**Attribution weight vs tag fractional weight.** `usage_attribution.weight`
(always 1.0 per message today) conserves cost *across entities per message*.
The `work-type` tag fractional weight (`1/COUNT(*) OVER (PARTITION BY entity)`)
conserves cost *across tag values per entity at display time* for multi-valued
tags. These are orthogonal: recovery touches only the former.

### 7.3 Close-out warnings

When an Outcome is transitioned to `done` or `abandoned` (via
`wms_updateStatus` or `ToolUpdateOutcomeStatus` — the protocol's own
per-entity update tool for Outcomes), the WMS engine calls `CloseoutWarnings`
(`src/internal/wms/closeout.go`) and appends advisory text to the success
response if either:

- any child work units are not in a terminal state (pending/active/review/
  blocked/on_hold) — applies to both `done` and `abandoned`; or
- no `resolution` tag is set on the outcome — `done` only. An `abandoned`
  Outcome needs no `resolution` tag; the status itself carries that
  meaning.

These warnings are advisory only — the transition succeeds regardless. They
are the engine's backstop for close-out discipline, surfaced inline so the
lead doesn't skip bookkeeping. The clean close-out response (no warnings) is
byte-identical to today's response.

### 7.4 Close-out readiness hint (permanent — not the focus nudge)

**Distinct from the focus nudge** (§2, `docs/terminology.md`'s "Focus nudge"
entry): the focus nudge is an async `additionalContext` injection on
`PreToolUse` when an agent has no WMS focus at all. This is a different
mechanism — a synchronous line appended to the success response of a
WorkUnit status-change call, with a different trigger and a different
purpose. Keep the two separate when reading either spec.

**Trigger:** when a WorkUnit's `wms_updateStatus`/`wms_updateWorkUnitStatus`
call makes every WorkUnit under its Outcome reach a terminal status
(`done` or `abandoned`) and the Outcome itself is not yet terminal, the
response gains one line, exact text (`closeoutNudge`,
`src/internal/mcp/wms/wms.go`): *"all N work units under outcome X are now
terminal — it does not close automatically; run the close-out consideration
(session-protocol Step 9b) and call wms_updateOutcomeStatus when ready."*

**Read-only, single-hop.** `closeoutNudge` walks the Outcome's own
WorkUnits with `wms.IsTerminal`, then checks the Outcome's own status the
same way — it never calls `deriveOutcomeStatus` (a separate, unrelated
mechanism in `internal/wms/engine.go` that only feeds an internal log line,
not this response). The hint never writes anything, never walks up to a
parent Outcome, and never fires on an Outcome-level transition (only a
WorkUnit reaching a terminal status can trigger it). It exists purely to
surface, synchronously, the moment `session-protocol.md` Step 9a's own eager
trigger (WP8's "reason, recommend, ask") is supposed to fire — the prose
step and this response text describe the same instant, one from the agent's
side, one from the engine's.

**Why permanent, not an interim stopgap.** Both cascades that used to close
an Outcome automatically (§4.3) are gone; this hint is the one machine-side
signal that survives their removal, and it is a deliberate, permanent
feature — not scaffolding to delete once the close-out prose exists. It
reaches an agent regardless of whether the skill prose was read, the same
enforcement shape the field guide already prefers (tool response over
skill instruction alone).

---

## 8. Proposed New Conventions

The attributes in this section are **not yet implemented**. They are defined
here to establish naming, type, and source before implementation begins.
`cost_details` and `usage_details` were originally proposed here but are now
implemented and documented in section 2 (Enriched Fields).

Experimental stability means: subject to change without notice. Do not build
stable consumers against these fields. They may be renamed, retyped, or
removed before being promoted to stable.

| Field | Type | Description | Source | Stability |
|-------|------|-------------|--------|-----------|
| `duration_ms` | int | Wall-clock duration of a tool call in milliseconds, measured from `PreToolUse` timestamp to `PostToolUse` timestamp for the same tool invocation. Requires the hook client to correlate Pre/Post events by tool invocation ID, which it does not currently do. | hook client | experimental |
| `agent_model` | string | Model ID of the agent that made the tool call (e.g. `claude-sonnet-4-6`). Disambiguates when multiple teammates with different models share a session. Derived from `settings.json` at startup, scoped to the individual agent rather than the session (cf. `_model`). | hook client / EnrichRecord | experimental |
| `agent_kind` | string enum | Whether the issuing agent is the session lead or a teammate. Values: `lead` (no `agent_type` in payload), `teammate` (`agent_type` present). Purely derived — no new payload field is needed from Claude Code. **Caveat:** on a pane backend, a teammate payload may lack `agent_type` until backfilled from the transcript `agentName` (§1.1), so this derivation must run *after* that backfill, not directly off the raw payload. | hook client / EnrichRecord | experimental |
| `entity_phase` | string enum | The agent's current execution-loop phase. Values: `implement`, `validate`, `review`, `commit`. Intended to be set explicitly via an MCP tool call, or inferred from surrounding activity patterns. Provides coarser rollup state than `_thought` for dashboard aggregation. | MCP tool (proposed) / inferred | experimental |
| `sync_source` | string enum | How a WMS state change was triggered. Values: `wms` (via wms-mcp tool call), `manual` (direct database write). Present on `WMSStatusChange` events only. Allows consumers to distinguish agent-driven transitions from administrative ones. | hookobserver | experimental |

---

## 9. Tag Keyspace

Tags in the WMS are key-value pairs attached to entities (outcomes, workunits).
Each key has a category (context or lifecycle), a cardinality constraint, and
an optional description. Tags are stored in `tag_keys`/`tag_values` tables and
attached via `entity_tags`.

### 9.0 System-Expected Tags (required)

Three tag keys are marked **required** (`required=1` in the tags table). The
sweep, classifier, cost dashboards, and recovery pipeline depend on
them. A fresh install seeds all three as required. `work-type` and `phase` are
system-managed lifecycle keys, which `wms_retireTag` and `wms_defineTag` refuse
to reshape; `product` can be retired (`wms_retireTag`, `teamster tags retire`),
which drops it from tag search, the required-tag checks and the classifier
(existing bindings and cost history are untouched), so understand the
consequences first:

| Key | Category | What depends on it |
|-----|----------|-------------------|
| `work-type` | lifecycle | Cost-by-work-type dashboards, classifier derivation, bootstrap dispatch tagging. Without it, cost cannot be faceted by kind of work. |
| `phase` | lifecycle | Cost-by-phase dashboards, classifier phase derivation, `admin` warmup phase, sweep phase reporting. Without it, cost-by-phase views are empty. |
| `product` | context | Cost-by-product dashboards, bootstrap interview, the primary faceting dimension for "how much did product X cost." Without it, all cost appears product-less. |

The store refuses to clear `required` on the engine-managed keys (`phase`,
`work-type`, `resolution`, `lifecycle`; matched by name, not category) from every surface, since the
classifier's done-gate depends on them; setting it back on is always allowed.
Retire is **sticky**: an install-time reconcile will not resurrect a key the
operator retired. See §9.6 for the retirement model.

The `required` flag is a **soft constraint**: the WMS engine warns when a
required tag is missing on a workunit (`warnings` field in createWorkUnit
response) but does not block creation. The intent is to guide agents toward
complete tagging, not to hard-block work. The bootstrap skill and the
focus-nudge hook reinforce these expectations at session time; the scheduled
sweep catches and classifies anything the classifier can still derive.

### 9.1 Core Context Keys

| Key | Category | Cardinality | Required | Description |
|-----|----------|-------------|----------|-------------|
| `product` | context | single | **yes** | The ongoing product or area of work (e.g. teamster, homelab). Durable — rarely changes. Set on the strategic Outcome at bootstrap; inherited by WorkUnits. |
| `feature` | context | single | no | The specific feature being built. Facet of `work-type`; exclusion group `work-scope`. |
| `bug` | context | single | no | The specific bug being fixed. Facet of `work-type`; exclusion group `work-scope`. |
| `refactor` | context | single | no | The specific refactoring purpose. Facet of `work-type`; exclusion group `work-scope`. |
| `polish` | context | single | no | The specific polish/refinement effort. Facet of `work-type`; exclusion group `work-scope`. |
| `infra` | context | single | no | The specific infrastructure work. Facet of `work-type`; exclusion group `work-scope`. |
| `docs` | context | single | no | The specific documentation effort. Facet of `work-type`; exclusion group `work-scope`. |
| `research` | context | single | no | The specific investigation or exploration. Facet of `work-type`; exclusion group `work-scope`. |
| `test` | context | single | no | The specific validation target. Facet of `work-type`; exclusion group `work-scope`. |
| `admin` | context | single | no | The specific admin task. Facet of `work-type`; exclusion group `work-scope`. |
| `component` | context | single | no | Architectural component touched (e.g. installer, wms, dashboard). |
| `product-version` | context | single | no | Version of the product being targeted (e.g. v1.0, v2.0). |
| `user` | context | single | no | OS user that created the WMS entity. Auto-applied at creation by the wms-mcp handler (source=classifier, best-effort). |
| `source` | context | single | no | Provenance marker for WMS entities created by automated processes (e.g. `source:synthesized` for LLM-synthesized Outcomes). |

`user` is engine-applied and forward-only. When `CreatorUser` is unset, no tag
is written — `user:''` is never stored. The value is the wms-mcp **process**
user (`TEAMSTER_USER` if set, else `os/user.Current().Username`, else `$USER`),
which equals the hub operator in a single-user homelab. It is NOT necessarily
the session's interactive user in a multi-user fabric — that distinction is
deferred until remote sessions carry the session user on the MCP call.

The `user` tag and the `token_ledger.username` / `sessions.username` DB columns
are set from the same `Config.User` value by construction, so
they agree across WMS entities and telemetry rows.

### 9.2 Lifecycle Keys

| Key | Category | Cardinality | Required | Description |
|-----|----------|-------------|----------|-------------|
| `work-type` | lifecycle | single | **yes** | Kind of work being done (feature, bug, refactor, polish, investigation, research, test, docs, infra, admin, processor). The primary work classification — set at dispatch time by the lead. Fixed to single cardinality in migration v64 (`worktype-cardinality-fix`); had silently been `multi` since v27, letting entities accumulate contradictory work-type values. |
| `phase` | lifecycle | single | **yes** | Current execution phase (design, build, test, review, iterate, admin). `admin` is the warmup/orientation phase before the session's first `wms_setFocus` — seeded in v37, assigned by `--recover-warmup` via synthetic state-intervals. |
| `resolution` | lifecycle | single | no | How an *achieved* Outcome concluded, or how a `done` WorkUnit the nightly review sweep closed unreviewed concluded. Two values now written: `achieved` (human close-out, Outcome or WorkUnit) and `swept-unreviewed` (§4.8 — `wms review-sweep` closing a `review`-state WorkUnit that had a deliverable on file, silent on whether the work was good, only that it exists and nobody looked). A dropped Outcome or WorkUnit is recorded via the `abandoned` status itself (§4.2), not this tag; do not write `resolution:abandoned` going forward. A `resolution:abandoned` value on an existing row is a **legacy** artifact from before v0.3.0, when abandonment was `status=done` + this tag — historical entities may still carry it. A `done → review` reopen (§4.3) clears whatever `resolution` value the entity carries, current or legacy, and journals the cleared value with its reason (LF-gfx-1) — a re-closed entity needs a fresh one. |
| `priority` | lifecycle | single | no | Urgency level (p0, p1, p2, p3). |

### 9.3 Integration Key Namespaces

Integration keys are namespaced with a dot separator and seeded at setup time
via `teamster setup tags` (TUI wizard with checkboxes per integration).

| Namespace | Example keys | Purpose |
|-----------|-------------|---------|
| `github.*` | `github.repo`, `github.pr`, `github.issue` | GitHub integration |
| `jira.*` | `jira.project`, `jira.ticket` | Jira integration |
| `gitlab.*` | `gitlab.project`, `gitlab.mr` | GitLab integration |
| `git.*` | `git.branch`, `git.commit` | Git metadata |
| `linear.*` | `linear.project`, `linear.issue` | Linear integration |

### 9.4 Cardinality

- **single**: at most one value per entity per key. Setting a new value replaces the old one.
- **multi**: multiple values per entity per key (e.g. `github.issue` can have several values).

### 9.5 Key and Value Descriptions

A key carries a `key_description` (what the dimension is for); each value carries its own `description` (when to apply that value). `teamster tags describe` and the tag editor's key form write the former; `wms_describeTag` and the editor's value form write the latter. Writing one never touches the other.

---

### 9.6 Retirement

The `tags` table carries a `retired` column on every row, including the
`tag_value=''` sentinel row that holds key-level metadata. There is no
separate key-level retired column: a key's retired state is **derived** as
`MIN(retired)` across its rows, so a key reads as retired when every one of its
rows is retired. This is a derivation, not an invariant. "The operator retired
this key" and "the operator retired every one of its values individually" are
indistinguishable, and both are treated as a retired key (the tag editor's `d`
restores either).

- **Retire** (`wms_retireTag`, `teamster tags retire`, tag editor `d` on a key
  with bindings) sets `retired=1` and `is_seed=0` on every row of the key. It is
  non-destructive: `entity_tags` bindings, rollups and cost history are kept.
  `teamster tags retire-value` and tag editor `d` on a value retire a single
  value.
- **Effect.** A retired key drops out of `SearchTags`, `ListRequiredTagKeys` and
  the classifier's required-lifecycle gate. The tag editor shows retired keys
  and values dim with a `[retired]` suffix; `teamster tags list` hides them
  unless `--show-retired` is passed.
- **Unretire** (`wms_unretireTag`, `teamster tags unretire`, tag editor `d` on a
  retired key) sets `retired=0` and `is_seed=1` on every row. Because both
  states live in one column, this also clears the retired flag on values that
  were retired individually beforehand. It also sets `is_seed=1` on every row it
  restores, so a key or value originally added by an operator or minted by
  tagging (`is_seed=0`) comes back as seed; retire zeroed the original flag, so
  it is not recoverable. Both are accepted trade-offs of the shared column. The tag editor asks for confirmation
  first when the key is still `is_seed=1` and has retired values; this uses
  `is_seed` as a heuristic, since the data cannot distinguish the cases. A retired key that the shipped yaml declares is
  `retired=1, is_seed=1` after any reconcile, so for such keys this confirm
  is the permanent, expected behaviour, not an edge case.
- **Sticky.** `wms_defineTag` and the yaml vocabulary reconcile set `is_seed=1`
  but do not clear `retired`, so a key the shipped yaml declares but the operator
  retired stays declared-but-retired. Only unretire restores it.
- **Inheritance.** Adding a value to a retired key, or binding an entity to a
  not-yet-existing value of one, creates the value retired, so these cannot
  silently un-retire the key.
- **Refused.** Retire and unretire refuse the system-managed lifecycle keys
  (`phase`, `work-type`, `resolution`, `lifecycle`). `DeleteTagKey` refuses them
  too; the tag editor additionally refuses `required` keys, which must have
  required cleared first. The editor deletes a key outright only when it has no
  *current* bindings (bindings are removed on untag, so this does not prove the
  key was never used), and the delete cascades to `entity_tags`.
- **Known limitation.** `TagEntity` still accepts a retired key or value; the
  binding does not restore it.

## 10. Codex Runtime Conventions

Teamster records Codex CLI activity as a **second runtime** alongside Claude
Code — an identically-shaped, parallel stream that is never merged with Claude
Code data. This section is the normative field/identity reference for that
stream; the operational doc is `docs/specs/CODEX-INSTALL.md`.

### 10.1 The `runtime` enum

Every `sessions` and `token_ledger` row carries a `runtime` column (mysql/
sqlite migration v51, additive-only, default `'claude_code'` so existing rows
are unaffected):

| Value | Meaning |
|-------|---------|
| `claude_code` | Claude Code session (the default; all pre-v51 rows). |
| `codex` | Codex CLI session, written by `codex-scraper`. |
| `unknown` | An MCP connection that could not be positively identified as either (an inspector tool, another agent CLI, etc.). |

The same three values are auto-applied to freshly created WMS entities as a
`runtime` **tag** (`runtimeTag`, `src/internal/mcp/wms/wms.go`) and are
identity-mapped to the OTEL `source` resource attribute (`claude_code`/`codex`)
by the collector's `transform/source_label` processor. Codex `token_ledger`
rows additionally populate `reasoning_output_tokens` — a subset already counted
inside `output_tokens`, kept for raw-count fidelity (it prices at the output
rate, not as extra tokens).

### 10.2 Codex session identity

Codex sessions are **not** discovered through the hook pipeline (Codex hook
events are an optional channel WMS/cost must not depend on). Two independent
mechanisms carry Codex identity:

- **wms-mcp calls.** Codex sends its native per-call metadata under the
  `x-codex-turn-metadata` key on every `tools/call` `_meta` (a `session_id`,
  `thread_id`, and `model`; sent automatically, independent of hooks). Claude
  Code never sends this key. `resolveSessionID` (`internal/mcp/wms/wms.go`)
  prefers `x-codex-turn-metadata.session_id` above all other sources.
- **MCP `clientInfo.name` at initialize** distinguishes the runtimes: Claude
  Code's own client reports `claude-code`; Codex reports `codex-mcp-client`
  (empirically confirmed). A Codex connection is never eligible to fall back to
  the shared `~/.claude/current-session-id` file, so it can never adopt a live
  Claude Code session id; the installer-set `TEAMSTER_RUNTIME=codex` env var
  enforces this even if `clientInfo` drifts in a future Codex release. A
  positively-unidentifiable client buckets to `unknown-<runtime>`.

Cost/ledger rows take their identity instead from `codex-scraper` reading each
rollout file's `session_meta` (not from MCP) — see §10.3.

### 10.3 Codex subagent thread model

Codex 0.142.x's `thread_spawn` subagents each run as their own *thread* with
their own rollout JSONL file. `codex-scraper` books their spend under the
parent session so it attributes exactly like a Claude Code teammate:

| `session_meta` field | Top-level file | Subagent file |
|----------------------|----------------|---------------|
| `id` | the session's own thread UUID | the **subagent's** own thread UUID |
| `session_id` | equal to `id` | the **root** thread's id |
| `parent_thread_id` | absent | the parent thread's id |
| `thread_source` | `user` (0.160.0+) | `subagent` (0.160.0+) |
| `agent_nickname` | absent | the subagent's per-agent nickname (e.g. `Avicenna`) |
| `agent_role` | absent | the spawn's optional role (e.g. `explorer`); omitted when null, which is the usual case |

- **`session_id` (root-resolved)** is what ledger rows and the `sessions`
  upsert use, so subagent cost books under the **same session** as the root
  thread's focus intervals. On Codex 0.137.0 `session_meta` has no `session_id`
  field, so the scraper falls back to `id` (harmless — top-level 0.142.x files
  already have `session_id == id`). The subagent's own thread id is not lost:
  it is written to `agent_roster.agent_id`.
- **Identity rule (the single definition; every other doc references this
  section, and `codex-scraper` in Go and Python plus
  `codex-context-subscriber` must produce byte-identical results).** A thread
  is a subagent iff `parent_thread_id` (app-server `parentThreadId`) is
  non-empty OR `thread_source` (`threadSource`) is `"subagent"`. A root
  thread's `agent_name` is `""` (the lead row). A subagent's `agent_name` is
  `"@" + name`, where `name` is the first non-empty of `agent_nickname`,
  `agent_role`, then the **last** 8 characters of the thread id (the random
  tail of a UUIDv7; the first 8 are a millisecond timestamp, so threads started
  seconds apart shared a prefix and merged into one row). Each candidate is
  trimmed before the fallback applies, so a whitespace-only nickname falls
  through to the role. Whitespace means exactly the ASCII set space, tab, LF,
  CR, FF and VT (not Unicode spaces, not `\x1c`-`\x1f`), and each run of it
  collapses to `-` (`Avicenna the 2nd` -> `@Avicenna-the-2nd`). Test vector:
  id `01a2455c-4d37-7e8f-9a1b-2c3d4e5f6a7b` with no nickname or role gives
  `@4e5f6a7b`; an id shorter than 8 characters is used whole.
  Nickname outranks role because role is an optional classifier shared by
  siblings, while the nickname is a per-agent handle that Codex keeps unique
  among a tree's active agents and that both the rollout and the app-server
  expose. The `sessions` primary key is `(session_id, agent_name)`, so a
  subagent's `(root, @nickname)` row coexists with the root's `(root, "")` row,
  exactly like a hub Claude Code teammate.
- **Guardian threads (Codex 0.174.0+).** A thread whose `thread_source`
  (app-server `threadSource`) is exactly `"guardian_review"` (case-sensitive,
  untrimmed, independent of `parent_thread_id`) is an auto-review thread. It is
  NOT a subagent: it gets no `sessions`, roster or gauge row of its own, and
  every model field in its rollout is the sentinel `codex-auto-review`, which
  is not a model. `codex-scraper` (Go and Python) folds it into its parent: its
  ledger rows keep the root `session_id` and the file's own `message_id` key,
  but carry the **parent thread's** `agent_name` (`""` for a root parent,
  `@<name>` for a subagent parent) and are priced at the parent thread's
  latest model (operator ruling 2026-12-05; the real guardian model is not
  recorded anywhere, an estimate, and its 258400-token window matches
  `gpt-6.2-astra`). The parent is found by `parent_thread_id` among the
  scraper's cursors. If the parent has not been scanned yet (or has no model),
  the guardian's row is not booked and the cursor does not advance past it: the
  scraper logs once, and retries in the same poll after all files are scanned,
  then every later poll. A row is never booked under a guessed name.
  A guardian also posts no `/context` row, in the context subscriber or the
  rollout tailer: its window is not the parent's, so its reading would
  overwrite the parent's gauge. hookd also reconciles a Codex `agent_id` that a
  hook event registered under its role name (e.g. `@lan_builder`) before
  `/session` delivered the nickname: the role row is renamed to the nickname
  keeping its `roster_id`, and the hook path never creates a second row for an
  `agent_id` already registered under another name.
- **Roster row.** A subagent thread registers via hookd `POST /session` with
  `relationship: "subagent"` and `agent_id` = its thread id; hookd derives
  `parent_ref` and `team_name` from the root thread's roster row (see
  architecture.md, Codex runtime). The cross-runtime contract: Claude and Codex
  share one key shape (`session_id`, `agent_name`) and one nesting rule
  (`parent_ref`), so nothing in ctop or health-collector is Codex-specific.
- **`message_id`** for a Codex ledger row is `codex:<thread-id>:<seq>`, keyed
  by the file's **own** thread id (never the shared `session_id`) so sibling
  subagent files' sequence counters cannot collide onto one key. `<seq>` is
  scan-order, which is why a full re-scan reproduces identical keys (the
  `uq_message` upsert makes the re-insert a no-op).

Recorded limitations of this model: `agent_path` (`/root/<task_name>`, the key
Codex's own TUI shows) is **not used** — it is absent from the app-server
`Thread`, so the subscriber cannot derive it. Depth-2 subagents (a subagent's
own subagent) get a `parent_ref` pointing at the **root** thread, not the
intermediate subagent. Remote hosts run only the Python scraper (no
subscriber), so their subagents register with up to 10 minutes of latency. A
resumed or forked subagent given a preferred nickname bypasses Codex's
uniqueness check, so two threads can then share one row (cost is never lost).
A scraper cursor saved before the guardian/last-8 rules is re-derived once
from the file's first line (`identity_v2`), so files mid-scrape at upgrade fold
correctly from then on; rows already booked under the old identity stay until
the backfill (`review/GUARDIAN-BACKFILL-PLAN.md`) is applied.

Cost then flows through the standard attribution methods in §7.2 — there is no
Codex-specific `usage_attribution.method` value; a subagent message resolves as
a `temporal_join` (or `temporal_join_lead_session_fallback`) hit in the parent
session like any other message.

---

## 11. Read-API List Responses: `[]`, Never `null`

Applies to the roster and health list surfaces: the MCP tools `roster_listAgents`,
`getRosterEntry` (the `bus_team` form), `health_listAgents` and
`health_getPressureAlerts`, and the HTTP routes that share their handlers
(`GET /health/api/agents`, `GET /health/api/alerts`).

A zero-result response is the empty JSON array `[]`. It is never `null`. A nil Go
slice marshals to `null`, which a caller cannot tell apart from an error or a
filtered-away result, and a caller that reads it reports a wrong model of the
system as fact (GitHub #43; the same class as #34 for the WMS list tools). The
handlers therefore normalise nil to an empty slice immediately before
`JSONResult`. The contract is pinned by
`TestListTools_EmptyResultIsEmptyArrayNotNull` (`internal/mcp/roster`,
`internal/mcp/health`) and `TestHealthAlertsAPI_NoAlerts_EmptyArray`
(`internal/server`); any new list handler in these packages follows the same
rule and adds the same assertion on the raw text (a decode-then-check-length
test also accepts `null` and proves nothing).

**Clients must still tolerate `null`.** A mixed-version fleet is the normal state:
an older hub still answers `null`. ctop (Go: decoding `null` into a slice yields a
nil slice) and the web UI (`data || []`) do, and must keep doing so.

**`[]` means "no results", not "no access".** Roster and health MCP list tools
scope results to the caller's team or session (`scopeRosterEntries`,
`callerAllowsRow`), and a caller scoped away from every row receives the same
`[]` as a caller for whom the roster is genuinely empty. The response does not
say which. Do not read an empty list from these tools as proof that no agents
exist; the unscoped HTTP surfaces (`/health/api/*`) are the operator's view.
Operator ruling (2026-10-30): the scoping is a relevance filter, never a
security boundary. A caller with no session id, or whose session id has no
roster entry, passes through unscoped; only a registered caller scoped away
from every row sees `[]`, and that is the intended behaviour, so no "you were
scoped" signal is added to the response.

## 12. Liveness Clock (agent identity rows)

An agent's identity is held in five places: `sessions`, `agent_roster`,
`agent_health_gauge`, `agent_tokens` (the credentials of a roster row), and the
identity stamped on event records. `agent_tokens` is listed so the enumeration is
honest, not because it is governed: it has no foreign key and **no lifecycle yet**
(nothing deletes a token when its roster row goes); whether it is a derived row is
an open question. They once kept
four independent staleness rules; the roster row of a live agent was deleted
two hours after its registration (GitHub #43). One rule replaces them.

**Invariants**

1. **`sessions` owns the clock.** `sessions.last_seen` is written on every
   agent's events; `sessions.status` is set `closed` only by the reaper
   (`internal/server/reaper.go`, `TEAMSTER_GC_STALE_HOURS`, with its
   live-lead exemption). Nothing else decides that an agent is gone.
2. **Roster and gauge rows are derived.** A row in either table lives at least as
   long as its session is not `closed`. A sweep may delete it only in one of
   two terminal cases, and only once the row's `updated_at` is older than the
   shared retention window (`derivedRowRetention`,
   `cmd/health-collector/main.go`): its session is `closed`, or its `sessions`
   row is gone (a bound row whose session disappeared). The window is
   measured from the row's last write, **not from the end of its session**:
   `updated_at` freezes when `last_seen` does, and the reaper closes the
   session `GCStaleHours` later, so the grace after closure is
   `max(0, derivedRowRetention - GCStaleHours)` — zero whenever
   `GCStaleHours` is at least `derivedRowRetention` (both 2h by default), and
   the row goes on the next sweep tick (the two clocks are not yet decoupled
   from one knob). A third
   case is **not terminal and is never swept**: an
   **unbound** roster row (`session_id` NULL, e.g. an unbound `registerPeer`
   registration or a pre-provisioned peer). There "no session" means *has not
   arrived yet*, not *gone*; it cannot be heartbeated either, because
   `TouchRoster` keys on `session_id`, so it must not be aged out on `updated_at`
   alone. `SweepStaleRoster` and `GaugeStore.SweepOffline` enforce this in SQL.
   Nothing reclaims an unbound row, on any clock, ever; only a manual delete
   removes one. This is a known gap: unbound rows have no lifecycle, and neither
   does the other ungoverned table, `agent_tokens`.
3. **`updated_at` on a derived row is a retention timer, not a liveness
   signal.** It counts from the last time the row was written; the heartbeat
   (`TouchRoster`, called from the same throttled refresh path as
   `UpsertSession`) keeps it in step with the session, and metadata writes also
   advance it (extending retention is the safe direction). No decision that an agent is live may rest
   on it alone.
4. **Presentation is derived, never stored.** `ComputeLiveness` reads the
   session. A stamped event field (`session_root`, `team`) is a hint the
   consumer may re-derive, never an authority.
5. **A team name has one source.** `registerPeer` writes `agent_roster.team_name`
   and `sessions.team_name`; the latter survives the roster row. The harness's
   `--team-name` is Claude Code's implicit `session-<prefix8>` and is never a
   source. The store enforces it on write (`store.IsAutoTeamName`: the single-purpose
   setters reject, bulk writers store blank); migration v79 / sqlite v78 blanked the
   legacy values, journalling each in `team_name_cleanup_journal`. The read-side
   `IsAutoTeamName` filter in `registeredTeamFor` must nonetheless stay
   forever: `RestoreMySQL` (`internal/backup/restore.go`) and `teamster clone`'s
   data leg load dumps at SQL level, bypassing the store guard, so a restore
   from a pre-migration backup reintroduces exactly the rows v79 removed.
   Writers of `team_name`: `registerPeer`, then `propagateSessionTeam`
   (siblings and `parent_ref` descendants), then inheritance via
   `registeredTeamFor` at registration; nothing else.

**Caution: absence of a record is not evidence of an end state.** Distinguish
"never arrived" from "departed" before any sweep or cascade acts on a missing
row or a NULL column. A nil `parent_ref` is not "no parent", and a NULL
`session_id` or a missing `sessions` row is not "session ended"; each has been
misread that way once in this area (#43).

**Writers of `agent_roster.updated_at`.** The registration upsert, which fires
whenever the in-memory tracker sees an agent as new: for a lead that is every
`UserPromptSubmit` after an idle gap longer than `SessionTimeout`, so a lead row
is refreshed incidentally; for a teammate it is only its first event, because
`SubagentStart` pre-registers it in the tracker. `TouchRoster` (the throttled
refresh path, lead and teammates alike). `BindRosterSession`,
`ClaimRosterAgentID`, `SetRosterDescription`, `SetRosterTeamName` and the
parent/description self-heal upserts. Nothing in the `/context` (statusLine)
path writes the roster.

**Before adding a writer or a sweep.** Name which of the five stores it writes,
and show that its lifetime is bound to the session by invariant 2. A new
cutoff, TTL or hard-coded duration on a derived row is a second clock; refuse
it. Check the test that proves a live session's row survives
(`TestRosterSweepSparesOpenSessionsOnly`, `TestGaugeSweepSparesRowsOfOpenSessions`).

**Known limits.** With the reaper disabled (`TEAMSTER_GC_STALE_HOURS=0`) no
session closes, so derived rows are never swept. Idle teammates stay `active`
while their lead is live, so their rows persist until the lead's session closes.
`mcp/health`'s roster fallback still filters on roster `updated_at`
(`rosterFallbackMaxAge`); that is a read-side window over the retention timer in
invariant 3, kept consistent only by the heartbeat.

## 13. Mailbox Conventions

Authoritative detail is in `architecture.md`, "Agent mailbox". Conventions a
consumer of the JSONL or the tools must know:

- **Names.** Canonical form is trimmed, no leading `@`, lowercase; the lead is
  `team-lead`. Display strings add the `@` once (`__@store__`); a name stored
  or passed with its own `@` is normalised, never doubled.
- **Sender.** `from` on an item is the caller's `agent_name` (unique roster
  name), else `agent_type`, else `team-lead`.
- **`MailboxEvent` records** (posted by queue, checkin and inspect only). `hook_event_name: "MailboxEvent"`, `_tool_tag:
  "MAIL"`, `tool_name` is the mailbox tool, `_tool_display` is always set, and
  the fields `mailbox_to` (queue), `mailbox_agent` (checkin/inspect),
  `mailbox_mail_id`, `mailbox_depth`, `mailbox_class`, `mailbox_delivered`,
  `mailbox_has_stop` appear where they apply.
- **Errors.** `VALIDATION_ERROR` (-32602), `NOT_FOUND`, and `FORBIDDEN`
  (-32003, a check-in for a mailbox other than the caller's).
- **History bodies.** `mailbox_history` returns a body only to the mailbox
  owner or `team-lead`; others get `body_withheld: true` and no `body`.
- **Poke.** A structured `{to, message}` object (`to` keeps the caller's case), never a `SendMessage(...)`
  expression. It appears only when `wake` is `unreachable` and the recipient is addressable.
- **Wake.** `mailbox_queue` responses carry `wake` (`sent`, `in_flight`, `busy`, `unreachable`)
  and `wake_reason`. A `Stop` hook response may carry `decision:"block"` with a `reason`
  (the `mailbox: N item(s) waiting` line) while mail is waiting.

---

## 14. Context Reports (`POST /context`)

`agent_health_gauge.context_source` says which signal last wrote an agent's
context fields. Values: `statusline` (Claude Code's statusLine command; the
lead's exact, plan-aware window), `mod` (the plugin's mod, which reports the lead
and every other agent; replaces the deprecated `subagentStatusLine`),
`transcript` (derived by the hub collector from the agent's own transcript),
`scraper` (a remote token-scraper's transcript-derived post; the collector's
`transcript` is a different producer), `fallback`, `token_ledger`, `unavailable`,
`heuristic`, `codex_appserver`. `statusline`, `mod` and `scraper` are reported
sources: while fresh they win over every derived value, on lead and non-lead
rows alike. Fresh means younger than 60 s for `statusline` and `mod`, and younger
than 150 s for `scraper` (the scraper posts about every 60 s).

Wire fields added for the mod (all optional; a post without them is a legacy
statusline report and is stored as `statusline`):

| Field | Meaning |
|-------|---------|
| `source` | `""` (legacy statusline report, stored `statusline`), `"mod"` (stored `mod`) or `"transcript"` (a store-less reporter's transcript-derived post, stored `scraper`). Any other value is a 400, as is `mod` or `transcript` with `runtime=codex`, and `source` together with `context_source` (they are mutually exclusive). |
| `agent_id` | Claude Code's agent id (equals the hook payload's `agent_id`). hookd replaces `agent_name` with the roster's name for `(session_id, agent_id)`; the posted name is the fallback. With neither, the answer is `200 {"status":"skipped","reason":"agent not resolved"}` and nothing is written (the mod retries). |
| `context_breakdown` | JSON object, at most 8 KiB, stored verbatim in `context_breakdown_json`. A breakdown that is not an object, is too large, or (for `source:"transcript"`) does not itself carry `source:"transcript"`, or is an `engine` breakdown for an `agent_id`-resolved or explicitly named row (engine breakdowns belong to top-level agents: the lead, and a pane teammate whose lead-shaped report is re-attributed to it), is dropped, never a 400: the totals are stored and the answer is `200 {"status":"ok","breakdown":"dropped_invalid"|"dropped_too_large"|"dropped_source_mismatch"|"dropped_engine_not_lead"}`. The collector treats a pane-backend row (roster `backend`) like a lead (engine breakdown kept, transcript children attached); an engine breakdown on any other non-lead row is replaceable by its transcript envelope, and a `source:"transcript"` post replaces it likewise. |

Two producers write `context_breakdown_json`; the `source` inside it names
which. The engine breakdown is posted by the mod for the lead only:

```json
{"source":"engine","measured_at":"2026-11-22T15:38:21.000Z","window":1000000,
 "total_tokens":44833,"autocompact_threshold":967000,
 "categories":[{"name":"system_prompt","tokens":5279,"kind":"used"},
               {"name":"mcp_tools_deferred","tokens":9762,"kind":"deferred"},
               {"name":"autocompact_buffer","tokens":33000,"kind":"buffer"},
               {"name":"free","tokens":922167,"kind":"free"}]}
```

`autocompact_threshold` appears only when the engine reports one. Category
names are snake_case of the engine's row names (`free` is fixed from `kind`);
unknown names are kept, never rejected. `kind` is `used`, `free`, `buffer` or
`deferred`; consumers branch on `kind`, not name. Deferred categories are not
counted in the total or in the window percentages. `source` is the breakdown's
own provenance: `engine` is exact, `transcript` an estimate, and a consumer labels
it from this field, not from `context_source`, which names only the last writer
(a statusLine post right after a mod post leaves the breakdown intact but changes
`context_source`). The breakdown is carried forward by the health-collector and
is returned by the health snapshot (`/health/api/agents/<id>`,
`health_getAgentSnapshot`) as `context_breakdown`, omitted when empty; the list
endpoint omits it by design. Since Phase 2 any agent's snapshot can carry one,
not only the lead's.

### 14.1 Transcript breakdown (`source:"transcript"`)

Claude Code 2.1.300 and later write the exact API request into every transcript
(`api-request`, `api-request-shape`, `api-request-blob` rows). `internal/transcript`
rebuilds each request, counts characters per category, and a per-agent calibrator
(fixed per-category chars/token priors plus an online scale fitted to that agent's
own exact usage) converts them to tokens. The result is an **estimate** anchored
to exact figures. Envelope:

```json
{"source":"transcript","method":"transcript-v1",
 "measured_at":"2026-11-22T20:00:00.123456789Z","window":200000,
 "total_tokens":58120,"total_basis":"usage","chars_per_token":2.61,
 "accuracy_pct":1.4,"cc_version":"2.1.320",
 "categories":[{"name":"tool_results","tokens":21004,"kind":"used"},
               {"name":"system_prompt","tokens":9120,"kind":"used"},
               {"name":"free","tokens":141880,"kind":"free"}]}
```

- `total_tokens` is the request's exact input + cache read + cache creation
  (`total_basis` `usage`), or a fresher mod/statusline total the categories were
  scaled to (`mod`). Used categories sum exactly to it (largest-remainder
  rounding); `free` is `window - total_tokens`, floored at 0.
- Category names (fixed set, zero-token ones omitted): `system_prompt`,
  `builtin_tools`, `mcp_tools`, `memory_reminders`, `injected_system`,
  `user_input`, `assistant_text`, `thinking`, `tool_calls`, `tool_results`,
  `tool_additions`, `images`, `other`. No per-tool lists. Thinking is measured
  from the signature length and is low confidence.
- `accuracy_pct` is the mean absolute error of the unscaled one-step-ahead
  estimate against exact usage over the last 20 requests; omitted below 3
  samples. All timestamps are RFC3339Nano UTC.
- Gate: only `2.1.x` with patch >= 300, with the expected row shapes and chain
  integrity (unresolved messages above 5% of the chain make a sample untrusted).
  Divergence (mean error above 15% over at least 5 samples) also stops writes.
  When any check fails nothing new is written and the stored breakdown ages: its
  `measured_at` shows the staleness. A breakdown is never actively stripped.

**Images and documents.** `images` (and base64 PDFs, in `other`) are costed in
tokens directly, never through chars/token, and kept out of the calibrator's fit
(`src/internal/transcript/breakdown_image.go`). An image costs
`ceil(w/28) * ceil(h/28)` visual tokens after the API's resize-to-fit (largest
aspect-preserving size within the tier's edge and token limits), per the vision
docs' resolution tiers: Claude 4.7 and later 2,576 px / 4,784 tokens, other models
1,568 px / 1,568, chosen from the request's model id (version parsed after
`claude-`, so Bedrock/Vertex ids work; unparseable -> standard). Width and height
come from the image header only (PNG, JPEG, GIF, WebP); an unreadable header, a
zero or > 2^20 px dimension, or a URL/file source costs the tier maximum. Images
inside a `tool_result` count here, not in `tool_results`. A base64 PDF costs
pages x (1,568 + 2,250), pages = max(uncompressed page objects, largest `/Count`
up to 10,000), at least 1. Sources:
platform.claude.com/docs/en/build-with-claude/vision ("Resolution and token
cost") and .../pdf-support.

**Who gets what.**

| Row | Breakdown |
|-----|-----------|
| Lead with a mod (interactive) | The engine breakdown, exact, untouched, except its `messages` category gains `children`, `children_source:"transcript"` and `children_measured_at`. |
| Lead without an engine breakdown (`claude -p`, mod inert) | A full transcript envelope. A later engine breakdown replaces it; a transcript one never replaces an engine one. |
| Subagent, in-process teammate, pane teammate (hub) | A transcript envelope from the health-collector. |
| Any agent on a remote | A transcript envelope posted by the remote `token-scraper.py` as `/context` `source:"transcript"`, stored with `context_source` `scraper`. |

`children` (on the engine `messages` row only) use the message-level names
(`memory_reminders`, `injected_system`, `user_input`, `assistant_text`,
`thinking`, `tool_calls`, `tool_results`, `tool_additions`, `images`, `other`),
are estimated from the transcript and scaled to sum exactly to the engine's
`messages.tokens`. Each new engine (mod) post replaces the whole breakdown, so
hookd carries the stored children onto it, rescaled to the new `messages.tokens`
and keeping their original `children_measured_at` (they stay that estimate), but
only while they are at most 120 s old; older children are dropped with the
replaced envelope until the next collector tick or scraper post. The carry is one
compare-and-set on the stored breakdown, retried once, then the plain write. They are display-only: consumers must not add them to any
total or percentage base. Every other part of the engine envelope, unknown keys
included, is preserved.

**Precedence and write discipline.**

- A fresh (< 60 s) stored `mod` or `statusline` report keeps window/used/fill,
  `context_source` and `context_reported_at`; a transcript post never overwrites
  them, otherwise it writes totals with `context_source` `scraper`. A stored
  `scraper` report does not block a transcript post: a newer scraper post
  overwrites an older one. Totals are still never shrunk: the window stored is the
  stored row's reported window (any age), else the session's lead row's reported
  window, else the posted one, and the envelope's `window`/`free` are rewritten to
  match. (The collector still treats a `scraper` report as
  fresh for 150 s when choosing between reported and derived values.)
- A posted transcript envelope never replaces a stored engine breakdown: hookd
  attaches `messages` children computed from it instead (nothing to attach when
  there is no `messages` row). It replaces an absent or transcript breakdown.
- hookd reads the stored row and writes with a compare-and-set on
  `context_reported_at` and the stored breakdown, retrying once; a second conflict
  answers `409 {"error":"report conflict, retry"}` and the scraper retries next
  poll.
- Writes are column-scoped (N3): hookd's report columns and the collector's
  columns are written by disjoint statements, the collector's report-column
  writes are guarded by the `context_reported_at` it read, its breakdown write by
  the breakdown's own prior value, and `last_activity_*` never move backwards.
  A newer hookd write is never reverted by the collector.
- A lead-shaped post (no `agent_name`, no `agent_id`) from a session with no lead
  roster row and exactly one pane-backend row (subagent rows ignored) is stored on that teammate's row (N4)
  instead of creating a `(session, "")` lead row; the first such attribution per
  session also deletes an earlier `(session, "")` gauge row that has no `roster_id`.

**Rendering.** ctop labels a breakdown from its own `source`, never from
`context_source`: `[exact] via mod` for `engine`; `[est ±1.4%] via transcript` for
`transcript` with `accuracy_pct` (`[est]` without it), plus ` · mod total` when
`total_basis` is `mod`, then the age of `measured_at`. Used rows are bars scaled to
their share of used context (`used %` printed beside the bar, window share in the last
column); `free` and `autocompact_buffer` are scaled to the window. `children` render
beneath `messages` as `~ name ~tokens` rows with half-height bars, never counted in
any total, and an `~ split est. via transcript` note on the parent. The snapshot's
`tool_counts_scope` (`"agent"`, or absent, for this session's own counts from its
transcript; `"host"` for the host-wide Prometheus fallback) selects the tool table's
`this session` / `host-wide · since hookd start` label.
`health_getAgentSnapshot` passes the breakdown and the scope through verbatim.
