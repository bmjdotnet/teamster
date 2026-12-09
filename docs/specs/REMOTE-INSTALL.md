# Remote Install Spec

Install Teamster into a Claude Code on a remote host. The remote runs Claude
Code; the hub (e.g., `hub.example.com`) runs hookd, the MCPs (over HTTP), the WMS database,
and the dashboard. The remote does *not* run any Teamster server-side
component and does *not* hold any state — it sends events to the hub and
talks to the hub's MCPs over HTTP.

This is **not** "install a Teamster client app". It is "configure Claude Code
on a remote host to talk to a running Teamster hub".

## Naming

This file replaces the earlier `CLIENT-INSTALLER.md` spec, which described a
Go-cross-compiled client with local MCPs and a per-client SQLite WMS. That
design is superseded.

| Term | Meaning |
|------|---------|
| **hub** | The host running hookd + the MCPs over HTTP + the WMS database (e.g., `hub.example.com`) |
| **remote** | Any host running Claude Code that we want to participate in the Teamster fabric |
| **`teamster install-remote`** | Hub-side CLI subcommand. Execs `$BASEDIR/lib/scripts/install-remote.sh`. |

## Usage

```bash
# From an installed hub. --server defaults to this host:
teamster install-remote user@remotehost

# Explicit hub address (if the hub is reachable under a different hostname
# from the remote):
teamster install-remote user@remotehost --server hub.example.com:9125

# Dry run:
teamster install-remote user@remotehost --dry-run
```

The Go `teamster` binary finds and execs `$BASEDIR/lib/scripts/install-remote.sh`,
passing all arguments through. During development, the script can also be run
directly from `skel/lib/scripts/install-remote.sh`.

`--server` defaults to the hub address resolved from `TEAMSTER_HOOK_SERVER_URL`
in the local `~/.claude/settings.json` (set by `install.sh` on the hub). If
settings.json is absent or the URL is not set, the script errors with guidance
to either run `install.sh` first or pass `--server` explicitly. The hostname is
written into `~/.claude/settings.json` on the remote — it must be the name
the remote can use to reach the hub.

**Hub URL must not be `localhost`.** `install.sh` now writes the hub's
`TEAMSTER_HOOK_SERVER_URL` using the hub's own hostname
(`http://<hub-hostname>:9125/event`, from `os.Hostname()`), **not** `localhost`.
hookd binds all interfaces (`0.0.0.0:9125`), so a hostname-based URL works for
both hub-local sessions and remote clients. This is what makes
`teamster install-remote` propagate a remote-reachable address by default: it
derives `--server` from this value, so a `localhost` hub URL would send remotes
an address that resolves to *themselves*. If the hub URL is still `localhost`
(e.g. an older install), `install.sh`'s probe now **warns** about it, and
`teamster install-remote` cannot resolve a usable default — pass `--server
<hub-host>:9125` explicitly.

A reinstall **heals** a stale `localhost`/`127.0.0.1` hub URL (replacing it
with the hostname-based default) but **preserves** a real hostname/FQDN the
operator set deliberately, and always honors an explicit `--hookd-endpoint`
override. See `isStaleLocalhostURL` / `hubHost()` in
`src/cmd/teamster-install/`.

## What gets installed on the remote

```
~/teamster/
├── bin/
│   ├── teamster              # Python hook client (executable, ~100 lines)
│   └── token-scraper         # Python token scraper (executable, ~350 lines)
├── etc/
│   └── teamster-remote.json  # hub URL + host label, written by remote-setup.sh
└── lib/
    └── plugin/               # Claude Code plugin (skills + marketplace.json)
```

**No Go binaries. No MCP processes. No databases.** Two Python scripts run
on the remote: the hook client (spawned by Claude Code per event, exits
immediately) and the token scraper (runs every 60s, reads Claude Code
session JSONL files and POSTs per-message token usage to the hub's
`/telemetry` endpoint for cost attribution).

**Scheduling differs by OS:**

- **Linux**: token-scraper runs as a crontab entry (`* * * * * ~/teamster/bin/token-scraper`)
- **macOS**: token-scraper runs as a **launchd LaunchAgent** — cron on macOS
  requires Full Disk Access and silently fails without it, so launchd is used
  instead. The plist is installed at:

  ```
  ~/Library/LaunchAgents/net.bmj.teamster.token-scraper.plist
  ```

  Key plist settings: `Label: net.bmj.teamster.token-scraper`,
  `StartInterval: 60`, `RunAtLoad: true`. `ProgramArguments` invokes the
  scraper through the **absolute `python3` path** resolved by the probe
  (`["<abs-python3>", "<scraper>"]`), because launchd runs with a minimal PATH
  that excludes Homebrew — relying on PATH resolution would fail. Environment
  variables (`TEAMSTER_HOOK_SERVER_URL`, `TEAMSTER_HOST`) are passed via the
  plist's `EnvironmentVariables` dict — not inherited from the shell. Log
  output goes to `~/teamster/var/token-scraper.log`.

  The installer loads the agent with the macOS 10.13+ bootstrap API:

  ```bash
  # Unload any existing agent (idempotent — failure ignored):
  launchctl bootout "gui/$(id -u)/net.bmj.teamster.token-scraper"
  # Load the new plist:
  launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/net.bmj.teamster.token-scraper.plist
  ```

  Verify the agent is running:

  ```bash
  launchctl list | grep teamster
  ```

### `~/teamster/bin/teamster` — Python hook client

Pure-stdlib Python 3 script. Replaces the Go `teamster` binary on remotes.
Behavior:

1. Read Claude Code hook JSON from stdin
2. Extract enriching fields (host, tool kind, agent identity)
3. POST to `${TEAMSTER_HOOK_SERVER_URL}` (set in `~/.claude/settings.json`
   to `http://<hub>:9125/event`), falling back to `hub_url` in
   `etc/teamster-remote.json` when the env var is absent
4. If the POST fails or times out within ~2s, exit 0 silently — never block
   Claude Code on hub availability

Stdin is read as bytes and decoded as UTF-8, so a non-UTF-8 default locale
(Windows) cannot garble an event. Uses only the standard library. No
third-party deps. Shebang `#!/usr/bin/env python3`. Parses on Python 3.8+
(universal on Linux/macOS for the last 5+ years); the Windows work targets
CPython 3.11+.

Claude Code runs it two ways, chosen by the installer (see the hooks block
under `settings.json` below): on 2.1.295 or later, exec form runs
`lib/hook/teamster.py` through the probed interpreter and `bin/teamster` is
not used; below that, or when the version is unreadable, the string form
runs `bin/teamster` through its shebang. Both are the same file.

The Go `teamster` hook client on the hub continues to exist for hub-local
sessions. The Python version is functionally equivalent for the parts that
matter on a remote (a remote can never be the hub for itself).

### `~/teamster/lib/plugin/` — Claude Code plugin

The full Teamster plugin (skills: init, plan, review, status; reference
docs: Eight Rules, Field Guide). Identical to what the hub ships.
Registered on the remote via `claude plugin marketplace add` +
`claude plugin install`.

## Codex support on remotes

A remote that also runs the Codex CLI gets the same capture fidelity Codex
gets hub-local (see `docs/specs/CODEX-INSTALL.md`): sessions, cent-accurate
cost, and WMS/activity tool calls, all attributed to the remote's own host.
Wiring is auto-detected exactly like the hub — `teamster install-remote
user@host --codex-mode {install|none}` (unset = auto-detect, mirroring the
hub installer's flag) probes the remote for `codex` on `PATH` and no-ops
silently if it's absent and `--codex-mode` wasn't forced. A codex-less
remote's Claude Code install is **behaviorally** unaffected — no
`~/.codex/config.toml`/`AGENTS.md`/skills are ever touched, and no
cron/launchd entry is scheduled. The `~/teamster/` tree itself is not
byte-identical to a pre-Codex-support install, though: the Codex components
(`bin/codex-scraper`, `lib/hook/codex-hook.py`, `lib/scripts/
remote-codex-setup.py`, `lib/codex-plugin/`) are staged unconditionally by
`install-remote.sh`'s Step 2 — `remote-codex-setup.py` is the thing that
probes for `codex` and no-ops (`CODEX_STATUS=skipped`); the files it would
have wired ship either way, inert on a codex-less host.

### Transport: direct HTTP, no proxy

The one open question going into remote delivery was whether Codex's
`config.toml` can express an HTTP-transport MCP server the way remote Claude
Code does (`claude mcp add --transport http`) — Codex had only ever been
proven against stdio `command`/`args` servers. It can: `codex mcp add --url
<URL>` (and the bare `url = "..."` config.toml form it writes) is a
first-class, wire-verified transport at both the Codex 0.137.0 pin and
0.142.5 — a full `initialize` → `notifications/initialized` → `tools/list` →
`tools/call` round trip completes over HTTP, and `x-codex-turn-metadata` +
`clientInfo.name == "codex-mcp-client"` land on the wire exactly as they do
over stdio. So remote Codex is wired straight at the hub's MCPs, with no
local MCP process and no proxy:

```toml
[mcp_servers.wms]
url = "http://<hub>:9125/mcp/wms"
default_tools_approval_mode = "approve"
```

The hub-side `wms-mcp`/`activity-mcp` identity chain needed zero changes to
support this — identity comes from `x-codex-turn-metadata` + `clientInfo`,
which is transport-independent.

### What lands on the remote

Staged unconditionally by `teamster install-remote` (a codex-less remote
just never gets `config.toml`/`AGENTS.md`/skills touched, since
`remote-codex-setup.py` probes for `codex` itself and no-ops):

```
~/teamster/
├── bin/
│   └── codex-scraper                  # Python rollout-JSONL tailer (cron/launchd, every 10 min)
└── lib/
    ├── hook/
    │   ├── codex-hook.py               # feed-only hook client
    │   └── teamster.py                 # (second copy; codex-hook.py imports it as a module)
    ├── scripts/
    │   └── remote-codex-setup.py       # Python port of internal/codexconfig
    └── codex-plugin/
        ├── skills/{start,teamster-solo,teamster-status,teamster-tags,teamster-review}/
        └── agents-protocol.md          # AGENTS.md merge text — same file the hub's Go installer reads
```

`remote-setup.sh`'s Step 7 then runs `remote-codex-setup.py` on the remote,
which reproduces `internal/codexconfig`'s hub-local behavior in pure-stdlib
Python: marker-bounded `config.toml` sections (`[mcp_servers.*]`, `[otel]` if
scoped in, `[[hooks.*]]` + trust state), each backed up
(`.pre-teamster` once, timestamped `.bak` every run) and gated on `codex
--strict-config doctor --json`'s `checks["config.load"].status` (never
`overallStatus`) exactly like the hub; skills file-copy to `~/.codex/skills/`;
and the AGENTS.md/`AGENTS.override.md` merge. The hook trust-hash algorithm is
byte-verified against the Go implementation (`test_remote_codex_setup.py`),
not just structurally similar — a mismatch there means every hook silently
stops firing with no error, on the remote exactly as on the hub. Step 8 then
schedules `codex-scraper` — cron every 10 minutes on Linux, a launchd
LaunchAgent (`net.bmj.teamster.codex-scraper`, `StartInterval=600`) on macOS
— but only if Step 7 actually wired Codex on this remote.

Step 9 then installs `codex-context-subscriber` (the Codex context-gauge
daemon, see `CODEX-INSTALL.md`), again only if Step 7 wired Codex on this
remote. It is staged as `~/teamster/bin/codex-context-subscriber` and, unlike
`codex-scraper`, is a long-running daemon rather than a oneshot: a KeepAlive
LaunchAgent (`net.bmj.teamster.codex-context-subscriber`) on macOS, an
`@reboot` cron entry plus an immediate background start on Linux (skipped with
"already running" if one is already up, so re-running `remote-setup.sh` does
not start a second). This is the
one daemon a remote runs, and only when Codex is wired. It reports to the hub
over HTTP (`/context`, `/session`). Client-mode installs run the same
`remote-setup.sh` with `--codex-mode` defaulting to auto-detect, so they get it
whenever the `codex` CLI is present on that host. There is no `teamster stop`/`status` on a
remote to manage it (`bin/teamster` there is the Python hook client); see the
remote uninstall recipe in `CODEX-INSTALL.md`.

**Context reporting.** On a remote whose Claude Code loads the plugin's mod,
the mod reports every agent's context to the hub's `/context` over HTTP (it
takes the hub URL from `TEAMSTER_HOOK_SERVER_URL` and the host from
`TEAMSTER_HOST`, both in settings.json env), in interactive sessions only (the
mod is inert in `claude -p`). `subagentStatusLine` is no longer wired: Claude
Code removed it in 2.1.323, so `remote-setup.sh` (the old step 2c) neither adds
nor heals it. An entry an earlier install wrote, or one the operator owns, is
left exactly as found; on a Claude Code older than 2.1.323 a leftover entry
keeps working. Step 2b still records the mod-floor verdict in
`lib/mod-status.json`. The main `statusLine` is unchanged.

**Transcript context breakdown on remotes.** Hub-side derivation cannot read a
remote's transcripts, so the remote `token-scraper.py` rebuilds them itself (Claude
Code 2.1.300 and later; the Go `internal/transcript` algorithm is the reference,
pinned by parity fixtures). After each poll's telemetry is posted and its cursors saved
it POSTs each agent's estimated breakdown to the hub's `/context` as
`source:"transcript"`; hookd stores it with `context_source` `scraper`, never over a
fresh mod/statusline report's totals, and attaches it as `messages` children when the
agent's stored breakdown is the mod's exact one. Counts-only state (no message text)
is kept in `<data_dir>/scraper-breakdown/`. Set `TEAMSTER_CONTEXT_BREAKDOWN=off` in the
scraper's environment to disable the pass, or `TEAMSTER_CONTEXT_BREAKDOWN_LEAD=off`
to skip the lead's own transcript only. A hub that answers 409 or is unreachable is
retried on the next poll; a dead hub costs one 2 s timeout per poll.

**`--hookd-mode=external` client-mode installs** (run on the client itself,
pointed at a hub over HTTP via `--hookd-endpoint`, rather than SSH'd from the
hub) stage the same Codex components and call `remote-codex-setup.py` the
same way — no client-mode-specific staging or re-run logic exists; it goes
through the exact same `remote-setup.sh` → `remote-codex-setup.py` machinery
`teamster install-remote` uses, inheriting that path's idempotency story
as-is (`SkipIfPresent` on `mcp_servers`, `AlwaysUpsert` self-healing on
`hooks`/`otel`, full remove-then-copy on skills). Codex OTEL wiring is the
one thing client-mode cannot do (see OTEL below); everything else — MCP,
hooks, scraper — is wired identically to `teamster install-remote`.

### Cost and session flow

`codex-scraper` on the remote is the Python port of the hub's Go tailer
(`src/cmd/codex-scraper/`): it tails `$CODEX_HOME/sessions/**/rollout-*.jsonl`
+ `archived_sessions/` and POSTs per-`token_count` ledger rows to hookd's
`/telemetry` (same wire contract `token-scraper.py` already uses for Claude
Code cost) and the Codex `sessions`-row upsert to hookd's `POST /session` —
the remote-reachable equivalent of the hub-local Go scraper's direct
`store.UpsertSession` call, which a Go-less remote has no way to make. The
hub's own Go `codex-scraper` now posts through this same `/session` endpoint
too (see `docs/specs/CODEX-INSTALL.md`'s design note) — one code path for
sessions upserts, not a hub-only shortcut plus a remote-only HTTP path.
`thread_spawn` subagent attribution (parent-resolved `session_id`,
thread-keyed `message_id`, `agent_name=@<role>`) is identical to the hub —
nothing about remote delivery changes that logic.

### OTEL

In scope for `teamster install-remote`, gated on the hub's `otelcol.mode`.
It reads the hub's local `teamster.yaml` for `otelcol.mode` and
`otelcol.codex_http_port`, and passes `--otel-codex-port`/`--otel-environment`
through to `remote-codex-setup.py` (or `otel_codex_port` in the Windows
`setup-config.json`) as follows:

| `otelcol.mode` | Forwarded | Why |
|---|---|---|
| `install` | yes | the hub runs its own otelcol with the dedicated `otlp/codex` receiver |
| `managed` | yes | operator ruling: remotes export to the operator-owned collector at `<hub host>:codex_http_port` |
| `external` | no | the yaml records no endpoint for a Codex receiver, so there is nothing to point a remote at |
| `none` | no | no collector |

A remote exports to the hub host and `codex_http_port` (default 4329). Codex's
OTLP exporter posts to the bare root of its endpoint, so that port needs a
**dedicated** `otlp/codex` receiver (`http`, `metrics_url_path: /`); the shared
Claude receiver on 4318 cannot serve it. Under `install` Teamster writes that
receiver. Under `managed` Teamster does not own the collector's config, so the
operator must add it. `install-remote` checks, from the hub, that something
answers at `<hub host>:codex_http_port` and prints a WARNING if not; it still
forwards the port. A missing or non-numeric port forwards nothing. Claude Code
remotes have no OTEL wiring in this path at all, so this gate is Codex-only.

**`--hookd-mode=external` client-mode installs never wire Codex OTEL — by
design, not as a pending TODO.** Client-mode runs directly on the target
host, pointed at a hub reachable only over HTTP via `--hookd-endpoint`; there
is no local filesystem path to the hub's `teamster.yaml` to read
`otelcol.mode`/`codex_http_port` from, unlike `teamster install-remote`
(which is SSH'd *from* the hub and reads its own local config before ever
touching the remote). No `--otel-codex-port`/`--otel-environment` flags exist
on `--hookd-mode=external` — they were never stubbed in. Extending this would
require new work not currently planned: either manual flags on
`--hookd-mode=external` (the operator pastes the hub's OTEL port themselves)
or a new hookd HTTP endpoint exposing that config. Codex's MCP servers,
hooks, and scraper are all still fully wired on a client-mode install —
only the OTEL exporter is absent.

### Uninstall

No uninstall automation exists for Codex on either install path — same
manual-recipe-only posture as hub-local Codex (`docs/specs/CODEX-INSTALL.md`
has never had one either). The marker-bounded `config.toml` removal, skills
directory removal, and cron/launchd teardown are identical for
`teamster install-remote` and client-mode installs alike — see
`docs/specs/CODEX-INSTALL.md`'s Uninstall section, "Remote uninstall"
subsection, for the exact commands. `rm -rf ~/teamster` (this document's own
Uninstall section, below) removes `codex-scraper`/`remote-codex-setup.py`
themselves; it does **not** touch `~/.codex/config.toml`, `~/.codex/skills/`,
`~/.codex/AGENTS.md`, or the remote's crontab/LaunchAgent entry — those need
the separate recipe. For a client-mode install, run that same recipe
directly on the host instead of via `ssh user@host "..."` — same marker
names, same `~/teamster`/`~/.codex` paths, just no SSH wrapper.

### Limitations (carried from hub-local v1)

- `--ephemeral` Codex runs are invisible to the tailer — Codex never
  persists a rollout file for them.
- Same-role sibling `thread_spawn` subagents collapse onto one identity
  (`agent_name` is the role, not a unique nickname).
- A read-only replica hookd rejects `/telemetry` and `/session` the same way
  it rejects `/mcp/*` — point a remote Codex install at a real hub, never a
  replica.

## Config merges on the remote (non-destructive)

### `<basedir>/etc/teamster-remote.json`

Written by `remote-setup.sh` step 1b, after the settings.json merge and before
Codex wiring, so the Codex hook can read it:

```json
{
  "version": 1,
  "hub_url": "http://<hub>:9125/event",
  "host": "<TEAMSTER_HOST as in settings.json>",
  "basedir": "<absolute basedir>",
  "codex_otel_port": 4329,
  "written_by": "remote-setup",
  "written_at": "2026-12-05T03:00:00Z"
}
```

`host` is exactly the value written to settings.json `env.TEAMSTER_HOST`, with
no re-casing. `codex_otel_port` appears only when `--otel-codex-port` was
given; readers ignore keys they do not know. The file is UTF-8 without BOM,
LF line endings, written to `.tmp` and renamed into place (retrying on a
Windows `PermissionError`; the `.tmp` is removed if the rename fails).

It exists mainly for the Codex hook, which has no env field and so cannot
receive the hub URL any other way; it is also the fallback for the Claude hook
and the statusline when settings.json's env block is not in play. The
scrapers do not read it: they get their env from the cron or launchd entry
that starts them. The readers (`teamster.py`, `codex-hook.py`,
`teamster-statusline.py`) resolve the hub URL and host in this order:

1. explicit env (`TEAMSTER_HOOK_SERVER_URL`, `TEAMSTER_HOST`)
2. `teamster-remote.json`
3. `<basedir>/etc/teamster.yaml` (`codex-hook.py` only; hub-local installs)
4. each reader's own built-in default (`codex-hook.py` and the statusline fall
   back to `http://<hostname or localhost>:9125/event`)

Env stays first, so a remote installed before this file existed keeps working
until it is re-installed. A missing or unparseable file falls through silently.
For those three readers `<basedir>` resolves as `TEAMSTER_BASEDIR`, else the
tree the running script lives in (`lib/hook/teamster.py` is the marker
`_basedir()` checks for, from `bin/` or `lib/hook/`), else `~/teamster`. The
scrapers use `TEAMSTER_BASEDIR`, else `~/teamster`.

`CLAUDE_CONFIG_DIR` is honoured when set: the hook client reads the teams
directory from it, and `token-scraper.py` reads `settings.json` and the
session transcripts (`projects/*/*.jsonl`) from it, instead of `~/.claude`.
`remote-setup.sh` itself still writes to `~/.claude`.

When a scraper or the context subscriber runs without a stderr (Windows
`pythonw`), it logs to `<basedir>/var/<name>.log` instead:
`token-scraper.log`, `codex-scraper.log`, `codex-context-subscriber.log`.

### `~/.claude/settings.json`

Merged keys (existing keys preserved, never overwritten):

```json
{
  "hooks": {
    "UserPromptSubmit": [{"matcher":"","hooks":[<hook>]}],
    "PreToolUse":       [{"matcher":"","hooks":[<hook>]}],
    "PostToolUse":      [{"matcher":"","hooks":[<hook>]}],
    "PostToolUseFailure":[{"matcher":"","hooks":[<hook>]}],
    "Stop":             [{"matcher":"","hooks":[<hook>]}],
    "SubagentStart":    [{"matcher":"","hooks":[<hook>]}],
    "SubagentStop":     [{"matcher":"","hooks":[<hook>]}],
    "TeammateIdle":     [{"matcher":"","hooks":[<hook>]}],
    "TaskCompleted":    [{"matcher":"","hooks":[<hook>]}]
  },
  "env": {
    "TEAMSTER_HOOK_SERVER_URL": "http://<hub>:9125/event",
    "TEAMSTER_HOST": "<remote-short-hostname>",
    "CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS": "1"
  },
  "permissions": {
    "allow": ["mcp__activity__*", "mcp__wms__*"]
  }
}
```

`<hook>` is one of two forms, chosen by `remote-setup.sh` step 1 from
`claude --version`:

- **Exec form**, Claude Code 2.1.295 or later:
  `{"type":"command","command":"<abs python3>","args":["<basedir>/lib/hook/teamster.py"],"timeout":10,"onFailure":"continue"}`.
  Claude Code spawns the interpreter directly, so no shell, shebang or
  executable bit is involved. `args` needs 2.1.139 and `onFailure` 2.1.295; an
  older build may drop the keys and run the bare interpreter on the event
  JSON, which is why the gate sits at the later of the two.
- **String form**, below 2.1.295 or when the version cannot be read:
  `{"type":"command","command":"<basedir>/bin/teamster","timeout":10}`.

A re-run converts our entry in place in either direction (an upgraded Claude
Code moves it to exec form, a downgrade moves it back), keeps operator hooks
and their order, and drops any further copies of ours in the same event, so a
host that had both the tilde and absolute string forms ends with one hook.
The step prints the form it chose. `<abs python3>` is the interpreter the
installer probed, or the one running the merge if that was not absolute.

`TEAMSTER_HOST` is the short hostname of the remote. The hook client uses
this when constructing event payloads so the hub can attribute events to
the right host. If unset it falls back to `host` in `teamster-remote.json`,
then to the short `socket.gethostname()`.

`remote-setup.sh` **pins** `TEAMSTER_HOST` to `hostname -s` (the short host)
in three places so every event from the remote reports under one consistent
label regardless of DNS search domain: in `settings.json` `env` (above), in
`etc/teamster-remote.json` (`host`), and as an `export TEAMSTER_HOST="<short-host>"`
line in the login rc file (alongside `TEAMSTER_HOOK_SERVER_URL`). The launchd plist (macOS) also sets it in its
`EnvironmentVariables` dict so the token-scraper reports under the same label.
Both rc-file writes use a portable `_sed_i` helper (BSD `sed -i ''` on macOS,
GNU `sed -i` on Linux).

### MCP servers — registered via `claude mcp add`

The MCPs are HTTP endpoints on the hub. Registered on the remote with:

```bash
claude mcp add --transport http --scope user activity http://<hub>:9125/mcp/activity
claude mcp add --transport http --scope user wms      http://<hub>:9125/mcp/wms
```

This is what makes the architecture work: the remote's Claude Code, when it
needs to call `reportActivity` or `wms_createOutcome`, opens an HTTP connection
to the hub's hookd, which serves the MCP. No MCP process on the remote.

**Roster and health MCP endpoints (known gap).** hookd also serves
`/mcp/roster` (agent roster) and `/mcp/health` (agent health) over
HTTP-MCP, but these are not yet registered on remotes by the
installer. Adding them follows the same pattern:

```bash
claude mcp add --transport http --scope user roster http://<hub>:9125/mcp/roster
claude mcp add --transport http --scope user health http://<hub>:9125/mcp/health
```

This is a v0.2.5 gap — the endpoints exist and work, but agents cannot call
them until the installer registers them. Planned for the next release.

### UserPromptSubmit context (the nudge, for remotes)

On the hub, the Go hook client injects the activity-reporting reminder and the
team-dispatch mandate locally — it generates that text from constants and never
needs hookd to send it. A remote runs the thin Python client, which has no copy
of that text. So hookd **returns it in the HTTP response**: on a
`UserPromptSubmit` event, hookd sets `additionalContext` in the JSON response to
the activity + team-dispatch instructions, and `teamster.py` echoes it back to
Claude Code as `hookSpecificOutput.additionalContext`. (The Python client echoes
`additionalContext` on both `PreToolUse` and `UserPromptSubmit`; previously only
`PreToolUse`.) The hub's Go client ignores this response field — no
double-injection on the hub.

**Documented limitation:** hookd cannot observe a remote session's solo/team
marker — that marker is client-local state and is never sent over the wire. So
hookd always returns the **team** context on `UserPromptSubmit`. A genuinely
solo remote session will therefore still see the team-dispatch text. This is the
least-harm default: the common remote case is team work, and the text is
guidance, not enforcement.

### `~/.claude/CLAUDE.md`

Append the activity reporting protocol and the Eight Rules if not already
present. Detection keys: "Eight Rules of Agent Teams" for the rules block,
"reportActivity" for the activity block. Idempotent.

### `~/.bashrc` (optional)

Add `export PATH="$HOME/teamster/bin:$PATH"` if not already present. Useful
for invoking the hook client manually for testing.

## What gets installed on the hub

The hub side requires changes to hookd. **All MCP work happens here, not on
the remote.**

### `internal/mcp/activity/` — new package

Activity MCP tool handlers (reportActivity, setOverallIntent,
completeActivity) extracted from `cmd/activity-mcp/main.go`. Pure handler
logic, no transport. Importable by both:

- `cmd/activity-mcp/main.go` — existing stdio binary (keeps working for
  hub-local Claude Code sessions that still want a child-process MCP)
- `cmd/hookd` — the HTTP transport wrapper mounts these handlers at
  `/mcp/activity`

### `internal/mcp/wms/` — new package

WMS MCP tool handlers (create/update/query Outcome/WorkUnit, tags, focus,
dependencies, etc.) extracted from `cmd/wms-mcp/main.go`. Pure handler logic
operating on `wms.Store` and `wms.Engine` interfaces. Importable by:

- `cmd/wms-mcp/main.go` — existing stdio binary
- `cmd/hookd` — HTTP wrapper mounts these handlers at `/mcp/wms`

Both packages MUST have zero `internal/server` or `cmd/hookd` imports so
they can be extracted into a separate `cmd/mcp-server` binary later without
refactoring.

### hookd routes

| Path | Method | Body | Purpose |
|------|--------|------|---------|
| `/event` | POST | JSON | Existing hook event ingest |
| `/events/stream` | GET | — | Existing SSE (HTML, dashboard) |
| `/mcp/activity` | POST | JSON-RPC 2.0 | New: activity MCP |
| `/mcp/wms` | POST | JSON-RPC 2.0 | New: WMS MCP |
| `/telemetry` | POST | JSON | Per-message/token-count cost ledger ingest (Claude Code `token-scraper` and Codex `codex-scraper`, hub or remote) |
| `/session` | POST | JSON | Codex sessions-row upsert (`codex-scraper`, hub or remote); rejected in read-only mode like `/mcp/*` |
| `/context` | POST | JSON | Context-window gauge report (Claude Code statusline and the plugin's mod, `source=mod` with `agent_id`, lead also `context_breakdown`; remote `token-scraper.py`, `source=transcript` with a transcript `context_breakdown`; Codex `codex-context-subscriber`, hub or remote; posts `runtime=codex` + `context_source=codex_appserver` together) |
| `/health` | GET | — | Existing |
| `/` | GET | — | Existing dashboard |
| `/wms` | GET | — | Existing WMS dashboard |

The MCP routes accept MCP Streamable HTTP. The body is JSON-RPC 2.0
(`jsonrpc`, `id`, `method`, `params`). The handler dispatches on `method`
and returns a JSON-RPC response.

### MCP request identity (v1)

Every MCP request carries identity in `params._meta`:

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "tools/call",
  "params": {
    "name": "wms_createOutcome",
    "arguments": { "id": "T1", "title": "..." },
    "_meta": {
      "host": "dev-vm",
      "session_id": "abc-...",
      "agent_type": "store"
    }
  }
}
```

The hub stores these on every row created (`origin_host`, `origin_session`,
`origin_agent`) and on every WMS event POSTed to `/event`. v1 does not
partition queries by host — all remotes see all entities. v2 may add
namespacing or filtering, but the data is captured from day one.

### Auth (deferred)

v1 ships **without auth**. The hub is assumed to be on a trusted network
(homelab). The spec acknowledges this is a security boundary: anyone who
can reach `http://<hub>:9125/mcp/wms` can read and mutate WMS state.

Follow-up work:

- Bearer token generated at hub setup time, written to a hub file
- `teamster install-remote` reads the token and bakes it into the remote's
  `claude mcp add --transport http --header "Authorization: Bearer ..."`
- Hookd middleware validates the token on `/mcp/*` routes

Tracked as a TODO in the spec; not blocking v1.

## Implementation

See `skel/lib/scripts/install-remote.sh`, `skel/lib/scripts/remote-setup.sh`,
and `skel/lib/hook/teamster.py` for the implementation.

## Prerequisites on the remote

Required:
- SSH access (password or key)
- `python3` (3.8+, virtually universal)
- `claude` CLI installed and authenticated

Optional:
- `codex` CLI — auto-detected and wired if present (see Codex support on
  remotes above); a remote with no `codex` on `PATH` is unaffected.

NOT required:
- Go toolchain
- Pre-existing Teamster install
- Network access to anything other than the hub on TCP/9125

### macOS remotes

macOS hosts are supported as **remotes only** — the hub installer (`install.sh` /
`lib/installrunner.sh`) hard-fails on macOS with a message like:

```
ERROR: macOS is not supported as a Teamster hub.
This installer only runs on apt-based Linux (Debian/Ubuntu); do not run it on the Mac.

macOS is supported as a Teamster *remote* only. To enroll this Mac, go to your
Teamster server (the Linux hub) and run the remote installer there, pointing it
at this Mac over SSH:

    # on the Teamster server (NOT on the Mac):
    teamster install-remote <user>@<this-mac>

See docs/specs/REMOTE-INSTALL.md for details.
```

To install a macOS remote, run from the hub:

```bash
teamster install-remote user@your-mac
```

**macOS-specific prerequisites:**

- SSH access (same as Linux)
- `python3` 3.8+ — available via Xcode Command Line Tools (`xcode-select --install`)
  or Homebrew
- `claude` CLI installed and authenticated
- macOS 10.13 (High Sierra) or later — required for `launchctl bootstrap`

**PATH resilience — probe and remote-setup augment PATH:** SSH non-login
shells do not source `~/.zprofile`, and even a login shell may not place every
tool on `PATH`. Rather than depend on the remote's login-shell PATH being
correctly configured, both the probe (in `install-remote.sh`) and the
`remote-setup.sh` script **prepend a set of well-known install directories**
to `PATH` before resolving `python3` and `claude`:

```
$HOME/.local/bin        # Claude Code native installer
/opt/homebrew/bin       # Homebrew, Apple Silicon
/usr/local/bin          # Homebrew, Intel
$HOME/bin
$HOME/.npm-global/bin    # npm global installs
$PATH                    # whatever the login shell already provides
```

Prepending these is harmless on Linux (directories that do not exist are
silently skipped), so the same augmentation runs on both platforms.

The probe runs both tools together under that augmented PATH:

```bash
bash -lc 'export PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$HOME/bin:$HOME/.npm-global/bin:$PATH"; python3 --version && claude --version'
```

If that exits nonzero, it retries with `zsh -lc '…'`. Only bash and zsh are
tried; the remote-setup script is then invoked under whichever login shell
succeeded (`$REMOTE_SHELL`).

**Absolute `python3` for launchd.** After the probe succeeds, `install-remote.sh`
resolves the **absolute path** to `python3` (and `claude`) under the augmented
PATH and passes the python3 path to `remote-setup.sh` via `--python3 <abs-path>`.
This matters because the launchd LaunchAgent runs with a minimal PATH that does
**not** include Homebrew — so the plist's `ProgramArguments` invokes
`python3` by absolute path rather than relying on PATH resolution. `remote-setup.sh`
prefers the passed-in absolute path and falls back to `command -v python3`
under its own augmented PATH if none was supplied. The same absolute interpreter
is used for the inline Python merge steps (settings.json, plugin cache).

The net effect: `claude` and `python3` need only be **installed** on the remote
in one of the well-known locations — they do not need to be on the
non-interactive login PATH. A standard Homebrew install satisfies this with no
extra configuration.

**macOS teammate identity and cost attribution.** Agent-Teams teammates behave
differently on macOS than on the Linux hub, and the remote clients compensate:

- On the **hub/Linux**, dispatched teammates share the lead's `session_id`, and
  each teammate's hook payloads carry an inline `agent_type` field. Identity is
  read straight off the payload (`_agent_name = "@" + agent_type`).
- On **macOS**, each teammate runs as a **separate top-level Claude Code
  session** — its own `session_id`, its own transcript at
  `~/.claude/projects/<proj>/<session>.jsonl` (NOT under a `subagents/`
  subdirectory), and its hook payloads carry **no `agent_type`**. The teammate's
  name lives only in the top-level `agentName` field inside its own transcript
  (e.g. `{"agentName":"PizzaDude",...}` near the top of the file). Lead sessions
  have no `agentName`.

Both remote clients derive identity from that transcript so macOS teammates are
not misattributed to the lead:

- **`teamster.py`** (hook client): when a hook payload has no `agent_type` but
  carries `transcript_path`, it scans the head of the transcript (bounded to
  256 KB) for the first non-empty `agentName` and sets `event["agent_type"]` to
  it, so hookd resolves `@<name>` in the feed. Fork-per-event, so no cache.
- **`token-scraper.py`**: for each top-level session transcript it scans the
  head for `agentName` and attributes that session's cost to `@<agentName>`
  rather than the lead. Results are memoised per process **only when non-empty**
  — an empty result (the `agentName` record not yet written when the scraper
  polls) is not cached, so the next poll retries instead of permanently
  misattributing the teammate's cost to the lead.

Both scans are best-effort and never raise: an unreadable or not-yet-written
transcript leaves the event/attribution unchanged.

**Diagnostics — `TEAMSTER_DEBUG_RAW`.** Setting `TEAMSTER_DEBUG_RAW=1` in the
environment makes `teamster.py` append the verbatim hook stdin (plus a small
identity envelope: event name, tool, session id, top-level keys) to
`~/teamster/var/raw-hook-debug.jsonl` before any redaction or field-capping.
This is the tool for diagnosing missing `agent_type`/`agent_id` on a remote
(e.g. confirming macOS teammate payloads really do lack `agent_type`). It is
opt-in, gated on the env var, rotates at ~5 MB, and never raises — leave it
unset in normal operation. Example: `TEAMSTER_DEBUG_RAW=1 claude`.

## Prerequisites on the hub

- hookd running with `/mcp/*` routes enabled (this is the new hookd work)
- MySQL WMS database initialized and accessible
- Reachable from the remote on TCP/9125

## Idempotency

Running `teamster install-remote user@host` repeatedly is safe:

- Plugin and bin files are overwritten (updated)
- `settings.json` merge is additive (existing keys preserved; our hook entry
  is converted in place to the current form and deduplicated, see above)
- `etc/teamster-remote.json` is rewritten whole on every run
- `claude mcp add` is idempotent if existing entries are removed first or
  the script checks `claude mcp list` before adding
- `CLAUDE.md` append checks for existing marker text
- `.bashrc` PATH addition checks for existing entry
- Codex `config.toml` sections are marker-bounded (`mcp_servers` is
  skip-if-present; `otel`/`hooks`/`hooks-state` always re-derived and
  rewritten so a config change self-heals); the AGENTS.md merge and
  codex-scraper cron/launchd registration are also idempotent (marker
  check, cron-line replace-not-append)

On macOS, the launchd agent reinstall uses bootout-then-bootstrap: the
installer unloads any existing agent before loading the new plist, making
re-runs safe even if the plist content changes.

## Uninstall

**Linux:**

```bash
ssh user@host "
  rm -rf ~/teamster
  claude mcp remove activity
  claude mcp remove wms
  # Plugin: remove from ~/.claude/plugins/cache/teamster and from
  # ~/.claude/plugins/installed_plugins.json (no 'claude plugin uninstall'
  # subcommand exists yet)
  # Remove hooks from settings.json (manual or script)
  # Remove PATH entry from .bashrc:
  sed -i'' '/teamster\\/bin/d' ~/.bashrc
"
```

**macOS:**

```bash
ssh user@mac "
  # Unload and remove the launchd agent:
  launchctl bootout \"gui/\$(id -u)/net.bmj.teamster.token-scraper\" 2>/dev/null || true
  rm -f ~/Library/LaunchAgents/net.bmj.teamster.token-scraper.plist

  rm -rf ~/teamster
  claude mcp remove activity
  claude mcp remove wms
  # Plugin: same as Linux above
  # Remove hooks from settings.json (manual or script)
  # Remove PATH entry from .zshrc (macOS default login shell):
  sed -i '' '/teamster\\/bin/d' ~/.zshrc
"
```

## Windows remotes

> **Status: unverified on real Windows.** The code is covered by unit tests
> with faked `schtasks`, `icacls` and child processes, and by review. It has
> not yet run on a real Windows host. Treat the first install as acceptance
> testing, and expect fixes to follow it.

Native Windows (not WSL) is supported as a **remote only**, for Claude Code and
Codex CLI. The POSIX path (`remote-setup.sh`) is unchanged; Windows uses a
separate Python orchestrator, `lib/scripts/remote-setup.py`, so the same
script serves both the ssh push and the zip-bundle fallback.

### Prerequisites on the Windows host

- **OpenSSH Server**, running, with the hub's key authorized. For an
  administrator account the key goes in
  `C:\ProgramData\ssh\administrators_authorized_keys` (ASCII, ACL limited to
  Administrators and SYSTEM); `~\.ssh\authorized_keys` is ignored for admins.
  The one-time setup is in the kit's `SETUP-WINDOWS-SSH.md`. Verify from the
  hub with `ssh <user>@<host> 'cmd.exe /c ver'`. Accept the host key once,
  interactively, before any `BatchMode` run.
- **CPython 3.11 or newer from python.org**, installed with the `py` launcher.
  The Microsoft Store `python` alias (under `WindowsApps`) is rejected. Check
  in PowerShell with `py -3 --version`. A `pythonw.exe` must sit beside
  `python.exe`; the scheduled tasks use it so no console window appears.
- **Claude Code 2.1.336 or newer** and/or **Codex 0.174.0 or newer**. A runtime
  that is not installed is skipped; one that is installed but older than the
  floor makes the installer refuse before changing anything.
- An install directory whose path has **no spaces**. The default is
  `%USERPROFILE%\teamster`; if the profile path contains a space, pass
  `--remote-basedir` (for example `C:\teamster`).
- Network access from the Windows host to the hub on TCP/9125.

### Installing

From the hub:

```bash
# SSH push; the OS is detected (POSIX if `true` succeeds, otherwise `cmd.exe /c ver`)
teamster install-remote user@win-host --target-os windows --server hub.example.com:9125

# Profile path with a space, or any other non-default location
teamster install-remote user@win-host --target-os windows --remote-basedir 'C:\teamster'

# Show the plan; nothing is contacted or changed
teamster install-remote user@win-host --target-os windows --dry-run
```

`--target-os` is `auto` (default), `posix` or `windows`. `--remote-basedir` is
valid only for a Windows target. The hub probes `py -3`, stages the payload
with `tar`, ships it, and runs `remote-setup.py` from the staged tree on the
remote.

**Bundle fallback** (no ssh): build a zip on the hub, copy it to the Windows
host, and run it there.

```bash
teamster install-remote --emit-bundle teamster-windows.zip --server hub.example.com:9125
```

The zip contains the payload, `setup-config.json` (the hub address; edit
`server` if the host reaches the hub under a different name), and a
`README.txt`. On the Windows host, in PowerShell 5.1 or later, run one command
at a time:

```powershell
Expand-Archive -Path .\teamster-windows.zip -DestinationPath C:\teamster-bundle
py -3 C:\teamster-bundle\teamster\lib\scripts\remote-setup.py --config C:\teamster-bundle\setup-config.json
```

Add `--basedir C:\teamster` to the second command when the profile path has a
space. Re-running either form is safe: it upgrades in place.

`remote-setup.py` exits 0 on success, 2 when preflight refused (nothing was
changed) and 1 when it failed after changes began.

### What gets installed

All paths are under `<basedir>` (default `%USERPROFILE%\teamster`):

| Item | Purpose |
|---|---|
| `lib\`, `bin\`, `VERSION` | the client tree copied from the stage; `lib\plugin`, `lib\.claude-plugin` and `lib\codex-plugin` are replaced wholesale on upgrade |
| `etc\teamster-remote.json` | hub address and install location, UTF-8 without BOM; same contract as POSIX (see above) |
| `bin\codex-hook.cmd` | Codex hook launcher, written only when Codex is wired |
| `var\` | logs and scraper state; kept on uninstall unless `--purge` |
| Claude wiring | hooks, status line, `CLAUDE.md` block, MCP servers and plugin, applied by `remote-claude-setup.py` |
| Codex wiring | hooks (with a Windows `commandWindows` entry, trusted via `codex app-server hooks/list`), MCP config and plugin, applied by `remote-codex-setup.py` |

Claude Code 2.1.336 or newer is required on Windows; older versions are
refused. Hooks are written in exec form: the resolved `python.exe` is called
directly with `lib\hook\teamster.py` as an argument, with `onFailure:
continue`.

**Scheduled tasks**, in the `\Teamster` folder of Task Scheduler, run as the
installing user with an interactive token and no console window:

| Task | Runs |
|---|---|
| `token-scraper` | every minute |
| `codex-scraper` | every 10 minutes (only when Codex is wired) |
| `codex-rollout-context` | at logon, kept running and restarted on failure (only when Codex is wired) |

Windows CPython has no `AF_UNIX`, so the POSIX Codex context subscriber is not
used. `codex-rollout-context` tails the Codex rollout files and reports the
context gauge instead.

Running instances are stopped before files are replaced and before tasks are
removed, then `token-scraper` and `codex-rollout-context` are started. A task
starts immediately only if the user is logged on; otherwise it starts at the
next logon, and the installer's closing line lists what is running and what is
pending.

### Ownership fix-up for elevated ssh

For an administrator account, files an ssh session creates are owned by
`Administrators`, which the user's normal (non-elevated) sessions and the
scheduled tasks may be unable to modify. When the session is elevated, the
installer resets the owner to the installing user's SID and grants that user
full control on a bounded list: `<basedir>`, and the Claude and Codex
configuration files and directories it touches (`settings.json`, `CLAUDE.md`,
`.claude.json`, the plugins directory, the Codex home, `config.toml`,
`AGENTS.md` and the Codex skills directory). Session data (transcripts,
rollouts) is not recursed into. A non-elevated session skips this step.

### Uninstall

Run the installed copy, one command at a time:

```powershell
py -3 $env:USERPROFILE\teamster\lib\scripts\remote-setup.py --uninstall
py -3 C:\teamster\lib\scripts\remote-setup.py --uninstall --basedir C:\teamster
```

(The second form is for a custom `--remote-basedir`.) It stops and removes the
tasks, removes our hooks, status line, `CLAUDE.md` block and Codex wiring, then
deletes `bin`, `lib`, `etc` and `VERSION`. User data is kept, and so is `var`
unless `--purge` is added. Each runtime's undo reports a status:

- **removed**: all of its wiring is gone; the files are deleted.
- **partial**: the hook wiring is gone but something that cannot reference the
  files remains (for example MCP registrations when `claude` is not on `PATH`,
  or an unrecognised Teamster section in `AGENTS.md`). The files are deleted
  and the manual cleanup commands are printed in the final summary.
- **failed**, or a non-zero exit: hooks may still point into `lib`, so the
  files are **kept**, the tasks stay removed, and the installer exits 1. Fix the
  cause and re-run `--uninstall`.

### Known limits

- Unverified on real Windows until acceptance (see the status note above).
- The hub check at the end of an install only does `GET /health`; it sends no
  event, and an unreachable hub is a warning, not a failure.
- The install-time `/health` check uses Python `urllib`, which follows the
  Windows system proxy setting (or the `HTTP_PROXY` family of environment
  variables when set). The Python hook client uses `urllib` too. On a desktop
  with a proxy configured, the hub can show as unreachable although it is
  fine. To tell: run `py -3 -c "import urllib.request as u; print(u.getproxies())"`
  in PowerShell; a non-empty result means a proxy is in play. Exempt the hub
  host for the current session with `$env:NO_PROXY = "hub.example.com"`, and
  set it permanently with
  `[Environment]::SetEnvironmentVariable("NO_PROXY", "hub.example.com", "User")`.
  Running Claude and Codex sessions and the scheduled tasks only pick it up
  after a restart: sign out and back in, or restart them and end and run the
  tailer task.
- Files under `lib\plugin` held open by a running Claude Code cannot be
  replaced; the installer reports them. Close Claude Code and re-run.
- Compressed (`.jsonl.zst`) Codex rollouts are skipped and logged.

## What's intentionally NOT included

- `feed` on the remote — operators watch the hub's `feed` to see the
  unified stream. Per-remote terminal views are out of scope.
- Local WMS database on the remote — there isn't one. All WMS state is
  on the hub.
- Cross-compilation of Go binaries — there are no Go binaries on the
  remote. The only deployed code is `teamster.py` plus markdown skills.
- Per-remote auth credentials — auth is a follow-up.

## Verification

The `verify` step (step 5 of `teamster install-remote`) sends a synthetic event
through the hook client. On success, the operator runs `feed` on the
hub and sees:

```
HH:MM:SS  install-verify  @<remote-host>  ...
```

For deeper verification, the operator runs Claude Code on the remote and:

1. Triggers a UserPromptSubmit (paste any prompt)
2. Watches the hub's `feed` for `[GOAL]` / `[THNK]` from the remote's
   `agent_type`
3. Runs a tool call (`Read` something), sees `[READ]`
4. Calls `/teamster:start` and confirms a team appears
5. Runs `wms_createOutcome` via the MCP, confirms it appears in WMS

A clean-install test against a disposable test VM (install a "remote", then
run `teamster install-remote` from the hub against it) proves the whole path
autonomously.

## Relationship to install.sh

`install.sh` is the interactive installer for the hub itself (walks through
choices, compiles Go binaries, installs hookd, etc.). The two installers
compose:

```
install.sh                        — hub install. One per hub.
teamster install-remote user@host — remote install. Run once per remote, from the hub.
```

A user installs the hub once, then runs `teamster install-remote user@hostA`,
`teamster install-remote user@hostB`, etc. for each remote that should participate.

## Security considerations (v1)

- Hookd listens on `:9125` and accepts MCP calls from any host that reaches
  it. v1 trusts the network boundary. **Do not expose hookd to the public
  internet without auth.**
- Hook events transit over HTTP (not HTTPS). Sensitive content like file
  paths and bash commands is in the payload. Acceptable on a trusted LAN;
  not acceptable across the public internet.
- The hook client sends event payloads. WMS calls are made by Claude Code
  itself via the MCP HTTP transport — these requests are exactly what the
  user typed or what the model produced.
- A compromised remote can spoof `host`/`agent_type` in MCP `_meta`. v2
  auth + signed identity solves this.
