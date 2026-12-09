# Codex Support — Install & Operate

**Status: complete (v1 hub-local; remote support shipped).** Installer
wiring, MCP servers, OTEL, skills, hooks, the audit-trail residual-risk note,
codex-scraper, the context subscriber, and uninstall are all covered below for
hub-local Codex; see "Remote Codex support" for what's different when Codex
runs on a remote host instead of the hub. This is the authoritative
Codex-support doc — merge new content in here rather than starting a second one.

## Overview

Teamster support for the Codex CLI is a solo-only, opt-in overlay: it wires
Codex's own config (`~/.codex/config.toml`, `AGENTS.md`) into the same
observability/WMS system Claude Code uses, without requiring Codex to be
present and without touching anything the operator didn't ask for. A host
with no `codex` binary in `PATH` installs unchanged — Codex wiring is
skipped, informationally, not an error.

Every session row and cost-ledger row Teamster records carries a `runtime`
column, `{claude_code, codex, unknown}` (mysql/sqlite migration v51,
additive-only — see codex-scraper's Schema additions below for the full
column list). This is the one identity fact every other section below
assumes: Codex data is never merged into or confused with Claude Code data,
it's a parallel, identically-shaped stream distinguished by this enum.

Two writers set a session's `runtime`: `POST /session` (always `codex`) and
hookd's hook path. The hook path takes it from the event's `_runtime` marker,
which the Codex hook client sets to `"codex"` on every event (v0.4.0+); an event
without the marker is `claude_code`. Codex remotes installed from v0.2.4-v0.3.1
send no marker, so the store also treats `codex` as sticky: `UpsertSession` and
`UpsertRosterEntry` (both backends) never overwrite a stored `codex` runtime
with another value. Upgrading the remote is still needed for the marker's other
consumers (wake/nudge routing).

## Installer integration

### `--codex-mode` flag

`lib/installrunner.sh` and the underlying `teamster-install` binary both
accept `--codex-mode={install|none}` (unset = auto-detect, the default):

| Value | Behavior |
|---|---|
| unset (default) | Auto-detect: if `codex` is in `PATH`, wire it; if not, skip silently. |
| `install` | Force-wire. Hard error (install aborts) if `codex` is not in `PATH` — use when the operator knows Codex must be present and wants a missing binary to fail loudly instead of silently skipping. |
| `none` | Skip Codex wiring even if `codex` is present. For operators who want Claude Code only on a host that happens to have Codex installed too. |

`install.sh`'s guided interview does not currently ask about this — it's an
advanced/scripted-install flag only, passed straight through to
`lib/installrunner.sh` and then to `teamster-install`.

### Probe, then wire

`cmd/teamster-install/main.go`'s `run()` calls `probeCodex()` (step 11,
after the Claude Code steps) — `exec.LookPath("codex")` plus `codex
--version`, both graceful. Given a version string (or `--codex-mode=install`
forcing the issue), it calls `wireCodex(basedir, home, storeDSN,
hookServerURL, host, env, otelCodexHTTPPort)`, which sequences, in order:

1. `codexconfig.WriteMCPServers` — the `activity` and `wms` MCP server
   tables (below).
2. `codexconfig.WriteOtelConfig` — only if `otelCodexHTTPPort != 0` (i.e.
   `--otelcol-mode=install`; skipped entirely rather than pointing Codex's
   exporter at a collector that isn't running).
3. `codexconfig.InstallSkills` + `mergeCodexAgentsMD` — skills file-copy and
   the `AGENTS.md`/`AGENTS.override.md` protocol append.
4. `codexconfig.WriteHooks` — the three hook registrations plus their trust
   state.

Every one of these steps writes through `internal/codexconfig`'s shared
backup-then-doctor-gate machinery: a pre-write `.pre-teamster`/timestamped
`.bak` snapshot (via `installbackup`, the same package retrofitted onto the
Claude Code config-write paths in WP2), then `codex --strict-config doctor
--json` gated on `checks["config.load"].status` — never `overallStatus`,
which can fail for unrelated reasons like missing auth. A failing gate rolls
the write back to the pre-write backup; `wireCodex` returns an error rather
than leaving a partially-applied, doctor-failing `config.toml` in place. The
install summary reports one of: `not detected — skipped`, `skipped
(--codex-mode=none)`, or `wired (codex <version>)`.

### MCP servers

Two tables are written, both marker-bounded (`# >>> teamster:mcp_servers.wms
>>>` / `<<< ... <<<`) and `SkipIfPresent` — an operator's own hand-edit to a
previously-written server table survives every subsequent install run:

- `[mcp_servers.activity]` — same no-op activity tools as Claude Code's
  side (`reportActivity`/`setOverallIntent`/`completeActivity`); real
  attribution still comes from the hook client, not this MCP surface.
- `[mcp_servers.wms]` — `wms-mcp`, pointed at `TEAMSTER_STORE_DSN` and the
  hook server URL via an inline `env` table (rendered compact and sorted,
  never a `[mcp_servers.wms.env]` sub-table — both parse identically, this
  is just visual consistency with the rest of the file).

Both tables set `default_tools_approval_mode = "approve"` — the verified
fix for `codex exec`'s silent-cancel-without-a-TTY behavior (`codex exec`
has no TUI to prompt for approval; without this setting every mutating WMS
tool call is silently cancelled, not silently allowed — the failure mode
looks like "the tool didn't do anything," not an error). This is also the
setting the audit-trail note below is about: it removes Codex's
human-in-the-loop confirmation over every mutating tool `wms-mcp` exposes.

The installer never writes `projects.*.trust_level` — that decision is
always the operator's, not this installer's, and is out of scope for both
`WriteMCPServers` and Teamster generally.

### OTEL

Codex gets its own dedicated `otlp/codex` OTLP receiver
(`skel/etc/otelcol.yaml.tmpl`), never sharing a port with Claude Code's
receiver, at `otelCodexHTTPPort` (prior-value-preserving across reinstalls,
`findFreePort(4329)` fallback on first install, computed only when
`--otelcol-mode=install`). The `[otel]` table in `config.toml` is always
rewritten in full (`AlwaysUpsert`, not `SkipIfPresent` like the MCP server
tables) — a stale prior write (changed collector port, flipped otelcol
mode) must be replaced every run, not preserved, because Codex's schema is
narrow enough that a half-stale table is more likely to fail to load than
to harmlessly persist.

Two schema quirks worth knowing if this ever needs debugging: Codex's
`otlp-http` exporter always POSTs to the configured endpoint's bare root
regardless of any path component (live-verified against Codex 0.137.0), and
`protocol` is a **mandatory** key for the `otlp-http` backend, not optional
— omitting it fails config load with `missing field 'protocol' in
otel.metrics_exporter`. `otlp-grpc` was tried and rejected: it never
attempted a TCP connection to the configured endpoint in live testing, so
`otlp-http` is the only backend Teamster ever writes. `exporter`/
`trace_exporter` (logs/traces) are always `"none"` — enabling them
alongside metrics on the same dedicated receiver instance is a collector
startup panic, not merely redundant, and `log_user_prompt` is always
`false` (privacy default; the JSONL rollout tailer already gives Teamster
full local prompt content without shipping it off-host via OTEL too).

### Skills

Skills are delivered by **file-copy** to `~/.codex/skills/<name>/`
(`codexconfig.InstallSkills`), **not** the Codex plugin system
(`.codex-plugin/plugin.json` + `agents/plugins/marketplace.json`, installed
via `codex plugin marketplace add`/`codex plugin add`). This was an
empirical finding, not a preference: registering a Codex plugin cannot be
done by hand-writing `config.toml` the way MCP servers can — it requires
shelling out to the `codex` binary itself, whose plugin-cache
implementation is internal and under active refactor across Codex releases.
File-copy has no such dependency and was verified working for both plain
skill discovery and `agents/openai.yaml`'s `policy.allow_implicit_invocation`
suppression. The plugin-shaped assets are still shipped
(`skel/lib/codex-plugin/`, `skel/lib/.agents/`) as a documented fallback if
a future work package wants the plugin system's namespacing/uninstall
visibility instead — they are not wired up as of v1.

Each install is a full remove-then-copy per skill directory (not a
marker-bounded merge like `config.toml`) — skills are pure Teamster-
generated content with no "the operator hand-edited this" case worth
preserving. Some skills are ambient-discoverable by default; others carry
"Explicit invocation only — mention `$skill-name`" in their frontmatter
description (mirroring Claude Code's `disable-model-invocation`) — an open
"list your skills" prompt will only surface the ambient ones, which is
by design, not a bug (confirmed in Phase C testing: `teamster-solo`/
`teamster-tags`/`teamster-review` are explicit-only; `teamster-status` is
ambient).

`start` is a fifth skill, added after the initial four to give Codex a
discoverable front door analogous to Claude Code's `/teamster:start` —
Codex has no slash-command namespace, but a skill directory literally named
`start` gets the trigger `$start` for free, since the trigger is just the
directory name under `~/.codex/skills/`. It ships ambient (like
`teamster-status`) and is a thin pointer: its `SKILL.md` tells the agent to
read and follow the sibling `teamster-solo` skill inline rather than
duplicating that flow.

`teamster-solo` also gives the session a team name, mirroring Claude Code's
solo flow (session-protocol Steps 4a/4b): it generates a name from the focus
slug, calls the roster server's `registerPeer(agent_name="", runtime="codex",
relationship="lead", team_name=...)` once as the lead, verifies it with
`getRosterEntry`, and stamps `team:<name>` on the strategic Outcome. No
`session_id` is passed: Codex sends its session in `x-codex-turn-metadata` on
every MCP call, and hookd uses that to update the lead's existing roster row
and `sessions.team_name`. The step is skipped, with a note to the operator, when
the roster server is unreachable. Codex subagents never call it. Because
skills are fully re-copied on every install, existing hosts pick this up on the
next install or `install-remote` with no restart; sessions already running keep
the old text until their next `$teamster-solo`.

### Hooks channel

Codex reads hook registrations **only** from inline `[[hooks.<Event>]]`
TOML tables in `config.toml`. A `hooks.json` file (in `CODEX_HOME` or a
project's `.codex/`, flat or `{"hooks": {...}}`-wrapped) is accepted by the
config loader without error but **never fires** — verified across multiple
attempts, in both the TUI and `codex exec`. Its mere presence also adds a
measurable latency tax to `codex exec` (roughly 2-3x baseline, several
extra seconds, observed consistently on retest); an earlier finding
characterized this as a hard ~30s hang, which did not reproduce reliably —
treat it as "adds latency, provides no function," not as a guaranteed hang
to a specific timeout. Teamster never writes `hooks.json`; only the TOML
form, and this doc should not repeat a specific hang duration as fact.

**Verified baseline vs. current builds.** Statements below about hook
events and behavior were live-verified against Codex 0.137.0, the pinned
baseline. Codex auto-updates itself and Teamster does not pin it, so hosts
commonly run newer builds (0.142.5 has been observed). Anything not
re-verified on a newer build is historical investigation context, not a
supported-behavior guarantee.

Ten hook events exist in Codex 0.137.0, all PascalCase (`SessionStart`,
`SubagentStart`, `PreToolUse`, `PermissionRequest`, `PostToolUse`,
`PreCompact`, `PostCompact`, `UserPromptSubmit`, `SubagentStop`, `Stop`).
Teamster's v1 installer registers three: `SessionStart`, `PreToolUse`,
`PostToolUse` (`codexconfig.TeamsterHookSpecs`), each pointed at
`python3 <basedir>/lib/hook/codex-hook.py` with matcher `.*` (every event,
every tool — the live feed wants everything) and a 10-second timeout. The
command is written (hub: `codexconfig.TeamsterHookSpecs`; the remote Python
installer writes `<--python3 interpreter or sys.executable> <path>`,
shell-quoted) as an explicit interpreter-plus-path invocation, not a bare
path relying on the shebang/executable bit, since Codex's hook execution
was confirmed live to handle a multi-word command string correctly — this
removes any dependency on the installer preserving the executable bit.
The command carries no `/usr/bin/env K=V` prefix: Codex hooks have no `env`
field, so the hook finds the hub itself (see "Where the hook finds the hub"
below). On a Windows remote, Codex runs hooks through PowerShell (`pwsh`
preferred), where a quoted program token fails; the installer can
also write a `commandWindows` key pointing at an unquoted, space-free
`<teamster_dir>\bin\codex-hook.cmd` launcher, which works under cmd, pwsh and
powershell alike. On Windows Codex substitutes `commandWindows` for `command`
at discovery, before the trust hash is computed, so the hash covers the
effective command only; `command` stays the POSIX form. The remote installer
emits `commandWindows` only when it runs on Windows or is given
`--hook-launcher-windows`; POSIX remotes get none. Generating and staging
`bin\codex-hook.cmd` itself is not in the Phase 0 code and is Phase 2 work.
`codex-hook.py` is pure-stdlib Python (client-side components avoid
requiring a Go toolchain on hosts that only run Codex, the same reasoning
that keeps `teamster.py` in Python) and imports `teamster.py`'s redaction
and error-logging helpers directly, so the two files must ship together in
`lib/hook/`.

#### Where the hook finds the hub

`codex-hook.py` resolves the host label and hookd URL itself, in this order,
first hit wins: the environment (`TEAMSTER_HOST`, `TEAMSTER_HOOK_SERVER_URL`),
then `<basedir>/etc/teamster-remote.json` (`host`, `hub_url`; written by
`remote-setup.sh` before the Codex step), then `<basedir>/etc/teamster.yaml`
(`hookd.port` only), then the hub-local default (this host's name, port 9125).
This replaces the old inline `env` prefix on the hook command. The scraper and
context subscriber are not covered by this chain; they read the environment.

#### Hook output

`codex-hook.py` POSTs each event to hookd (2-second timeout, always exit 0,
fail-open) and reads hookd's JSON response (capped at 4 KiB). It prints to
stdout on exactly two events; both shapes were verified live on Codex 0.159.3
and 0.167.0:

- **PostToolUse**: a non-empty `additionalContext` is printed as
  `{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":"..."}}`.
  Codex places it in the model's context at the next tool boundary. This is
  how the mailbox line ("mailbox: N item(s) waiting — call
  `mailbox_checkin`") reaches a busy Codex agent.
- **Stop**: `decision == "block"` is printed as
  `{"decision":"block","reason":"..."}`. Codex continues the turn with the
  reason as a new prompt, so mail that arrived during a tool-less stretch is
  handled before the turn ends.

Every other event prints nothing. In particular `PreToolUse` and
`UserPromptSubmit` output is only schema-documented for Codex, so it is not
echoed: the focus-absent nudge, pressure nudges and queued WMS warnings that
hookd attaches to those events are still not delivered to Codex agents. After
`wms_claimWorkUnit` a Codex agent must call `wms_setFocus` itself.

The installer registers five hooks: `SessionStart`, `PreToolUse` and
`PostToolUse` (matcher `.*`), plus `UserPromptSubmit` and `Stop` (no matcher).
Remotes get all five; the idle wake over the app-server socket is hub-only.
Codex reads its config at daemon start, so **the Codex daemon must be
restarted** after an install or upgrade for the two new hooks to load and
fire. The trust hashes of the three original hooks are unchanged.

Hooks require a one-time trust step Codex normally does interactively via
its TUI. Teamster's installer writes the trust block directly — no TUI, no
`--dangerously-bypass-hook-trust` flag needed — as
`[hooks.state."<absolute-config-path>:<event_snake_case>:0:0"] trusted_hash
= "sha256:..."`. The key and hash are taken from Codex itself where
possible: the Python installer (`remote-codex-setup.py`) starts
`codex app-server` over stdio, sends `initialize`, `initialized` and
`hooks/list`, and uses each listed hook's `key` and `currentHash` verbatim,
matched on event plus effective command. That also gives the real group
index, which is not always `0` when the operator already has hooks of their
own on the same event. It first writes the registrations with a locally
computed state block (so the doctor gate has something to check), then
re-lists, rewrites the state block if codex disagrees, and warns when a hook
is untrusted or missing from the listing. If `codex app-server` cannot be
started or does not answer, the local port described next is the fallback
(verified equal to codex 0.174.0). The local hash is computed purely from the hook's own definition
(event name, matcher, command string, timeout — canonicalized to sorted
JSON, then sha256'd) and is **not** sensitive to the config file's path;
only the *lookup key* (the state table's name) embeds the absolute config
path, so a trust block must be written under the exact final install path
to ever be found, but the hash itself can be computed and written by an
installer with zero interaction. Any later change to the hook's
command/args/timeout/matcher silently invalidates that hash — no error, no
prompt, the hook just silently stops being trusted — so
`codexconfig.WriteHooks` re-derives and re-writes both the registration and
the trust-state block on every install run to self-heal this rather than
assuming a prior trust grant still applies.

### AGENTS.md merge

`mergeCodexAgentsMD` appends a Codex-specific protocol block to
`AGENTS.md` (or `AGENTS.override.md`, whichever the operator's Codex config
targets), keyed by the heading marker `## Getting Started with Teamster
(Codex)` — idempotent (checks for the marker before appending) but not a
removable section like `config.toml`'s marker pairs; see Uninstall below
for how to reverse it. The content mirrors Claude Code's `CLAUDE.md`
protocol append (activity feed, focus discipline) adapted for the fact that
Codex has no Agent Teams layer — every Codex session runs solo, and its
subagents (where used) are ephemeral spawn-wait-collect calls, not
persistent teammates.

## Known limitation: deferred MCP tool loading on newer Codex builds

**The behavior.** Codex CLI has an internal feature flag,
`tool_search_always_defer_mcp_tools`, that gates whether MCP tools
(`wms_*`, `reportActivity`/`setOverallIntent`/`completeActivity`, etc.) are
directly callable or defer-loaded behind a client-side tool search the model
must run itself. When the flag is on, a tool that was never surfaced by a
search is **hard-uncallable** — not merely discouraged: an operator VM triage
confirmed at the wire level that the model never even emitted a
`tools/call` attempt for a non-surfaced tool, because it simply wasn't in the
model's declared function set. The `wms` server has 34 tools regardless of
this flag; the flag only changes how many of them a given turn can see
without searching first.

**The version story.** This kit is pinned and verified at Codex **0.137.0**,
where `tool_search_always_defer_mcp_tools` is off and all 31 `wms` tools are
directly callable with no search step — confirmed live, twice (a raw
JSON-RPC probe against the real `wms-mcp` binary, and a real `codex exec`
session), both returning the complete 31-tool catalog with no losses. An
operator VM running a **0.142.5** build (which Codex had auto-updated itself
to — Teamster does not pin or manage the Codex CLI version) showed the flag
baked in as `true`. Reproduced in an isolated container built to match
0.142.5's exact behavior (`codex features list` byte-identical to the VM's),
confirming this is a real, version-gated Codex change, not anything specific
to the operator's host or something Teamster's installer wrote.

**No config override exists.** Three independent attempts to flip the flag
back off were all silently ignored (no parse error, no effect on the reported
state): `-c features.tool_search_always_defer_mcp_tools=false`,
`--disable tool_search_always_defer_mcp_tools`, and a persistent
`[features]` table written directly into `config.toml`. This is not a
settings problem an installer or operator can work around — it is baked into
the binary at this version.

**The mitigation — search-style guidance, not a code fix.** There is no lever
Teamster's installer can pull to restore direct tool visibility, so the
mitigation is prompting discipline, burned into `AGENTS.md`/
`AGENTS.override.md` by `mergeCodexAgentsMD` (see AGENTS.md merge above): a
query that reads as natural language describing the intended action —
"create a new outcome," "tag entities," "update work unit status" — reliably
surfaces a substantial subset of the catalog (17-20 of 31 tools observed
across query variations). A query that is a bare tool name or a `wms_`
prefix with no descriptive framing reliably returns **zero** results —
exactly the shape of query that produced the VM's original "5 tools" report,
and exactly the shape `AGENTS.md` now tells every fresh Codex session to
avoid. Recall is not total even with good query style: **7 of 31 tools never
surfaced across every query variation tried** in this kit's own testing
(`wms_addDependency`, `wms_removeDependency`, `wms_getFocus`,
`wms_getHistory`, `wms_getTimeline`, `wms_listBlockers`,
`wms_listDependents` — skewing toward dependency-management and
read/history tools). Whether that remaining gap is a hard ceiling or a
further query-phrasing/limit artifact is unsettled; `AGENTS.md`'s guidance to
retry with different descriptive wording before concluding a tool doesn't
exist is the best mitigation this kit can offer without a Codex-side fix.

**What's still verified intact at 0.142.5.** The identity and ledger paths
this kit's acceptance criteria gate on do not depend on direct tool
visibility: `x-codex-turn-metadata` (WP1's session-identity mechanism) is
still present and correct on every `tools/call` that does get made — a real
`wms_createOutcome` call in the 0.142.5 reproduction container carried
correct turn metadata and produced a real, attributed outcome. `codex-scraper`
parsed a 0.142.5 rollout file cleanly in dry-run mode with no schema-mismatch
warnings — the tool-search mechanism is additive to the rollout format
(new `response_item` types), not a change to the `token_count`/
`session_meta`/`turn_context` shapes the tailer depends on. This limitation
is a **discovery/enumeration UX gap**, not a regression in WMS attribution or
cost capture.

**Evidence:** `research/evidence-round3/wp7-vm-triage/` in the
teamster-codex-kit — `README.md` (0.137.0 baseline, 31/31 tools, the
free-text-self-report methodology caveat) and `0142-causal/README.md` (the
causal reproduction, the three override attempts, and the four search-query
mitigation runs).

## Audit trail limits on default-approve

This installer writes `default_tools_approval_mode = "approve"` for both
`[mcp_servers.activity]` and `[mcp_servers.wms]` (see MCP servers above) —
the verified fix for `codex exec`'s silent-cancel-without-a-TTY behavior.
That setting removes Codex's human-in-the-loop confirmation over every
mutating WMS tool it exposes (roughly 20 tools reachable by prompt-
injectable repo content: status/outcome/work-unit transitions, tagging,
dependencies, focus, phase, work-unit assignment/claim, creation, and
rename). `default_tools_approval_mode` is set once per MCP server, not per
tool, so a newly-added mutating tool (like the two rename tools below)
inherits the same audit-trail-limited approval automatically — no installer
or permissions config change is needed to cover it. The audit trail an
operator would lean on to reconstruct what happened after the fact covers
that surface unevenly:

- **4 tools write a session-attributed `wms_journal` entry**:
  `wms_updateStatus`, `wms_updateOutcomeStatus`, `wms_updateWorkUnitStatus`,
  `wms_claimWorkUnit` (all routed through `EngineImpl.OnStatusChange`).
  `JournalObserver` correctly carries `SessionID`/`AgentName`/`Host` — a
  Codex-originated mutation through one of these four is fully attributable
  to the Codex session UUID.
- **2 tools leave a session-attributed trace outside `wms_journal`**:
  `wms_createOutcome` and `wms_createWorkUnit` stamp
  `OriginSession`/`OriginHost`/`OriginAgent` directly on the entity row and
  open a session-attributed `wms_intervals` record (`store.OpenEventRecord`)
  — arguably better-traced than the four journaled tools, just not in the
  journal table an investigator would check first.
- **4 tools leave a trace, but not a session-attributed one**:
  `wms_tagEntity` (an `entity_tags` row with `source` and `applied_at` —
  records *how* the value was set, not *who* set it); `wms_untagEntity`,
  `wms_snapshotEntityTags`, and `wms_rollbackTags` (all write/read a
  tag-steward JSONL snapshot carrying entity/tag/old-value data with no
  session, agent, or host field at all).
- **10 tools leave no durable trace of the caller at all**:
  `wms_addDependency`, `wms_removeDependency`, `wms_assignWorkUnit`,
  `wms_setFocus`, `wms_defineTag`, `wms_retireTag`, `wms_unretireTag`,
  `wms_describeTag`, `wms_renameOutcome`, `wms_renameWorkUnit`. None of their store calls are
  passed session, host, or agent identity, and no other record captures it.
  The two rename tools are a plain `UPDATE ... SET title = ?` with no
  observer/journal wiring — same persistence shape as `wms_setFocus`, whose
  code they were templated from.
- **`wms_setPhase` is a distinct, sharper risk than "no trace": it can
  produce a misattributed one.** It doesn't create a new record — it
  updates the `phase`/`phase_source` columns on the `wms_intervals` row an
  earlier `wms_updateWorkUnitStatus` call opened (`UPDATE wms_intervals SET
  phase=?, phase_source=?, ... WHERE id=...`, never touching
  `session_id`/`agent_name`/`host`). That row's identity columns still show
  whoever opened the interval, not whoever declared the phase — a
  reasonable-looking but potentially wrong answer if a different session
  calls `setPhase` later. This is a false positive, not an absence, and
  merits its own note rather than folding into the "no record" bucket: the
  two failure modes call for different mitigations (fill in a gap vs. stop
  trusting a misleading field).

Net effect: default-approve's human-gate removal is well backstopped for
status transitions and entity creation (5 of ~18 tools, all
session-attributed), partially backstopped for tag operations (4 tools,
provenance without identity), essentially unbackstopped for
dependency/focus/assignment/tag-vocabulary operations (8 tools), and
actively misleading for one (`setPhase`). This is a pre-existing shape in
`internal/wms`/`internal/mcp/wms`, not something Codex support introduced —
it applies identically to Claude Code — and closing the gap is tracked
separately (WMS outcome `wms-journal-coverage`, not gated on Codex support
v1). Operators who want a stronger audit posture before enabling
default-approve should be pointed at the JSONL rollout tailer (codex-scraper,
below) and the hooks channel (above) as the two channels that do carry full
session identity and tool-call payloads for every mutating call today,
regardless of which of the categories above the specific tool falls into.

## codex-scraper — the Codex cost/ledger tailer

`codex-scraper` tails Codex CLI rollout JSONL files
(`~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl` and
`~/.codex/archived_sessions/*.jsonl`) and is the **sole writer of Codex cost
data**: it POSTs per-`token_count`-event telemetry rows to hookd's
`/telemetry` endpoint (the same contract `token-scraper` uses for Claude
Code) and upserts the Codex `sessions` row (via hookd's `POST /session`; see
"Design note for reviewers" below; `codex-context-subscriber` is a second,
identity-only `/session` writer, see its section), because hookd's hook-event
pipeline never fires for Codex and WMS/cost attribution must not depend on
Codex hooks (a separate, optional component) being installed or trusted.

It is a **oneshot** binary driven by a systemd timer (`teamster-codex-scraper.timer`,
every 10 minutes) — not a daemon like `token-scraper`. Each run processes
whatever new bytes have appeared since its last run, using a persisted
per-file byte-offset cursor (`$BASEDIR/var/codex-scraper-cursors.json`),
and exits.

### Requirements / configuration

| Env var | Required | Purpose |
|---|---|---|
| `TEAMSTER_HOOK_SERVER_URL` | No (defaults to `http://localhost:9125/event`) | Base hookd address; `/telemetry` and `/session` are derived sibling endpoints on the same host/port. The scraper reads this env var only; it does not read `teamster-remote.json`. |
| `CODEX_HOME` | No (defaults to `~/.codex`) | Root of the Codex CLI's session data. |
| `TEAMSTER_TELEMETRY_URL` | No (derived) | Override for the ledger-row POST endpoint; derived from the hook server URL exactly like `token-scraper`. |
| `TEAMSTER_SESSION_URL` | No (derived) | Override for the sessions-row upsert endpoint (`POST /session`); derived from the hook server URL the same way. |
| `CODEX_SCRAPER_SESSION_ROOTS` | No | Comma-separated override of the directories walked for `*.jsonl` (testing/isolation only). |
| `SCRAPER_DRY_RUN` | No | `true`/`1` logs derived rows instead of POSTing/upserting — no writes anywhere. |

`codex-scraper` does **not** read `TEAMSTER_STORE_DSN` — both the ledger POST
and the sessions-row upsert go through hookd's HTTP surface now (see "Design
note for reviewers" below for why this changed from v1's original
direct-store design). This is true for the hub-local Go binary and the
Python remote port alike; neither opens a store connection.

Graceful on a host with no `codex` CLI installed: the timer still fires, the
binary finds no rollout files under `$CODEX_HOME`, and exits 0 every run.

### What it derives, and how

- **Session identity** (`sessions.runtime='codex'`, `cwd`, `model`,
  `originator`, `cli_version`) comes from each file's `session_meta` (first
  line) and subsequent `turn_context` records (model can change turn to
  turn; the tailer keeps the last-seen value).
- **Ledger rows** (`token_ledger`) come from `event_msg.token_count` events'
  **`last_token_usage`** field only — never `total_token_usage`, which is
  cumulative across the whole session and would double-count on every
  subsequent event if summed.

  **`cached_input_tokens` and `reasoning_output_tokens` are SUBSETS, not
  additional tokens** — verified against live evidence: `total_tokens ==
  input_tokens + output_tokens` always, with the cached/reasoning fields
  never adding to that sum (an earlier version of this tailer got this
  wrong and double-counted/overcounted; caught in review before merge).
  Derivation fed to `pricing.ComputeCost(model, inputTokens, outputTokens,
  cacheReadTokens, cacheWriteTokens)`:
  - `inputTokens` = `input_tokens - cached_input_tokens` (the uncached
    remainder, billed at the full input rate)
  - `cacheReadTokens` = `cached_input_tokens` (billed at the cheaper
    cache-read rate)
  - `outputTokens` = `output_tokens` as-is — `reasoning_output_tokens` is
    already inside this number (OpenAI bills reasoning at the output rate
    by inclusion, not by adding it again) but is also stored in its own
    `token_ledger.reasoning_output_tokens` column for raw-count fidelity
  - `cacheWriteTokens` = 0 always (no Codex/OpenAI equivalent)

  This differs from Claude Code's transcript semantics, where
  `input_tokens` already excludes cache reads — the tailer does not reuse
  `token-scraper`'s bucket-handling assumptions. A runtime sanity check
  logs loudly if `total_tokens != input_tokens + output_tokens` for a given
  event (a signal upstream semantics have drifted).

  **Known upstream quirk (openai/codex#20981):** some internal Codex
  sub-tasks (e.g. an auto-review pass) report the literal model string
  `"codex-auto-review"` in `turn_context` instead of the real underlying
  model. The tailer ignores that sentinel and keeps whichever real model
  was last seen, rather than mispricing the turn against a non-existent
  model ID.
- **message_id** (the ledger's dedup/idempotency key) is manufactured as
  `codex:<session_id>:<sequence>`, since Codex's `token_count` events carry no
  content-derived unique id the way Claude's `message.id`+`requestId` do.
  Sequence numbers are derived purely from scan order, which is why this
  survives a full re-scan (see Retention below) without double-counting.
- **No fresh-vs-resume discriminator exists in rollout JSONL, and the tailer
  doesn't need one.** `session_meta` does carry a `source` field (e.g.
  `"exec"` — the entry-surface the session was launched through), but there
  is exactly ONE `session_meta` record per file even after `codex exec
  resume` appends a second turn — the plan's "discriminate via `source`
  (startup/resume)" language describes the separate **hook** `SessionStart`
  stdin payload (a hooks-channel concern, above), not anything present in
  rollout JSONL content. The tailer's scan-order sequence-number design
  (above) needs no such discriminator regardless — every `token_count`
  event is ledgered independently of whether its turn came from the
  original launch or a later resume.

### Subagent attribution (Codex `thread_spawn`)

Codex has no persistent Agent-Teams layer — a Codex session is solo — but
Codex 0.142.x's `thread_spawn` feature lets a session spawn ephemeral
subagents, and each subagent runs as its own *thread* with its own rollout
file. The tailer attributes that subagent spend to the parent session rather
than stranding it as an orphan:

- A subagent file's `session_meta` carries `id` = the subagent's own thread
  UUID, `session_id` = the **root** thread's id, and `parent_thread_id` = the
  spawning thread's id (a top-level file has `id == session_id` and no
  `parent_thread_id`). Codex 0.160.0 adds `thread_source` and
  `agent_nickname`. Verified live (chunk evidence). Codex 0.137.0's
  `session_meta` has no `session_id` field at all, so the tailer **falls back
  to `id`** — which also makes top-level 0.142.x files (`session_id == id`)
  behave identically either way.
- **Ledger rows and the `sessions` upsert use the root-resolved id**
  (`session_meta.session_id`), so a subagent's cost books under the **same
  `session_id` as the root thread's own focus intervals**. `rollup`'s existing
  `temporal_join` / `temporal_join_lead_session_fallback` machinery then
  attributes it like any other message in that session. This scraper-time
  resolution is the **single point** of child→parent mapping — no rollup-side
  mapping is added, because a second resolution layer would double-attribute
  (subagent message timestamps fall entirely inside the parent's focus
  windows, so the existing temporal join is sufficient on its own).
- **`message_id` stays keyed by the file's own thread id**, not the shared
  `session_id` (`codex:<thread-id>:<seq>`). Keying on `session_id` would let a
  parent file's `seq 1..N` and a subagent file's `seq 1..M` collide onto the
  same key, and the `uq_message` upsert would silently swallow one file's rows.
- **`agent_name`** follows the identity rule defined once in
  `skel/doc/specs/semantic-conventions.md` §10.3 (Codex subagent thread model):
  `@<nickname>` (e.g. `@Avicenna`) for a subagent, `""` for parent/direct
  spend. The `sessions` primary key `(session_id, agent_name)` lets a
  subagent's `(root, @nickname)` row coexist with the root's `(root, "")` row
  exactly like a Claude Code teammate. The thread's own id is stored in
  `agent_roster.agent_id`.
- **Registration.** For a subagent file the scraper's `POST /session` carries
  `relationship: "subagent"` and `agent_id` (the thread id); hookd derives
  `parent_ref` (the root thread's roster row) and `team_name` from the root
  row. `UpsertRosterEntry` keeps an existing `parent_ref`/`team_name`/
  `agent_id` when a later post omits them. The scraper alone registers a
  subagent up to 10 minutes after it started; the hub's
  `codex-context-subscriber` posts it immediately (see its section).
- **Guardian (auto-review) threads.** A `thread_source == "guardian_review"`
  rollout (Codex 0.174.0+) registers nothing; its ledger rows are booked under
  the parent thread's `agent_name` and priced at the parent's model (its own
  rollout only names the `codex-auto-review` sentinel). If the parent file has
  not been scanned yet the row waits (logged once) and is retried; see
  semantic-conventions §10.3. A nameless subagent is `@` + the last 8
  characters of its thread id.
- **Limitations.** `agent_path` is not used (not on the app-server `Thread`,
  so the subscriber could not derive it); depth-2 subagents' `parent_ref`
  points at the root thread, not the intermediate subagent; remote hosts are
  scraper-only, so a subagent there appears with up to 10 minutes of latency.

**Upgrading a pre-release install scraped by a pre-fix build.** This fix
changed how `session_id` / `message_id` / `agent_name` are derived. Rows a
**pre-fix** `codex-scraper` already wrote booked subagent threads as orphan
sessions, and incremental polling won't re-read those bytes to heal them. To
repair such an install: reset the scraper cursor for the affected rollout files
(delete or trim `var/codex-scraper-cursors.json`) so the next run re-scrapes
them under the parent `session_id`, then run `rollup --sweep --reallocate`
once. `--reallocate` clears every attribution row not allocated to a real
entity (`entity_type=''` — the `unallocated` bucket plus `sweep_skipped`
give-up markers) and re-derives it, leaving rows that already carry a real
entity structurally untouched (so the parent's allocated cost is never
disturbed). An automatic `rollup --sweep` from `teamster-rollup.timer` firing
in between is harmless — whatever method it leaves the re-scraped rows in, the
one-time `--reallocate` still clears and re-derives them. This applies **only
to pre-release test installs** — the first shipped build derives identity
correctly from the start, so fresh sessions never need a reallocate.

### Schema additions (mysql migration v51 / sqlite v51, additive-only)

- `sessions`: `runtime` (default `'claude_code'`), `cwd`, `model`, `originator`,
  `cli_version`.
- `token_ledger`: `runtime` (default `'claude_code'`), `reasoning_output_tokens`.

The `runtime` enum is `{claude_code, codex, unknown}` (identity-mapped to
OTEL `source` labels). Existing Claude Code rows are unaffected (all new
columns default to `'claude_code'`/empty/0). The golden-schema fixture was
regenerated at `testdata/golden_schema_v51.txt`.

### Known blind spots (v1)

- **`--ephemeral` Codex runs are invisible.** Codex skips persisting the
  rollout file entirely for `--ephemeral` sessions — there is nothing on
  disk for the tailer to read. Not chased in v1; document as a known gap.
- **No persistent Agent Teams.** Codex has no persistent teammate layer, so
  there is no team-mode wiring in v1 (operator decision). Ephemeral
  `thread_spawn` subagents ARE attributed to their parent session — see
  Subagent attribution above; parent/direct spend carries `agent_name=""`,
  subagent spend carries `@<nickname>` (semantic-conventions §10.3).
- **MCP tool-call activity is parsed but not yet shipped as telemetry.**
  `event_msg.mcp_tool_call_end` (server/tool/args/duration/result, branching
  correctly on `result.Ok` vs `result.Err` — a cancelled/denied call is an
  `Err`, same event type as a success) and `response_item.function_call`
  (non-MCP tools like `exec_command`) are understood and unit-tested for
  correct parsing, but there is no wire contract yet to turn them into a
  Teamster activity-feed signal. That's a real feature gap (parity with
  Claude Code's hook-derived tool-call feed), not a correctness risk — flag
  for a future work package if per-tool-call Codex visibility is wanted
  independent of hooks.

### Retention / archive behavior (characterized live, zero model tokens)

`codex archive <session_id>` **moves** the rollout file from
`sessions/YYYY/MM/DD/rollout-*.jsonl` to a flat `archived_sessions/rollout-*.jsonl`
(same filename, no content change); `codex unarchive` moves it back,
reconstructing the `YYYY/MM/DD` path from the timestamp embedded in the
filename. The tailer's file discovery walks both trees, so an archived
session is picked up at its new location automatically. Because the
tailer's cursor is keyed by absolute path, a move loses the persisted byte
offset and forces a full re-scan of that file's content from byte 0 —
harmless: the derived `message_id`s are content-position-based, so a re-scan
reproduces the identical keys already in `token_ledger` and the unique-index
upsert makes the re-insert a no-op (verified by
`TestProcessFile_ArchiveRescanIdempotent`). `history.max_bytes` truncation is
handled the same way `token-scraper` handles file rotation: if the file on
disk is smaller than the persisted cursor offset, the cursor resets to zero.

### Design note for reviewers: sessions upsert is HTTP, not direct-store

v1 originally shipped the Codex sessions-row upsert via a **direct
`store.Open(TEAMSTER_STORE_DSN)` connection** (the same pattern `classify`
and `rollup` use for work outside hookd's narrow HTTP surface), reasoning
that direct-store access for a periodic Go binary was an established pattern
and avoided extending hookd's wire contract for a low-frequency, non-batched
write. **That decision has since been superseded.**

When remote Codex support was designed, the hub-local direct-store path
turned out to be the wrong long-term shape: a Codex **remote** (by analogy
with Claude Code's hub/remote model) cannot open `TEAMSTER_STORE_DSN`
directly — the exact reason `token-scraper.py` POSTs to `/telemetry` instead
of writing MySQL itself. Rather than maintain two sessions-upsert code paths
(direct-store for the hub, HTTP for remotes), hookd grew a **`POST
/session`** endpoint (`src/internal/server/session.go`) that wraps
`store.UpsertSession` behind `store.ValidateSession` — the same validation
function both a direct-store caller and an HTTP caller are now held to — and
**the hub's own Go `codex-scraper` was migrated to use it too**, not left on
the old direct-store path. One code path, continuously exercised by the hub
itself, not just by a future remote tailer.

Practical effect: `codex-scraper` (hub-local Go binary or the Python remote
port) no longer reads `TEAMSTER_STORE_DSN` at all — both the ledger POST and
the sessions-row POST go through hookd. `POST /session` is synchronous and
unbatched (one call per scraper run, not one per `token_count` event like
`/telemetry`), so it doesn't need `/telemetry`'s queue/fallback-spool
machinery. It's telemetry-quiet by construction (no feed event, no SSE
publish — matching the pre-existing quiet `s.obsStore.UpsertSession` call in
the `Stop` handler) and is rejected by a read-only hookd (replica) exactly
like `/telemetry` and `/mcp/*` — point a Codex install, hub-local or remote,
at a real hub, never a replica.

## codex-context-subscriber — Codex context-window gauge

Codex sessions used to show 0% context in `ctop`: nothing reported context for
them (the statusLine channel is Claude Code only) and the health-collector fell
back to a Claude-sized heuristic. `codex-scraper` stays the **sole writer of
Codex cost data**; context fill now has a second, separate writer,
`codex-context-subscriber` (`skel/lib/scripts/codex-context-subscriber.py`,
pure-stdlib Python 3, a long-lived daemon rather than a timer oneshot). The
sessions row is likewise no longer scraper-only: both write it via hookd
`/session` (see "Session registration" below).

### Mechanism

Codex runs one shared per-user app-server daemon. Its control socket is
`$CODEX_HOME/app-server-control/app-server-control.sock` (default
`CODEX_HOME=~/.codex`); the path is a mode-600 symlink to
`/tmp/codex-daemon-<uid>/<hash>` whose target changes whenever the daemon
restarts, so the subscriber resolves it afresh on every connect. The transport
is WebSocket over the unix socket: an HTTP Upgrade `GET /rpc`, then one
JSON-RPC message per text frame. On every `thread/tokenUsage/updated
{threadId, turnId, tokenUsage: {total, last, modelContextWindow}}` the
subscriber POSTs to hookd's `/context`.

**Subscription model.** The subscriber holds a subscription on a thread only
while that thread is Active. Resuming a thread pins it in the daemon, and
pinning every loaded thread would change the daemon's thread lifecycle
(idle threads would never unload), so a subscription is taken only when
needed and dropped as soon as it is not.

- *Startup:* `initialize` -> `initialized` -> `thread/loaded/list` ->
  `thread/resume {threadId}` for each loaded thread (it does not pass
  `excludeTurns`; the resume result embeds the full turn history, hence the
  frame cap below) -> wait up to 1.5s for the replayed
  `thread/tokenUsage/updated` -> POST it -> `thread/unsubscribe`, unless the
  thread is Active.
- *Steady state:* `thread/status/changed` to active resumes the thread (and
  keeps it subscribed); to idle, notLoaded or systemError unsubscribes.
  `thread/closed` drops the thread. `thread/started` takes a one-shot
  snapshot (resume, replay, unsubscribe) unless the thread is already active;
  on Codex 0.160 no `thread/started` notification was observed in a live
  capture, and new threads (including subagents) were discovered via the
  `thread/status/changed` active broadcast, which is the path that matters in
  practice. Ephemeral threads are skipped entirely.

It is **passive**: it never answers server-to-client requests (approvals and
the like — first responder wins, and a silent listener must not be able to
answer an operator's prompt); it only pongs WebSocket pings. With no Codex
daemon socket present it idles with exponential backoff (1s doubling to a 30s
cap, reset after a successful `initialize`), so it is a harmless no-op on a
host without Codex.

Robustness: WebSocket frames (and reassembled fragmented messages) are capped
at 64 MiB — a `thread/resume` result was ~0.7 MB for a long thread on chunk
and multi-MB is plausible — and a larger frame drops the connection. POSTs are made by a worker thread that coalesces
to the latest body per `(session_id, agent_name)`, so a slow hookd can never
stall the socket read loop or grow an unbounded queue. `CODEX_CTX_DEBUG=1`
logs every frame sent and received.

### Contract

Context fill is `tokenUsage.last.totalTokens / modelContextWindow` — the same
quantity Codex's own `/status` meter uses, minus Codex's 12k baseline
adjustment. `tokenUsage.total` is cumulative billing and is deliberately not
used. The POST body to `/context`:

```json
{"session_id": "<sessionId or threadId>", "agent_name": "" | "@<name>", "host": "...",
 "context_window_size": <modelContextWindow>, "total_input_tokens": <last.totalTokens>,
 "used_percentage": <pct>, "model": "<if known>",
 "runtime": "codex", "context_source": "codex_appserver",
 "statusline_json": <raw params>}
```

`session_id` is the thread's `sessionId` (falling back to its own id), as in
`codex-scraper`. `agent_name` follows the shared identity rule in
`skel/doc/specs/semantic-conventions.md` §10.3, applied to the app-server
`Thread` fields (`parentThreadId`, `threadSource`, `agentNickname`,
`agentRole`), so the context row lines up with the scraper's cost row. `host`
is the short hostname (`TEAMSTER_HOST` overrides). `used_percentage` is
clamped to [0, 100] in the subscriber, since `last.totalTokens` can exceed the
window at peak pressure.

Known limitation: the Go `codex-scraper` records the unshortened
`os.Hostname()`, so on a host whose hostname is an FQDN the `host` values
differ; reconciling that is deferred.

### Session registration

The scraper only runs every 10 minutes, so on its own a subagent would
register after most are finished. The subscriber therefore also POSTs hookd's
`/session` (default: the `/context` URL with `/context` replaced by
`/session`; `--session-url` overrides) for every non-ephemeral thread it
learns, with the same identity fields as
the scraper (`session_id`, `agent_name`, `host`, `username`, `runtime=codex`,
`cwd`, `model`, `originator`, `cli_version`) plus `relationship`
(`lead` / `subagent`) and `agent_id` (the thread id). It posts
unconditionally on `thread/started`, on `thread/resume` only when the thread
is active (an idle snapshot resume does not register, so a reconnect or a
`--once` run never bumps `last_seen` or `status` of idle threads), and as a
heartbeat at most once per 60 s per active thread (on
`thread/tokenUsage/updated`) so
`sessions.last_seen` keeps the row live instead of letting it go stale while
the agent works; this also keeps Codex lead rows live. This is a recorded
exception to the earlier "scraper is the sole writer of the Codex sessions
row": both writers use the same `/session` upsert, and the scraper remains the
sole cost writer. The dual-writer focus-interval hazard does not apply, since
`UpsertSession` is a pure last-seen/identity upsert. `--dry-run` prints the
session bodies as well as the context bodies. Remotes run it too, when Codex is wired (see Limitations below and `REMOTE-INSTALL.md`).

hookd's `handleContextReport` (`src/internal/server/context_report.go`)
accepts the optional `runtime` (`claude_code|codex`, default `claude_code`)
and `context_source` (`statusline|codex_appserver`, default `statusline`)
fields (Claude Code's mod adds `source=mod`, `agent_id` and `context_breakdown`,
and a remote `token-scraper.py` posts `source=transcript`; `source=mod` or
`source=transcript` with `runtime=codex` is a 400, as is a non-empty `source`
together with a non-empty `context_source`); an unknown value is a 400. The two must be set together: `runtime=codex`
requires `context_source=codex_appserver` and vice versa, otherwise 400. A
codex post must have a window > 0 (else 400); `used_percentage` is clamped to
[0, 100] server-side as well (not rejected), and `LongContextActive` is always
false for codex.

On the read side, the health-collector (`chooseCodexContext` in
`src/cmd/health-collector/main.go`) keeps a `codex_appserver` report for a
codex-runtime row **regardless of age** — Codex reports only per API response
and idle context does not change — and never falls back to the Claude 1M
default for Codex. With no report yet, the row shows window/used/fill 0 with
source `heuristic`. Claude Code behavior is unchanged. The source constant is
`gauge.ContextSourceCodexAppserver` (`src/internal/agenthealth/gauge/store.go`).

### Install / units

`skel/etc/teamster-codex-context-subscriber.service.tmpl` (`Type=simple`,
`Restart=always`, `RestartSec=5`, `User=__USER__`, `ExecStart=python3
__BASEDIR__/lib/scripts/codex-context-subscriber.py`) is materialized by
`teamster-install` (step 5c2b) and synced/enabled by `lib/installrunner.sh`
under the same guards as `token-scraper` (`WIRE=1`, not read-only,
`HOOKD_MODE` not supervisor/external, `systemctl` present), plus one more: both
steps are skipped when `--codex-mode=none`. `lib/installrunner.sh` restarts the
unit on upgrade if it is active, so a new script takes effect. `teamster stop`
includes the unit in its systemd stop list, and `teamster status` shows a
"Codex Context Subscriber" row (systemd mode only).

| Env var / flag | Purpose |
|---|---|
| `CODEX_HOME` | Codex data root (default `~/.codex`); the control socket lives under it. |
| `CODEX_APP_SERVER_SOCK` | Override the control-socket path. |
| `TEAMSTER_HOOK_SERVER_URL` | Base hookd address (default `http://localhost:9125/event`); `/context` is the derived sibling endpoint. Env only; the subscriber does not read `teamster-remote.json`. |
| `TEAMSTER_CONTEXT_URL` | Override the full `/context` POST URL. |
| `TEAMSTER_HOST` | Host label (default: short hostname; see the FQDN note above). |
| `CODEX_CTX_DEBUG` | `1` or `true` logs every WebSocket frame sent/received. |
| `--once` | Resume all loaded threads, forward the replayed usages, exit. |
| `--dry-run` | Print payloads instead of POSTing. |

Logs go to stderr (the journal under systemd).

### Limitations

- **Sessions that bypass the daemon are invisible.** Codex sessions started
  with `codex --no-daemon`, `--oss`, `--profile`, `--strict-config`, or any
  `-c`/`--enable`/`--disable`/`--search` override run in-process with no
  app-server daemon, so the subscriber never sees them and they still show 0
  context. Tailing the rollout file as a fallback is a possible follow-up; it
  is not built.
- **Remotes run it unmanaged.** On a remote, `remote-setup.sh` Step 9 installs
  it (a KeepAlive LaunchAgent on macOS, an `@reboot` cron entry plus an
  immediate background start on Linux) when Codex is wired. There is no
  `teamster stop`/`status` on a remote (`bin/teamster` there is the Python hook
  client), so nothing restarts or reports on it beyond launchd's KeepAlive; the
  only log is `~/teamster/var/codex-context-subscriber.log`.

### Verify

```bash
systemctl status teamster-codex-context-subscriber       # active (running)
python3 ~/teamster/lib/scripts/codex-context-subscriber.py --once --dry-run
```

With a Codex session open, `--once --dry-run` prints one `/context` payload per
loaded thread. In `ctop`, that session's row should show a nonzero context
fill (the `codex_appserver` source) after its first API response, instead of
0%.

## Remote Codex support

Everything above describes hub-local Codex wiring (`teamster-install`'s
`wireCodex()`, Go binaries). A remote host running Codex — enrolled via
`teamster install-remote user@host` or a client-mode `--hookd-mode=external`
install — gets the same capture fidelity, ported to pure-stdlib Python since
remotes carry no Go toolchain (operator directive: remote components are
never Go). See `docs/specs/REMOTE-INSTALL.md`'s "Codex support on remotes"
section for the full staging layout, flags, and directory tree; this section
covers what's different from the hub-local design above.

**Transport is direct HTTP, no proxy.** The open design question going into
remote delivery was whether Codex's `config.toml` can express an
HTTP-transport MCP server the way remote Claude Code does (`claude mcp add
--transport http`) — Codex had only ever been proven against stdio
`command`/`args` servers. It can: `codex mcp add --url <URL>` (and the bare
`url = "..."` config.toml form it writes) is a first-class, wire-verified
transport at both the Codex 0.137.0 pin and 0.142.5 — a full `initialize` →
`notifications/initialized` → `tools/list` → `tools/call` round trip
completes over HTTP, and `x-codex-turn-metadata` + `clientInfo.name ==
"codex-mcp-client"` land on the wire exactly as they do over stdio. So remote
Codex is wired straight at the hub's MCPs (`url = "http://<hub>:9125/mcp/wms"`
plus `default_tools_approval_mode = "approve"` — same approval-mode rationale
as the hub's stdio form above); no stdio→HTTP proxy is shipped or needed, and
the hub-side `wms-mcp`/`activity-mcp` identity chain required zero changes to
support it.

**What's different from hub-local, mechanically:**

- **Config wiring** is `skel/lib/scripts/remote-codex-setup.py`, a Python
  port of `internal/codexconfig` — same marker-bounded sections, same
  backup-then-doctor-gate discipline (`.pre-teamster` once + timestamped
  `.bak` every run, gated on `checks["config.load"].status`, never
  `overallStatus`), same byte-verified hook trust-hash algorithm
  (`test_remote_codex_setup.py` checks it against the Go implementation, not
  just structurally). When `codex app-server` answers, the installer
  prefers codex's own `hooks/list` key and hash over the port (see the trust
  paragraph above). `mcp_servers` registrations are the `url =` form above
  instead of the hub's `command`/`args` stdio form; hooks, skills, and the
  AGENTS.md merge follow the same shape as hub-local.
- **Native Windows (no WSL) codex.exe.** The doctor gate and `codex --version`
  run the codex that `resolve_codex()` finds. On Windows it tries the
  standalone install's real directories first, `packages\standalone\current\bin`
  and then `releases\*\bin` newest-first by numeric sort, under `$CODEX_HOME`
  (default `%USERPROFILE%\.codex`), and only then `codex` on PATH, because the
  PATH entry is a junction an sshd session cannot traverse. Elsewhere it is PATH
  only. A `.cmd`/`.bat` shim (npm install) is run through
  `%COMSPEC% /c`. `config.toml` and `AGENTS.md` are read and written as UTF-8
  with LF endings on every platform. Windows execution of this path is covered
  by stubbed tests only; the live Windows probes are tracked in the Windows
  remote kit.
- **Windows remotes.** Native Windows installs are driven by
  `remote-setup.py`, described in the "Windows remotes" section of
  `REMOTE-INSTALL.md` (prerequisites, the three scheduled tasks, and the
  `codex-rollout-context` tailer that feeds the context gauge in place of
  `codex-context-subscriber`, since Windows CPython has no AF_UNIX). On Windows
  the installer refuses codex older than 0.174.0 (`CODEX_STATUS=refused`, exit
  3), and `--check-only` and `--uninstall` are available; the AGENTS.md block is
  written between `<!-- teamster:begin agents-protocol -->` and
  `<!-- teamster:end agents-protocol -->` on every OS.
- **Compressed rollouts.** Codex can compress rollouts idle for 7 days or more
  to `rollout-*.jsonl.zst`, but only when its `local_thread_store_compression`
  feature is on (off by default). `codex-scraper.py` matches names ending in
  `.jsonl` only, so `.zst` files and `rollout-compress-*.tmp` are passed over
  silently; it does not log them once per file. That logging, and any decision
  on reading `.zst`, is Phase 2 work.
- **AGENTS.md merge text is single-sourced.** Both the hub's Go installer
  (`loadCodexAgentsProtocol`, `src/cmd/teamster-install/main.go`) and the
  remote's Python installer read the identical
  `skel/lib/codex-plugin/agents-protocol.md` data file — the text that used
  to live only in a Go string constant (`codexAgentsProtocol`) now ships as
  one file both installers read, so the deferred-MCP-tool-search guidance
  (Known limitation, above) can never drift into two versions.
- **Cost/ledger tailer** is `skel/lib/scripts/codex-scraper.py`, a Python
  port of `src/cmd/codex-scraper/{rollout,scraper}.go` — same
  rollout-parsing semantics (`last_token_usage`-only derivation, subset
  cached/reasoning tokens, the `codex-auto-review` sentinel, `thread_spawn`
  subagent parent-resolution — see above), same reliability posture (exit 0
  always, 2-second HTTP timeouts, errors logged to
  `~/teamster/var/codex-scraper-errors.log` and swallowed). It POSTs to
  hookd's `/telemetry` and `/session` — the same HTTP path the hub's own Go
  `codex-scraper` now uses (design note above), not a remote-only shortcut.
- **Scheduling** is cron (Linux, every 10 minutes) or a launchd LaunchAgent
  (macOS, `net.bmj.teamster.codex-scraper`, `StartInterval=600`) instead of a
  systemd timer — the same cron/launchd split `token-scraper` already uses
  for Claude Code cost on remotes.
- **No Go, no local MCP process, no database** — identical to how remote
  Claude Code already works; Codex just adds a second cron/launchd entry and
  a second `config.toml` section family.

**OTEL** is in scope for `teamster install-remote`, gated on the hub's
`otelcol.mode` read from its local `teamster.yaml`: `install` and `managed`
forward `otelcol.codex_http_port` (with `--otel-environment`) to
`remote-codex-setup.py`; `external` and `none` do not. Under `managed` the
operator's collector must expose the dedicated `otlp/codex` receiver on that
port, and the installer warns when nothing answers there. The full table and
the reasoning are in REMOTE-INSTALL.md, "OTEL".

**`--hookd-mode=external` client-mode installs never wire Codex OTEL — a
by-design limitation of that topology, not a pending TODO.** Client-mode
runs directly on the target host, pointed at a hub reachable only over HTTP
via `--hookd-endpoint`, so there's no local filesystem path to read the
hub's `teamster.yaml` from (unlike `teamster install-remote`, which is
SSH'd *from* the hub and reads its own config first). No OTEL flags were
ever stubbed onto `--hookd-mode=external`; supporting it would mean either
manual flags the operator fills in by hand or a new hookd HTTP endpoint
exposing the hub's OTEL config — neither is planned. Codex's MCP servers,
hooks, and scraper are fully wired on a client-mode install regardless; only
the OTEL exporter is absent. **Idempotency and uninstall are not
client-mode-specific either**: re-running a client-mode install goes through
the identical `remote-setup.sh` → `remote-codex-setup.py` machinery
documented above (no separate re-run logic), and there is no uninstall
automation for either install path — apply the "Remote uninstall" recipe
below directly on the host (drop the `ssh user@host "..."` wrapper; the
marker names and `~/teamster`/`~/.codex` paths are identical).

**Limitations carried from hub-local v1, unchanged on remotes:** `--ephemeral`
Codex runs are invisible to the tailer; a resumed/forked `thread_spawn` subagent
given a preferred nickname can share a row with another thread; a read-only replica hookd rejects
`/telemetry` and `/session` the same way it rejects `/mcp/*` (point a remote
Codex install at a real hub, never a replica).

**Testing note.** Any manual test of `remote-setup.sh`'s cron-wiring step
against a real host writes a **real** crontab entry for the current OS user —
`crontab` is not scoped by `$HOME`, so redirecting `$HOME` for test isolation
does not contain it. Container or VM isolation is mandatory for this test,
not merely convenient (see repo `CLAUDE.md` Pitfalls for the fuller version
of this warning).

## Uninstall

No automated `teamster uninstall` exists yet (same posture as the Claude Code
side — see `REMOTE-INSTALL.md`'s Uninstall section). This is the manual
recipe, in that document's style.

Teamster writes into `~/.codex/config.toml` using marker-bounded sections
(`# >>> teamster:<name> >>>` ... `# <<< teamster:<name> <<<`) so its content
can be stripped without disturbing anything else in the file — an operator's
own comments, `mcp_servers` entries, or `[projects]` trust settings are never
touched by any of this.

```bash
CODEX_CONFIG=~/.codex/config.toml   # or $CODEX_HOME/config.toml if CODEX_HOME is set

# Remove exactly the tables Teamster wrote — safe even if the operator has
# made unrelated edits to config.toml since install. Repeatable; a name with
# no matching span is a no-op.
for name in mcp_servers.activity mcp_servers.wms otel hooks hooks-state; do
  sed -i "/# >>> teamster:${name} >>>/,/# <<< teamster:${name} <<</d" "$CODEX_CONFIG"
done

# Skills Teamster installed via file-copy (not the plugin system — see
# InstallSkills's doc comment for why):
rm -rf ~/.codex/skills/start ~/.codex/skills/teamster-solo \
       ~/.codex/skills/teamster-status ~/.codex/skills/teamster-tags \
       ~/.codex/skills/teamster-review

# codex-scraper systemd timer/service:
sudo systemctl disable --now teamster-codex-scraper.timer 2>/dev/null || true
sudo rm -f /etc/systemd/system/teamster-codex-scraper.{service,timer}
sudo systemctl daemon-reload

rm -f ~/teamster/var/codex-scraper-cursors.json   # tailer's byte-offset cursor

# codex-context-subscriber daemon (hub; for a remote see "Remote uninstall"):
sudo systemctl disable --now teamster-codex-context-subscriber 2>/dev/null || true
sudo rm -f /etc/systemd/system/teamster-codex-context-subscriber.service
sudo systemctl daemon-reload
```

**AGENTS.md protocol text** (`mergeCodexAgentsMD`) is a plain content append
keyed by a heading marker, not a removable marker pair like config.toml's
sections above (same posture as `mergeClaudeMD`/CLAUDE.md on the Claude Code
side — REMOTE-INSTALL.md's Uninstall section is equally hand-wavy about it).
**Check first whether `~/.codex/AGENTS.md.pre-teamster` (or
`.override.md.pre-teamster`) exists** — it determines which of the two
options below applies:

- **It exists** → the target file predates Teamster; go to option 1
  (restore from backup).
- **It's absent** → Teamster authored the whole file from scratch on a host
  with no pre-existing `AGENTS.md`. `installbackup.Backup` only ever writes
  a `.pre-teamster` copy when the target already existed — "nothing to
  preserve" means no backup file is written at all, not an empty one
  (verified live in WP-R7's remote-Codex container: a fresh install left no
  `.pre-teamster` anywhere). Go straight to `rm ~/.codex/AGENTS.md` (or
  `.override.md`) instead — there is nothing to restore *to*, since
  Teamster's content is the entire file.

Two options, in order of safety, once you know which applies:
1. **Restore from backup** (cleanest, only if `.pre-teamster` exists): every
   write Teamster makes to `AGENTS.md`/`AGENTS.override.md` is preceded by
   `installbackup.Backup` — `<file>.pre-teamster` holds the exact
   pre-Teamster content from the very first install. `cp
   ~/.codex/AGENTS.md.pre-teamster ~/.codex/AGENTS.md` (or the
   `.override.md` variant, whichever `mergeCodexAgentsMD` actually targeted
   — check which file contains the `## Getting Started with Teamster
   (Codex)` heading). This reverts anything else appended to the file after
   install too, so only use it if nothing else has touched the file since.
2. **Manual excision**: the Teamster block runs from the
   `## Getting Started with Teamster (Codex)` heading to end-of-file (it's
   always appended last) — delete from that heading onward if there's
   trailing operator content you need to keep that was added after install.
   (On a fresh-file host with no `.pre-teamster`, "delete from that heading
   onward" is everything — equivalent to just removing the file, per above.)

**Backups left behind** (all `installbackup`-managed, safe to leave or clean
up as the operator prefers): `~/.codex/config.toml.pre-teamster` +
`~/.codex/config.toml.<timestamp>.bak` per run;
`~/.codex/AGENTS.md.pre-teamster` (or `.override.md`) + timestamped backups
the same way. The Claude Code side has the equivalent
`~/.claude/settings.json.pre-teamster`, `~/.claude.json.pre-teamster`,
`~/.claude/CLAUDE.md.pre-teamster` (retrofitted in WP2 — these did not exist
before Codex support shipped).

### Remote uninstall

Same marker-bounded content, same backup files, on the remote's own
`~/.codex/config.toml` and `AGENTS.md` — just no systemd, and cron or
launchd instead depending on OS. Run this on the remote, or via `ssh
user@host "..."` from the hub (mirroring `REMOTE-INSTALL.md`'s own Uninstall
recipe):

```bash
# Linux remote:
ssh user@remotehost '
  CODEX_CONFIG=~/.codex/config.toml   # or $CODEX_HOME/config.toml if CODEX_HOME is set
  for name in mcp_servers.activity mcp_servers.wms otel hooks hooks-state; do
    sed -i "/# >>> teamster:${name} >>>/,/# <<< teamster:${name} <<</d" "$CODEX_CONFIG"
  done

  rm -rf ~/.codex/skills/start ~/.codex/skills/teamster-solo \
         ~/.codex/skills/teamster-status ~/.codex/skills/teamster-tags \
         ~/.codex/skills/teamster-review

  crontab -l 2>/dev/null | grep -vF -e "codex-scraper" -e "codex-context-subscriber" | crontab -
  pkill -f codex-context-subscriber 2>/dev/null || true

  rm -f ~/teamster/var/codex-scraper-cursors.json
'

# macOS remote — same config.toml/skills cleanup, but unload the LaunchAgent
# instead of touching crontab:
ssh user@remotemac '
  for label in codex-scraper codex-context-subscriber; do
    launchctl bootout "gui/$(id -u)/net.bmj.teamster.$label" 2>/dev/null || true
    rm -f ~/Library/LaunchAgents/net.bmj.teamster.$label.plist
  done
'
```

`rm -rf ~/teamster` (`REMOTE-INSTALL.md`'s base Uninstall recipe) removes
`bin/codex-scraper`, `bin/codex-context-subscriber`, `lib/scripts/remote-codex-setup.py`, and
`lib/hook/codex-hook.py` along with the rest of the remote's Teamster
install; it does **not** touch `~/.codex/config.toml`, `~/.codex/skills/`,
`~/.codex/AGENTS.md`, or the crontab/LaunchAgent entry above — those need
this separate recipe, exactly as they do on the hub. The "Restore from
backup" vs. "Manual excision" choice for AGENTS.md, and the backup file
list, above apply identically on a remote.
