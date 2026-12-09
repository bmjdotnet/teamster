#!/usr/bin/env python3
"""Teamster hook client (Python). Reads a Claude Code hook event from stdin,
enriches with host identity, POSTs to the hub's hookd. Fire-and-forget."""
from __future__ import annotations
import json, os, re, socket, subprocess, sys, urllib.request, urllib.error
import time
from datetime import datetime, timezone

# Bounded transcript scan for agentName — stop after this many bytes to keep
# each hook invocation fast. agentName appears near the top of child transcripts.
_TRANSCRIPT_SCAN_LIMIT = 256 * 1024  # 256 KB

_LOG_MAX_BYTES = 1_000_000  # rotate at ~1 MB

_REDACTED = "<redacted>"

# Credential shapes masked in shell commands before the event leaves this host.
# Byte-parity with src/internal/redact (the hub choke point) so a secret never
# even reaches the wire. Each pattern keeps the surrounding flag/key/structure
# and replaces only the secret value. Focused on DB/DSN/env/HTTP-auth vectors,
# not a universal scanner. Unquoted value classes stop at shell separators
# (;, &, |, whitespace) so a trailing separator survives redaction. Order
# matters: specific shapes precede the generic net.
_REDACT_RULES = [
    # scheme://user:SECRET@host — runs before the -u rule so a DSN passed as
    # -u <dsn> is masked here, not mistaken for basic auth.
    (re.compile(r"([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@]+:)[^\s@/]+(@)"), r"\1" + _REDACTED + r"\2"),
    # --password=SECRET / --password SECRET (unambiguous; runs for every tool)
    (re.compile(r"(--?password)(=|\s+)('[^']*'|\"[^\"]*\"|[^\s;&|]+)"), r"\1\2" + _REDACTED),
    # MYSQL_PWD=… PGPASSWORD=… *_TOKEN= *_SECRET= *API_KEY= …
    (re.compile(r"(?i)(^|\s)([A-Z][A-Z0-9_]*(?:PASSWORD|PASSWD|_PWD|_TOKEN|_SECRET|API_?KEY)=)('[^']*'|\"[^\"]*\"|[^\s;&|]+)"), r"\1\2" + _REDACTED),
    # CLAUDE_CODE_MESSAGING_SOCKET=… and any future CLAUDE_CODE_MESSAGING_* key
    (re.compile(r"(CLAUDE_CODE_MESSAGING_[A-Z_]+=)('[^']*'|\"[^\"]*\"|[^\s;&|]+)"), r"\1" + _REDACTED),
    # curl -u user:SECRET is handled by _redact_user_auth (match-then-decide).
    # Authorization: Bearer/Basic/… <token>
    (re.compile(r"(?i)(authorization:\s*(?:bearer|basic|token|digest)\s+)[^\s\"']+"), r"\1" + _REDACTED),
    # generic key=value secret params (value stops at shell separators ; & |)
    (re.compile(r"(?i)\b(password|passwd|pwd|token|api[_-]?key|secret|access[_-]?key)=('[^']*'|\"[^\"]*\"|[^\s;&|'\"]+)"), r"\1=" + _REDACTED),
]

# curl -u/--user basic auth. A regex alone can't both fully mask a password of
# any shape AND skip a credentialed DSN (no lookahead parity with RE2), so the
# value is inspected in code. Mirrors redactUserAuth in src/internal/redact.
_USER_AUTH = re.compile(r"(-u|--user)(=|\s+)([^\s;&|]+)")


def _redact_user_auth(s):
    """Mask the password in a curl -u/--user argument, regardless of its leading
    character. Match-then-decide on the value:
      - already contains the placeholder -> a credentialed DSN the userinfo rule
        masked; leave unchanged so it is not double-mangled.
      - has a ":" -> basic auth user:pass; mask everything after the FIRST ":".
      - has no ":" -> bare username; not a secret; unchanged."""
    def repl(m):
        flag, sep, val = m.group(1), m.group(2), m.group(3)
        if _REDACTED in val:
            return m.group(0)
        i = val.find(":")
        if i < 0:
            return m.group(0)
        return flag + sep + val[:i + 1] + _REDACTED
    return _USER_AUTH.sub(repl, s)

# Attached mysql password -p<x> is too broad to run unconditionally (-p is also
# ssh's port, docker's port-map, etc.), so it applies only to mysql-family
# invocations. A bare -p (interactive prompt) is left alone. Mirrors mysqlRules.
_MYSQL_FAMILY = re.compile(r"\b(?:mysql|mariadb|mysqldump|mysqladmin|mysqlshow|mysqlcheck)\b")
_REDACT_MYSQL_RULES = [
    (re.compile(r"(^|\s)(-p)'[^']*'"), r"\1\2" + _REDACTED),
    (re.compile(r'(^|\s)(-p)"[^"]*"'), r"\1\2" + _REDACTED),
    (re.compile(r"(^|\s)(-p)[^\s'\"]+"), r"\1\2" + _REDACTED),
]


def _redact(s):
    """Mask credential shapes in a shell-command string. Never raises."""
    try:
        for pat, repl in _REDACT_RULES:
            s = pat.sub(repl, s)
        s = _redact_user_auth(s)
        if _MYSQL_FAMILY.search(s):
            for pat, repl in _REDACT_MYSQL_RULES:
                s = pat.sub(repl, s)
        return s
    except Exception:
        return s


def _redact_event(event):
    """Redact the command field of a tool event in place. Never raises — a
    redaction failure must not block Claude Code or drop the event."""
    try:
        ti = event.get("tool_input")
        if isinstance(ti, dict):
            cmd = ti.get("command")
            if isinstance(cmd, str) and cmd:
                ti["command"] = _redact(cmd)
        elif isinstance(ti, str) and ti:
            event["tool_input"] = _redact(ti)
    except Exception:
        pass


def _basedir() -> str:
    """The client tree: TEAMSTER_BASEDIR (set in settings.json env by
    remote-setup.sh --basedir), else the tree this script is installed in (lib/hook/ or bin/), else ~/teamster."""
    env = os.environ.get("TEAMSTER_BASEDIR")
    if env:
        return env
    here = os.path.dirname(os.path.abspath(__file__))
    for cand in (os.path.join(here, "..", ".."), os.path.join(here, "..")):
        if os.path.isfile(os.path.join(cand, "lib", "hook", "teamster.py")):
            return os.path.abspath(cand)
    return os.path.join(os.path.expanduser("~"), "teamster")


def _remote_config() -> dict:
    """<basedir>/etc/teamster-remote.json, written at remote install. Any problem
    (absent, unreadable, bad JSON, not an object) yields {} so hooks never fail on it."""
    try:
        with open(os.path.join(_basedir(), "etc", "teamster-remote.json"), "rb") as f:
            cfg = json.loads(f.read(65536).decode("utf-8-sig"))
        return cfg if isinstance(cfg, dict) else {}
    except (OSError, ValueError):
        return {}


def _remote_str(cfg: dict, key: str) -> str:
    v = cfg.get(key)
    return v.strip() if isinstance(v, str) else ""


def _claude_config_dir() -> str:
    d = os.environ.get("CLAUDE_CONFIG_DIR")
    return os.path.expanduser(d) if d else os.path.join(os.path.expanduser("~"), ".claude")


def _read_version() -> str:
    """Read the install's stamped version. install.sh writes <basedir>/VERSION;
    a source checkout has VERSION at the repo root. Falls back to 'dev'."""
    here = os.path.dirname(os.path.abspath(__file__))
    for path in (
        os.path.join(_basedir(), "VERSION"),
        os.path.join(here, "..", "..", "..", "VERSION"),
    ):
        try:
            with open(path) as f:
                v = f.read().strip()
                if v:
                    return v
        except OSError:
            continue
    return "dev"


__version__ = _read_version()


def _dump_raw_debug(raw: str, event: dict) -> None:
    """Append a capture record to <basedir>/var/raw-hook-debug.jsonl.

    Activated by setting TEAMSTER_DEBUG_RAW to any non-empty value, e.g.:
        TEAMSTER_DEBUG_RAW=1 claude
    The file captures the verbatim stdin string plus a structured envelope
    with identity fields — useful for diagnosing missing agent_type/agent_id
    on remote hosts. Rotates at ~5 MB like hook-errors.log. Never raises.
    """
    try:
        log_dir = os.path.join(_basedir(), "var")
        os.makedirs(log_dir, exist_ok=True)
        log_path = os.path.join(log_dir, "raw-hook-debug.jsonl")
        try:
            if os.path.getsize(log_path) > 5_000_000:
                os.replace(log_path, log_path + ".old")
        except OSError:
            pass
        record = {
            "captured_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "hook_event_name": event.get("hook_event_name"),
            "tool_name": event.get("tool_name"),
            "session_id": event.get("session_id"),
            "top_level_keys": sorted(event.keys()),
            "raw_stdin": raw,
        }
        with open(log_path, "a") as f:
            f.write(json.dumps(record) + "\n")
    except Exception:
        pass  # debug logging must never block Claude Code


def _log_error(host: str, url: str, error_type: str, error_msg: str, http_status: int = 0) -> None:
    """Append a JSON line to <basedir>/var/hook-errors.log. Never raises."""
    try:
        log_dir = os.path.join(_basedir(), "var")
        os.makedirs(log_dir, exist_ok=True)
        log_path = os.path.join(log_dir, "hook-errors.log")
        # rotate: rename to .old when file exceeds _LOG_MAX_BYTES
        try:
            if os.path.getsize(log_path) > _LOG_MAX_BYTES:
                os.replace(log_path, log_path + ".old")
        except OSError:
            pass
        entry = {
            "ts": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "host": host,
            "url": url,
            "error_type": error_type,
            "error_msg": error_msg,
        }
        if http_status:
            entry["http_status"] = http_status
        with open(log_path, "a") as f:
            f.write(json.dumps(entry) + "\n")
    except Exception:
        pass  # logging failure must never block Claude Code


def _agent_name_from_transcript(path):
    """Derive agentName from a Claude Code transcript file.

    On macOS, dispatched teammates run as top-level sessions and carry no
    agent_type in hook payloads. Their transcript's early lines contain a
    top-level "agentName" field (e.g. {"agentName":"PizzaDude",...}) that
    identifies the teammate. Lead sessions have no agentName.

    Scans at most _TRANSCRIPT_SCAN_LIMIT bytes, stopping at the first line
    containing a non-empty agentName. No caching — this client is fork-per-event
    so each invocation is a fresh process.

    Returns the agentName string, or "" if not found or on any error.
    Never raises.
    """
    result = ""
    try:
        bytes_read = 0
        with open(path, "rb") as f:
            for raw_line in f:
                bytes_read += len(raw_line)
                if bytes_read > _TRANSCRIPT_SCAN_LIMIT:
                    break
                if b"agentName" not in raw_line:
                    continue
                try:
                    rec = json.loads(raw_line)
                    name = rec.get("agentName", "")
                    if name and isinstance(name, str):
                        result = name
                        break
                except (json.JSONDecodeError, TypeError, AttributeError):
                    continue
    except Exception:
        pass  # unreadable transcript → leave event unchanged
    return result


# Port of src/internal/hook/parentargs.go. Field-for-field parity with the Go
# client: hookd must not be able to tell which client sent an event. Change the
# two together; the shared fixture src/internal/hook/testdata/parentargs_parity.json
# is run by both test suites.

# Measured on 2.1.317: hook client -> `/bin/sh -c <cmd>` -> claude. The cap
# leaves slack without letting the walk wander into a user's shell tree.
_MAX_ANCESTOR_HOPS = 4


def _parse_stat_ppid(s):
    """ppid from /proc/<pid>/stat: "pid (comm) S ppid ...". comm may contain
    spaces and parens, so anchor on the LAST ')'. Raises ValueError."""
    i = s.rfind(")")
    if i < 0:
        raise ValueError("no comm")
    f = s[i + 1:].split()
    if len(f) < 2:
        raise ValueError("short stat")
    return int(f[1])


def _linux_cmdline(pid):
    with open("/proc/%d/cmdline" % pid, "rb") as f:
        raw = f.read()
    return raw.rstrip(b"\0").decode("utf-8", errors="replace").split("\0")


def _linux_ppid(pid):
    with open("/proc/%d/stat" % pid, "rb") as f:
        return _parse_stat_ppid(f.read().decode("utf-8", errors="replace"))


class _PsProc:
    """macOS has no /proc: one `ps` per hop gives both ppid and args. ps
    space-joins argv, so argv is re-split on whitespace; identity flag values
    (names, session uuids) never contain spaces."""

    def __init__(self):
        self._cache = {}

    def _row(self, pid):
        if pid not in self._cache:
            out = subprocess.check_output(
                ["ps", "-p", str(pid), "-o", "ppid=", "-o", "args="],
                timeout=1, stderr=subprocess.DEVNULL,
            ).decode("utf-8", errors="replace")
            f = out.split()
            if len(f) < 2:
                raise ValueError("no ps row for %d" % pid)
            self._cache[pid] = (int(f[0]), f[1:])
        return self._cache[pid]

    def cmdline(self, pid):
        return self._row(pid)[1]

    def ppid(self, pid):
        return self._row(pid)[0]


def _is_claude_process(argv0):
    """A binary named claude, or one under the versioned install directory
    (.../claude/versions/<ver>). argv[0], never the exe link: the claude binary
    is multi-call (a bundled tool runs as argv[0] "bfs" under claude's exe).
    Same known limit as the Go predicate: a nested claude behind a wrapper with
    another argv[0] (node cli.js, a shim) is climbed past."""
    base = argv0.rstrip("/").rsplit("/", 1)[-1]
    return base == "claude" or "/claude/versions/" in argv0


def _parse_identity_flags(argv):
    a = {"agent_name": "", "parent_session_id": "", "agent_id": ""}
    keys = {"--agent-name": "agent_name", "--parent-session-id": "parent_session_id",
            "--agent-id": "agent_id"}
    i = 0
    while i < len(argv):
        flag, eq, val = argv[i].partition("=")
        key = keys.get(flag)
        if key is not None:
            if not eq:
                if i + 1 < len(argv):
                    i += 1
                    a[key] = argv[i]
            else:
                a[key] = val
        i += 1
    if not a["agent_name"] or not a["parent_session_id"]:
        return None
    return a


def _walk_parent_args(cmdline, ppid, start):
    """Climb from start toward the claude process that owns this hook client.
    Climb past anything that is not claude; stop at the first claude. A process
    carrying both identity flags is a match whatever it is called. The first
    claude without them ends the walk with no identity (a nested `claude -p`
    under a teammate must not inherit the teammate's name). Every failure (read
    error, hop cap, pid 1) is toward no identity."""
    pid = start
    hop = 0
    while hop < _MAX_ANCESTOR_HOPS and pid > 1:
        try:
            argv = cmdline(pid)
        except Exception:
            return None
        if not argv:
            return None
        a = _parse_identity_flags(argv)
        if a is not None:
            return a
        if _is_claude_process(argv[0]):
            return None
        try:
            pid = ppid(pid)
        except Exception:
            return None
        hop += 1
    return None


def _owner_claude_pid(cmdline, ppid, start):
    """pid of the nearest claude ancestor of this hook client, or None. Mirrors
    walkOwnerPID in parentargs.go: the first process carrying both identity
    flags or recognised as claude is the owner; same hop cap; every failure is
    toward None."""
    pid = start
    hop = 0
    while hop < _MAX_ANCESTOR_HOPS and pid > 1:
        try:
            argv = cmdline(pid)
        except Exception:
            return None
        if not argv:
            return None
        if _parse_identity_flags(argv) is not None or _is_claude_process(argv[0]):
            return pid
        try:
            pid = ppid(pid)
        except Exception:
            return None
        hop += 1
    return None


def _claude_pid():
    """Module-level so tests (which run under a live claude) can replace it."""
    try:
        if os.path.isdir("/proc/self"):
            return _owner_claude_pid(_linux_cmdline, _linux_ppid, os.getppid())
        if sys.platform == "darwin":
            ps = _PsProc()
            return _owner_claude_pid(ps.cmdline, ps.ppid, os.getppid())
    except Exception:
        pass
    return None


def _parent_identity():
    """Identity flags of the process that owns this hook client, or None.
    Module-level so tests (which run under a live claude) can replace it."""
    try:
        if os.path.isdir("/proc/self"):
            return _walk_parent_args(_linux_cmdline, _linux_ppid, os.getppid())
        if sys.platform == "darwin":
            ps = _PsProc()
            return _walk_parent_args(ps.cmdline, ps.ppid, os.getppid())
    except Exception:
        pass
    return None


def _dedup_dir():
    return os.environ.get("TEAMSTER_DEDUP_DIR") or os.path.join(_basedir(), "var", "dedup")


# UserPromptSubmit context, verbatim from src/internal/hook/hook.go
# (test_teamster_prompt_inject.py fails if they drift).
ACTIVITY_INSTRUCTION = (
    "Before starting work this turn, call reportActivity(type, message) "
    "and setOverallIntent(message) if not already set. "
    "Types: thought, reading, writing, executing, planning, reviewing. "
    "Keep messages under 8 words, imperative: 'inspect host health', 'fix auth bug'. "
    "Call completeActivity(message) when you finish a task or turn's objective. "
    "If working on a WMS-tracked entity and you haven't called wms_setFocus yet this session, "
    "do so now \u2014 it's the cost-bearing focus (reportActivity is cosmetic only)."
)

TEAM_DISPATCH_INSTRUCTION = (
    "\n\n"
    "When dispatching parallel work, spawn named teammates, giving each a `name` for addressability drawn from the code or component it owns, not a role. "
    "Route follow-up work by affinity: prefer an existing idle teammate that already holds the context, and spawn a new one only when none does. "
    "Content for a teammate goes in `mailbox_queue(to, body)`, which stores it but cannot always wake the recipient: send a SendMessage only when the result returns a `poke`, and then only that poke, copied verbatim (a decorated poke is not recognised), never content; otherwise send nothing, and the mail arrives by a wake or at the recipient's next check-in. Keep substance in the mailbox, not in your turn result: Claude Code truncates long turn results, while a mailbox body holds 32768 bytes, so end a turn that queued mail with a short result that points at it. "
    "Teammates message each other the same way, and the lead monitors but does not relay. "
    "Idle teammates keep their context and resume when woken, on their next turn, not instantly. "
    "Keep all teammates alive until the human operator reviews and accepts the work. "
    "Verify autonomously: build, test and exercise the result before presenting it as done."
)

BOOTSTRAP_NUDGE = (
    "\n\nNo Teamster session is active. Run /teamster:start to set up WMS "
    "tracking and the dispatch protocol before starting work."
)

_MODE_MARKER_TTL = 12 * 3600


def _mode_marker_path(session_id, dedup_dir):
    return os.path.join(dedup_dir, session_id[:12] + ".mode")


def _write_mode_marker(session_id, dedup_dir, mode):
    try:
        os.makedirs(dedup_dir, exist_ok=True)
        with open(_mode_marker_path(session_id, dedup_dir), "w") as f:
            f.write(mode)
    except OSError:
        pass


def _read_mode_marker(session_id, dedup_dir):
    """The fresh confirmed mode ("solo" or "team"), else "". Like Go's
    readModeMarker: stale or malformed markers are inert, and an honored read
    refreshes the mtime so a live session never ages out."""
    p = _mode_marker_path(session_id, dedup_dir)
    try:
        if time.time() - os.stat(p).st_mtime > _MODE_MARKER_TTL:
            return ""
        with open(p) as f:
            content = f.read().strip()
    except OSError:
        return ""
    if content in ("solo", "team"):
        try:
            os.utime(p, None)
        except OSError:
            pass
        return content
    return ""


def _has_team():
    teams = os.path.join(_claude_config_dir(), "teams")
    try:
        names = os.listdir(teams)
    except OSError:
        return False
    return any(os.path.isfile(os.path.join(teams, n, "config.json")) for n in names)


def _tool_input_dict(ti):
    if isinstance(ti, dict):
        return ti
    if isinstance(ti, str) and ti.startswith("{"):
        try:
            v = json.loads(ti)
            return v if isinstance(v, dict) else {}
        except ValueError:
            return {}
    return {}


def _apply_mode(event, dedup_dir):
    """Read the session's mode marker (stamping _mode as the Go client does),
    then record a setMode call. Returns effective solo: a fresh marker beats
    TEAMSTER_SOLO=1 in either direction."""
    session_id = event.get("session_id") or "unknown"
    mode = _read_mode_marker(session_id, dedup_dir)
    solo = os.environ.get("TEAMSTER_SOLO") == "1"
    if mode == "solo":
        solo = True
    elif mode == "team":
        solo = False
    event.pop("_mode", None)
    if mode:
        event["_mode"] = mode
    name = event.get("tool_name") or ""
    if (event.get("hook_event_name") == "PreToolUse"
            and name.startswith("mcp__activity__") and "setMode" in name):
        want = _tool_input_dict(event.get("tool_input")).get("mode")
        if want in ("solo", "team"):
            _write_mode_marker(session_id, dedup_dir, want)
    return solo


def _prompt_context(solo, hub_ctx):
    """UserPromptSubmit context, composed locally like the Go client. hookd's
    reply always leads with the ungated activity+dispatch text; only what it
    appends after that (e.g. a pressure nudge) is kept."""
    ctx = ACTIVITY_INSTRUCTION
    if not solo:
        ctx += TEAM_DISPATCH_INSTRUCTION
        if not _has_team():
            ctx += BOOTSTRAP_NUDGE
    hub_default = ACTIVITY_INSTRUCTION + TEAM_DISPATCH_INSTRUCTION
    if hub_ctx.startswith(hub_default):
        hub_ctx = hub_ctx[len(hub_default):]
    hub_ctx = hub_ctx.strip("\n")
    if hub_ctx:
        ctx += "\n\n" + hub_ctx
    return ctx


def _apply_parent_identity(event, dedup_dir):
    """Stamp the tmux teammate identity from the owning process's argv. Mirrors
    applyParentIdentity in parentargs.go, including its agent_id guard: the
    argv describes this event's agent only when the payload agent_id is empty
    or equals the process's own --agent-id; any other id is a nested agent
    (a teammate's subagent) and gets the teammate's flags NOT applied.
    _agent_name_src="argv" is the vouch hookd keys on, so it is set only after
    that guard. --team-name is ignored: it is the harness's implicit
    session-<prefix8> namespace, never a registered team."""
    a = _parent_identity()
    session_id = event.get("session_id") or "unknown"
    if not isinstance(session_id, str):
        session_id = "unknown"
    if not a or a["parent_session_id"] == session_id:
        return
    agent_id = event.get("agent_id") or ""
    if not isinstance(agent_id, str):
        agent_id = ""
    if agent_id and agent_id != a["agent_id"]:
        _note_argv_skip(dedup_dir, session_id, agent_id, a)
        return
    name = a["agent_name"]
    # "@" + name is stored in agent_roster.agent_name varchar(64).
    if len(name.encode("utf-8")) > 63 or any(c in name for c in " \t\r\n"):
        return
    event["_agent_name"] = "@" + (name[1:] if name.startswith("@") else name)
    event["_agent_name_src"] = "argv"
    event["_parent_session_id"] = a["parent_session_id"]


def _note_argv_skip(dedup_dir, session_id, event_agent_id, a):
    """Findable trace when the payload agent_id differs from argv --agent-id.
    Same file, line format and 4 KiB cap as noteArgvSkip in parentargs.go.
    Best-effort; never raises."""
    if not dedup_dir:
        return
    try:
        os.makedirs(dedup_dir, exist_ok=True)
        path = os.path.join(dedup_dir, session_id[:12] + ".argvskip")
        with open(path, "a+") as f:
            if os.fstat(f.fileno()).st_size > 4096:
                return
            f.seek(0)
            if ("event_agent_id=" + event_agent_id + " ") in f.read():
                return
            f.write("event_agent_id=%s argv_agent_id=%s argv_name=%s\n"
                    % (event_agent_id, a["agent_id"], a["agent_name"]))
    except Exception:
        pass


# Agent spawn outcome, ported from src/internal/hook/agentspawn.go (parity
# pinned by src/internal/hook/testdata/agentspawn_parity.json). hookd uses the
# two forwarded values to retire or bind the spawn's queued name entry.
_AGENT_SPAWN_TEAMMATE = "teammate_spawned"
_AGENT_SPAWN_ASYNC = "async_launched"
# RE2's \s is [\t\n\f\r ]; Python's is wider, so spell it out.
_AGENT_ID_LINE = re.compile(r"^agentId:[\t\n\f\r ]*([A-Za-z0-9_-]{1,64})", re.M)


def _agent_spawn_outcome(resp):
    """(status, agent_id) from an Agent PostToolUse tool_response; ("", "")
    for any other shape. Never raises."""
    status, agent_id = "", ""
    try:
        if isinstance(resp, dict):
            st = resp.get("status")
            status = st if isinstance(st, str) else ""
            if status == _AGENT_SPAWN_ASYNC:
                aid = resp.get("agentId")
                agent_id = aid if isinstance(aid, str) else ""
                if not agent_id:
                    aid = resp.get("agent_id")
                    agent_id = aid if isinstance(aid, str) else ""
        elif isinstance(resp, str):
            try:
                m = json.loads(resp)
            except ValueError:
                m = None
            if isinstance(m, dict):
                return _agent_spawn_outcome(m)
            if resp.startswith("Spawned successfully."):
                status = _AGENT_SPAWN_TEAMMATE
            elif resp.startswith("Async agent launched successfully."):
                status = _AGENT_SPAWN_ASYNC
                mm = _AGENT_ID_LINE.search(resp)
                if mm:
                    agent_id = mm.group(1)
        elif isinstance(resp, list):
            for b in resp:
                if isinstance(b, dict):
                    t = b.get("text")
                    if isinstance(t, str) and t:
                        st, aid = _agent_spawn_outcome(t)
                        if st:
                            return st, aid
    except Exception:
        return "", ""
    if status not in (_AGENT_SPAWN_TEAMMATE, _AGENT_SPAWN_ASYNC):
        return "", ""
    if len(agent_id.encode("utf-8", "surrogatepass")) > 64 or any(c in agent_id for c in "/\\ "):
        agent_id = ""
    return status, agent_id


def _task_kind_from_sidecar(event: dict) -> str:
    """Read taskKind from this agent's local .meta.json sidecar.

    hookd cannot see a remote host's filesystem, so it needs the client to
    forward the kind (hookd uses it only when it cannot read the sidecar
    itself). The sidecar lives at <transcript dir>/subagents/agent-<id>.meta.json.
    Bounded (one small read) and total: any error returns "".
    """
    try:
        agent_id = event.get("agent_id") or ""
        tp = event.get("transcript_path") or ""
        if not agent_id or not tp or "/" in agent_id or ".." in agent_id:
            return ""
        base = tp[:-6] if tp.endswith(".jsonl") else tp
        path = os.path.join(base, "subagents", "agent-" + agent_id + ".meta.json")
        with open(path, "rb") as f:
            kind = json.loads(f.read(65536)).get("taskKind", "")
        return kind if isinstance(kind, str) and len(kind) <= 64 else ""
    except Exception:
        return ""


_MODEL_TAIL_BYTES = 32 * 1024


def _model_from_transcript(path):
    """Model of the last assistant message in the transcript's final 32KB.

    Port of the Go client's getModelFromTranscript. Never raises.
    """
    model = ""
    try:
        with open(path, "rb") as f:
            f.seek(0, os.SEEK_END)
            start = max(0, f.tell() - _MODEL_TAIL_BYTES)
            f.seek(start)
            lines = f.read().split(b"\n")
        if start > 0:
            lines = lines[1:]
        for line in lines:
            if b'"assistant"' not in line:
                continue
            try:
                rec = json.loads(line)
            except Exception:
                continue
            if not isinstance(rec, dict) or rec.get("type") != "assistant":
                continue
            msg = rec.get("message")
            m = msg.get("model") if isinstance(msg, dict) else None
            if isinstance(m, str) and m and not m.startswith("<"):
                model = m
    except Exception:
        pass
    return model


def _event_model(event):
    """The _model the Go client would attach to this event.

    Read from transcript_path, except on SubagentStart, whose transcript_path
    is the parent's: there it is the child's own transcript, then its sidecar's
    launch-time alias, else nothing (hookd records it on the child's roster row).
    """
    tp = event.get("transcript_path") or ""
    if not isinstance(tp, str) or not tp:
        return ""
    if event.get("hook_event_name") != "SubagentStart":
        return _model_from_transcript(tp)
    agent_id = event.get("agent_id") or ""
    if not isinstance(agent_id, str) or not agent_id or "/" in agent_id or ".." in agent_id:
        return ""
    base = os.path.join(tp[:-6] if tp.endswith(".jsonl") else tp, "subagents", "agent-" + agent_id)
    model = _model_from_transcript(base + ".jsonl")
    if model:
        return model
    try:
        with open(base + ".meta.json", "rb") as f:
            m = json.loads(f.read(65536)).get("model", "")
        return m if isinstance(m, str) and len(m) <= 128 else ""
    except Exception:
        return ""


def main():
    remote = _remote_config()
    host = (os.environ.get("TEAMSTER_HOST") or _remote_str(remote, "host")
            or socket.gethostname().split('.')[0])
    url = os.environ.get("TEAMSTER_HOOK_SERVER_URL") or _remote_str(remote, "hub_url")

    try:
        raw = sys.stdin.buffer.read().decode("utf-8-sig", "replace")
        if not raw.strip():
            return
        event = json.loads(raw)
    except Exception as e:
        _log_error(host, url, type(e).__name__, str(e))
        return  # never block Claude on parse failure

    # Opt-in raw capture: dump verbatim stdin + identity envelope before any
    # redaction or field-capping. Set TEAMSTER_DEBUG_RAW=1 to activate.
    if os.environ.get("TEAMSTER_DEBUG_RAW"):
        _dump_raw_debug(raw, event)

    event.setdefault("_host", host)

    # On macOS, teammate sessions carry no agent_type in hook payloads.
    # Derive it from the transcript's agentName field so hookd can resolve
    # the teammate identity (EnrichRecord sets _agent_name = "@"+agent_type).
    # Only runs when agent_type is absent/empty and transcript_path is present.
    if not event.get("agent_type"):
        transcript_path = event.get("transcript_path", "")
        if transcript_path:
            name = _agent_name_from_transcript(transcript_path)
            if name:
                event["agent_type"] = name

    # Separate-session (tmux/pane) teammates: identity lives only on the owning
    # claude process's argv (--agent-name, --parent-session-id), never in the
    # hook payload. Bounded ancestry walk, same as the Go client.
    _apply_parent_identity(event, _dedup_dir())
    event.pop("_claude_pid", None)
    owner = _claude_pid()
    if owner:
        event["_claude_pid"] = owner
    # Capability marker: this client prints a Stop-block (hookd blocks only
    # when it is present).
    event.pop("_stop_block", None)
    if event.get("hook_event_name") == "Stop":
        event["_stop_block"] = 1
    solo = _apply_mode(event, _dedup_dir())

    # Before tool_response is capped below: the outcome lives in its text.
    if event.get("hook_event_name") == "PostToolUse" and event.get("tool_name") == "Agent":
        st, aid = _agent_spawn_outcome(event.get("tool_response"))
        if st:
            event["_agent_spawn_status"] = st
            if aid:
                event["_agent_spawn_id"] = aid

    # In-process teammates: forward the sidecar's taskKind so hookd can pick
    # the mailbox name (spawn name vs unique roster name) for a host whose
    # sidecar it cannot read. Discard anything the payload itself claimed.
    event.pop("_model", None)
    model = _event_model(event)
    if model:
        event["_model"] = model

    event.pop("_task_kind", None)
    if event.get("hook_event_name") == "PreToolUse":
        kind = _task_kind_from_sidecar(event)
        if kind:
            event["_task_kind"] = kind

    # Mask any credential inlined in a Bash command before it leaves this host.
    # Defense in depth: the hub redacts again at ingest, but scrubbing here means
    # the secret never even touches the wire from a remote client.
    _redact_event(event)

    hook_event = event.get("hook_event_name")
    resp = {}
    hub_ctx = _post_event(event, url, host, resp) if url else ""
    if hook_event == "Stop" and resp.get("decision") == "block" and resp.get("reason"):
        sys.stdout.buffer.write(_stop_block_output(resp["reason"]).encode("utf-8"))
        sys.stdout.flush()
        return
    if hook_event == "UserPromptSubmit":
        hub_ctx = _prompt_context(solo, hub_ctx)
    if hub_ctx and hook_event in ("PreToolUse", "UserPromptSubmit"):
        sys.stdout.buffer.write(_context_output(hook_event, hub_ctx).encode("utf-8"))
        sys.stdout.flush()


def _context_output(hook_event, ctx):
    """The hook stdout handing Claude Code additionalContext, byte-identical to
    the Go client's contextOutput (json.Marshal: sorted keys, compact, HTML
    and U+2028/U+2029 escaped); src/internal/hook/testdata/
    context_output_parity.json pins both."""
    s = json.dumps({"hookSpecificOutput": {"additionalContext": ctx, "hookEventName": hook_event}},
                   sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    for ch, esc in (("<", "\\u003c"), (">", "\\u003e"), ("&", "\\u0026"),
                    ("\u2028", "\\u2028"), ("\u2029", "\\u2029")):
        s = s.replace(ch, esc)
    return s


def _stop_block_output(reason):
    """The hook stdout that keeps a Stop from ending the turn, byte-identical to
    the Go client's stopBlockOutput; testdata/stop_block_parity.json pins both."""
    s = json.dumps({"decision": "block", "reason": reason},
                   sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    for ch, esc in (("<", "\\u003c"), (">", "\\u003e"), ("&", "\\u0026"),
                    ("\u2028", "\\u2028"), ("\u2029", "\\u2029")):
        s = s.replace(ch, esc)
    return s


def _post_event(event, url, host, resp=None):
    """POST the event to hookd; return its additionalContext or "". When resp is
    a dict it receives hookd's decision/reason. Never raises."""
    # Cap large fields that hookd's buildRecord never persists. Without this,
    # PostToolUse events with big tool_response exceed hookd's 1MB body limit.
    for key in ("tool_response", "stop_response", "last_assistant_message"):
        v = event.get(key)
        if isinstance(v, str) and len(v) > 1024:
            event[key] = v[:1024]
    ti = event.get("tool_input")
    if isinstance(ti, str) and len(ti) > 32768:
        event["tool_input"] = ti[:32768]

    body = json.dumps(event).encode("utf-8")
    req = urllib.request.Request(url, data=body, method="POST",
                                 headers={"Content-Type": "application/json"})
    try:
        http_resp = urllib.request.urlopen(req, timeout=2)
        resp_body = http_resp.read(4096)
        if resp_body:
            try:
                parsed = json.loads(resp_body)
                if resp is not None:
                    for k in ("decision", "reason"):
                        if isinstance(parsed.get(k), str):
                            resp[k] = parsed[k]
                ctx = parsed.get("additionalContext", "")
                if isinstance(ctx, str):
                    return ctx
            except (json.JSONDecodeError, TypeError, AttributeError):
                pass
    except urllib.error.HTTPError as e:
        _log_error(host, url, "HTTPError",
                   f"event={event.get('hook_event_name')!r}: {e}",
                   http_status=e.code)
    except Exception as e:
        _log_error(host, url, type(e).__name__,
                   f"event={event.get('hook_event_name')!r}: {e}")
    # never block Claude on hub unavailability
    return ""


if __name__ == "__main__":
    main()
