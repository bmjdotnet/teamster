#!/usr/bin/env python3
"""remote-codex-setup: the Python port of internal/codexconfig for a Go-less
Codex remote. Invoked by remote-setup.sh (WP-R4) after ~/teamster/ has been
staged, so it wires ~/.codex/config.toml, ~/.codex/skills/, and AGENTS.md the
same way cmd/teamster-install's wireCodex() does on the hub — same marker
scheme, same backup-then-doctor-gate discipline, same hook trust-hash
algorithm — reproduced here because a remote has no Go toolchain (operator
directive: remote components are pure-stdlib Python, never Go).

WP-R1 transport ruling (research/wp-r1-transport/README.md): codex speaks
MCP over HTTP natively (`codex mcp add --url` / bare `url = "..."` form,
wire-verified at 0.137.0 and 0.142.5). So unlike the hub's stdio
`[mcp_servers.*]` tables (command + args + env pointing at local Go
binaries), remote registrations are direct-HTTP: `url = "http://<hub>/mcp/
<id>"` pointed straight at hookd — no local MCP process, no proxy. Identity
still flows via `x-codex-turn-metadata` + clientInfo, unchanged by transport.

Every config.toml write here follows codexconfig's contract exactly:
marker-bounded section (`# >>> teamster:<name> >>>` / `# <<< ... <<<`),
backup before write (.pre-teamster once + a timestamped .bak every run),
`codex --strict-config doctor --json` gated on checks["config.load"].status
(NEVER overallStatus — other checks flap for reasons unrelated to whether
the write is well-formed), and a restore-to-backup + hard failure if the
gate rejects it. See internal/codexconfig/{sectionpatch,doctor,installbackup
(ported inline below), hooktrust}.go for the reference implementation this
mirrors — TrustedHash/HookStateKey in particular are byte-verified against
that Go code in test_remote_codex_setup.py, not just structurally similar.

Reliability posture: unlike codex-hook.py/codex-scraper.py (continuously
invoked, exit-0-always, never block), THIS is a one-shot install step run
once per `teamster install-remote` — like the Go installer it mirrors, it
exits nonzero and prints a clear error on any real failure (doctor gate
rejects a write, staged assets missing) so remote-setup.sh's `|| die`
wrapper catches it. The one case that is NOT a failure: codex simply isn't
installed on this remote and --codex-mode is unset (auto-detect) — that
exits 0 with CODEX_STATUS=skipped, mirroring the hub's own auto-detect
posture (probeCodex + wireCodex's "not detected — skipped" summary).

Prints exactly one `CODEX_STATUS=<skipped|wired|refused|removed|partial>`
line to stdout so the orchestrator can decide whether to also schedule
codex-scraper.py. `refused` (Windows codex below the floor) exits 3;
`removed`/`partial` are the --uninstall outcomes.
"""
from __future__ import annotations

import argparse
import json
import ntpath
import os
import queue
import re
import shlex
import shutil
import subprocess
import sys
import threading
import time


# ---------------------------------------------------------------------------
# installbackup port (internal/installbackup/backup.go)
# ---------------------------------------------------------------------------

def backup(path: str) -> str:
    """Preserve path's current content before an overwrite. Returns the
    timestamped backup path, or "" if path didn't exist (nothing to
    preserve — callers pass "" to restore() to mean "roll back to
    file-did-not-exist"). First-ever call also makes path+".pre-teamster",
    never touched again."""
    if not os.path.exists(path):
        return ""

    pre_teamster = path + ".pre-teamster"
    if not os.path.exists(pre_teamster):
        _copy_file(path, pre_teamster)

    ts = path + "." + time.strftime("%Y%m%dT%H%M%SZ", time.gmtime()) + ".bak"
    _copy_file(path, ts)
    return ts


def restore(backup_path: str, path: str) -> None:
    """Roll path back to backup_path's content (used when the doctor gate
    rejects a write). Empty backup_path means Backup found nothing to
    preserve, so path is removed rather than left with rejected content."""
    if not backup_path:
        if os.path.exists(path):
            os.remove(path)
        return
    _copy_file(backup_path, path)


def _copy_file(src: str, dst: str) -> None:
    with open(src, "rb") as f:
        data = f.read()
    mode = os.stat(src).st_mode
    with open(dst, "wb") as f:
        f.write(data)
    os.chmod(dst, mode & 0o777)


# ---------------------------------------------------------------------------
# sectionpatch port (internal/codexconfig/sectionpatch.go)
# ---------------------------------------------------------------------------

SKIP_IF_PRESENT = "skip"
ALWAYS_UPSERT = "always"

_BLANK_RUN_RE = re.compile(r"\n{3,}")


def _marker_lines(name: str):
    return f"# >>> teamster:{name} >>>", f"# <<< teamster:{name} <<<"


def _section_re(name: str):
    start, end = _marker_lines(name)
    return re.compile(re.escape(start) + r"(?:.*?)" + re.escape(end) + r"\n?", re.DOTALL)


def _contains_line(content: str, line: str) -> bool:
    return any(l.strip() == line for l in content.split("\n"))


def _collapse_blank_runs(content: str) -> str:
    return _BLANK_RUN_RE.sub("\n\n", content)


def upsert_section(content: str, name: str, body: str, literal_header: str, policy: str):
    """Idempotently write a Teamster-owned, marker-bounded block named `name`
    into content. Returns (new_content, result) where result is a dict with
    changed/skipped_existing/unmarked_collision booleans — mirrors
    UpsertSection's UpsertResult exactly."""
    re_ = _section_re(name)
    has_marker = re_.search(content) is not None

    if not has_marker and literal_header and _contains_line(content, literal_header):
        return content, {"changed": False, "skipped_existing": False, "unmarked_collision": True}

    if has_marker and policy == SKIP_IF_PRESENT:
        return content, {"changed": False, "skipped_existing": True, "unmarked_collision": False}

    stripped = re_.sub("", content)
    stripped = _collapse_blank_runs(stripped.rstrip("\n"))

    start, end = _marker_lines(name)
    block = start + "\n" + body + end + "\n"

    if stripped.strip() == "":
        return block, {"changed": True, "skipped_existing": False, "unmarked_collision": False}
    return stripped + "\n\n" + block, {"changed": True, "skipped_existing": False, "unmarked_collision": False}


def remove_section(content: str, name: str) -> str:
    """Delete a previously-written marker span for name; no-op if absent.
    Uninstall-recipe helper, mirrors RemoveSection."""
    re_ = _section_re(name)
    if re_.search(content) is None:
        return content
    stripped = re_.sub("", content)
    return _collapse_blank_runs(stripped.rstrip("\n")) + "\n"


def _quote_toml_string(s: str) -> str:
    """Render s as a TOML basic string. Mirrors quoteTOMLString's use of Go's
    strconv.Quote for the value set this module ever renders (absolute
    paths, URLs, hostnames, mode names) — not a general TOML encoder."""
    out = ['"']
    for ch in s:
        if ch == "\\":
            out.append("\\\\")
        elif ch == '"':
            out.append('\\"')
        elif ch == "\n":
            out.append("\\n")
        elif ch == "\t":
            out.append("\\t")
        elif ch == "\r":
            out.append("\\r")
        elif ord(ch) < 0x20:
            out.append("\\u%04x" % ord(ch))
        else:
            out.append(ch)
    out.append('"')
    return "".join(out)


# ---------------------------------------------------------------------------
# doctor gate port (internal/codexconfig/doctor.go)
# ---------------------------------------------------------------------------

DOCTOR_OK = "ok"
DOCTOR_FAILED = "failed"
DOCTOR_SKIPPED = "skipped"


class DoctorResult:
    def __init__(self, status: str, summary: str = "", remediation: str = ""):
        self.status = status
        self.summary = summary
        self.remediation = remediation


def run_doctor_gate() -> DoctorResult:
    """Runs `codex --strict-config doctor --json`, gated on
    checks["config.load"].status ALONE — never overallStatus (which flaps
    "fail" for unrelated reasons, e.g. auth.credentials on a host not logged
    into Codex, per doctor.go's doc comment). codex not on PATH is
    DOCTOR_SKIPPED, not a failure — nothing to gate on a codex-less host."""
    codex_path = resolve_codex()
    if not codex_path:
        return DoctorResult(DOCTOR_SKIPPED, "codex not found")

    try:
        proc = subprocess.run(
            codex_argv(codex_path, "--strict-config", "doctor", "--json"),
            capture_output=True, timeout=30)
    except Exception as exc:
        raise RuntimeError(f"run {codex_path} --strict-config doctor --json: {exc}")

    out = proc.stdout
    if not out and proc.returncode != 0:
        raise RuntimeError(
            f"run {codex_path} --strict-config doctor --json: exit {proc.returncode}: {proc.stderr!r}")

    try:
        report = json.loads(out)
    except Exception as exc:
        raise RuntimeError(f"parse codex doctor --json output: {exc}")

    checks = report.get("checks") or {}
    check = checks.get("config.load")
    if check is None:
        raise RuntimeError('codex doctor --json output missing checks["config.load"]')
    if check.get("status") != "ok":
        return DoctorResult(DOCTOR_FAILED, check.get("summary", ""), check.get("remediation", ""))
    return DoctorResult(DOCTOR_OK, check.get("summary", ""))


def _write_gated(path: str, content: str, what: str) -> None:
    """Shared write-then-doctor-gate-then-rollback-on-failure sequence used
    by every config.toml writer below — mirrors WriteMCPServers/
    WriteOtelConfig/WriteHooks's identical tail in the Go package."""
    backup_path = backup(path)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8", newline="\n") as f:
        f.write(content)

    result = run_doctor_gate()
    if result.status == DOCTOR_FAILED:
        restore(backup_path, path)
        raise RuntimeError(
            f"codex config.toml {what} write rejected by doctor gate, rolled back: {result.summary}")


# ---------------------------------------------------------------------------
# MCP servers — WP-R1 ruling: direct-HTTP url form, SkipIfPresent
# ---------------------------------------------------------------------------

# Every Teamster MCP server, as Go's toolgrants.CodexServers declares them;
# grant_matrix_test.go fails if the two disagree.
CODEX_SERVERS = ("activity", "wms", "roster", "health", "mailbox")


def _mcp_server_section_name(server_id: str) -> str:
    return "mcp_servers." + server_id


def _mcp_server_literal_header(server_id: str) -> str:
    return f"[mcp_servers.{server_id}]"


def _render_remote_mcp_server(server_id: str, url: str) -> str:
    lines = [f"[mcp_servers.{server_id}]"]
    lines.append(f"url = {_quote_toml_string(url)}")
    # Verified fix for `codex exec`'s silent-cancel-without-a-TTY behavior
    # (CODEX-INSTALL.md "MCP servers"); applies to the URL-transport form
    # exactly like the hub's stdio form — approval mode is orthogonal to
    # transport.
    lines.append('default_tools_approval_mode = "approve"')
    return "\n".join(lines) + "\n"


def write_mcp_servers(config_path: str, hub_server: str) -> bool:
    """Upserts [mcp_servers.<id>] for every Teamster MCP server (CODEX_SERVERS,
    mirroring Go's toolgrants.CodexServers) as direct-HTTP url registrations
    pointed at hookd (http://<hub_server>/mcp/<id>). Returns True iff
    anything changed (config.toml was rewritten + doctor-gated)."""
    try:
        with open(config_path, encoding="utf-8") as f:
            content = f.read()
    except FileNotFoundError:
        content = ""

    changed = False
    for server_id in CODEX_SERVERS:
        url = f"http://{hub_server}/mcp/{server_id}"
        body = _render_remote_mcp_server(server_id, url)
        content, result = upsert_section(
            content, _mcp_server_section_name(server_id), body,
            _mcp_server_literal_header(server_id), SKIP_IF_PRESENT)
        if result["unmarked_collision"]:
            print(f"WARNING: [mcp_servers.{server_id}] already defined outside Teamster's "
                  f"markers — left untouched, not wired to the hub", file=sys.stderr)
        if result["changed"]:
            changed = True

    if changed:
        _write_gated(config_path, content, "mcp_servers")
    return changed


# ---------------------------------------------------------------------------
# OTEL — remote codex in scope (operator decision); inline-table form ONLY
# ---------------------------------------------------------------------------

def _render_otel(environment: str, endpoint: str) -> str:
    lines = ["[otel]"]
    lines.append(f"environment = {_quote_toml_string(environment)}")
    lines.append("log_user_prompt = false")
    lines.append('exporter = "none"')
    lines.append(
        "metrics_exporter = { otlp-http = { endpoint = %s, protocol = %s } }"
        % (_quote_toml_string(endpoint), _quote_toml_string("binary")))
    lines.append('trace_exporter = "none"')
    return "\n".join(lines) + "\n"


def write_otel_config(config_path: str, environment: str, endpoint: str) -> bool:
    """AlwaysUpsert (a stale prior write must be replaced every run, never
    preserved — codexconfig/otel.go's OtelSpec doc comment). literalHeader
    guard leaves an operator's own unmarked [otel] table untouched."""
    try:
        with open(config_path, encoding="utf-8") as f:
            content = f.read()
    except FileNotFoundError:
        content = ""

    body = _render_otel(environment, endpoint)
    content, result = upsert_section(content, "otel", body, "[otel]", ALWAYS_UPSERT)
    if result["unmarked_collision"]:
        print("WARNING: [otel] already defined outside Teamster's markers — "
              "left untouched, OTEL export is NOT configured on this remote", file=sys.stderr)
        return False
    if not result["changed"]:
        return False

    _write_gated(config_path, content, "[otel]")
    return True


# ---------------------------------------------------------------------------
# hooktrust port (internal/codexconfig/hooktrust.go) — BYTE-VERIFIED against
# the Go implementation in test_remote_codex_setup.py, not just structurally
# ported. See hooktrust.go's own doc comment for the full derivation and the
# codex-rs source references (rust-v0.137.0, hooks/src/engine/discovery.rs +
# config/src/fingerprint.rs).
# ---------------------------------------------------------------------------

_HOOK_EVENT_SNAKE = {
    "PreToolUse": "pre_tool_use",
    "PermissionRequest": "permission_request",
    "PostToolUse": "post_tool_use",
    "PreCompact": "pre_compact",
    "PostCompact": "post_compact",
    "SessionStart": "session_start",
    "UserPromptSubmit": "user_prompt_submit",
    "SubagentStart": "subagent_start",
    "SubagentStop": "subagent_stop",
    "Stop": "stop",
}


def hook_event_snake(event: str) -> str:
    try:
        return _HOOK_EVENT_SNAKE[event]
    except KeyError:
        raise ValueError(f"codexconfig: unknown hook event {event!r}")


def trusted_hash(event: str, matcher: str, command: str, timeout_sec: int) -> str:
    """Computes the sha256 trust hash Codex derives for one hook handler —
    see hooktrust.go's TrustedHash doc comment for the full derivation this
    ports byte-for-byte: a single-handler NormalizedHookIdentity, JSON keys
    in alphabetical order (event_name, hooks, matcher — matcher omitted
    when empty), each handler serialized as
    {"async":false,"command":...,"timeout":...,"type":"command"} (also
    alphabetical), compact (no spaces), no HTML-escaping, no trailing
    newline, then sha256'd and hex-encoded with a "sha256:" prefix.
    timeout is normalized to 600 if 0, then clamped to >= 1. `command` is the
    EFFECTIVE command (commandWindows on Windows), which codex substitutes
    before hashing; matches codex 0.174.0 (probe P4). write_hooks prefers the
    key and hash that `codex app-server` hooks/list reports and uses this as
    the fallback."""
    import hashlib

    snake = hook_event_snake(event)

    timeout = timeout_sec
    if timeout == 0:
        timeout = 600
    if timeout < 1:
        timeout = 1

    handler = {
        "async": False,
        "command": command,
        "timeout": timeout,
        "type": "command",
    }
    identity = {"event_name": snake, "hooks": [handler]}
    if matcher != "":
        identity["matcher"] = matcher

    encoded = json.dumps(identity, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    digest = hashlib.sha256(encoded.encode("utf-8")).hexdigest()
    return "sha256:" + digest


def hook_state_key(config_path: str, event: str, group_index: int, handler_index: int) -> str:
    """Builds the [hooks.state."..."] table name — the absolute config path
    embedded verbatim (never canonicalized/symlink-resolved), matching
    HookStateKey exactly. config_path must be the FINAL install-time path."""
    snake = hook_event_snake(event)
    return f"{config_path}:{snake}:{group_index}:{handler_index}"


DEFAULT_HOOK_TIMEOUT_SEC = 10


def _is_windows() -> bool:
    return os.name == "nt"


def _render_hook_registration(event: str, matcher: str, command: str, timeout_sec: int,
                              command_windows: str = "") -> str:
    lines = [f"[[hooks.{event}]]"]
    if matcher:
        lines.append(f"matcher = {_quote_toml_string(matcher)}")
    lines.append(f"[[hooks.{event}.hooks]]")
    lines.append('type = "command"')
    lines.append(f"command = {_quote_toml_string(command)}")
    if command_windows:
        lines.append(f"commandWindows = {_quote_toml_string(command_windows)}")
    lines.append(f"timeout = {timeout_sec}")
    return "\n".join(lines) + "\n"


def effective_command(spec) -> str:
    """The command codex runs on THIS host: commandWindows replaces command
    on Windows (codex substitutes it before hashing, so the trust hash covers
    the effective command only)."""
    if _is_windows() and spec.get("command_windows"):
        return spec["command_windows"]
    return spec["command"]


def _join_command(parts) -> str:
    if _is_windows():
        return subprocess.list2cmdline(list(parts))
    return " ".join(shlex.quote(p) for p in parts)


def teamster_hook_specs(teamster_dir: str, python: str = "", windows_launcher: str = "",
                         timeout_sec: int = DEFAULT_HOOK_TIMEOUT_SEC):
    """Builds the five hooks Teamster registers on a remote — SessionStart,
    PreToolUse, PostToolUse, UserPromptSubmit, Stop — pointed at codex-hook.py.

    The command is `<python> <teamster_dir>/lib/hook/codex-hook.py` with no
    env prefix: the hub URL and host come from <basedir>/etc/teamster-remote.json,
    which remote-setup.sh writes before this runs. codex's hook TOML has no
    `env` field, and at 0.159.3 codex runs a hook through the session shell
    (`$SHELL -c` on POSIX; `pwsh -NoProfile -Command` on Windows, observed live
    at 0.174.0), so nothing here may rely on `/usr/bin/env` or `VAR=value`
    prefixes.

    On Windows `commandWindows` is the unquoted absolute path of the
    `codex-hook.cmd` launcher in a space-free directory: the one form that
    fires under pwsh, powershell and cmd alike (probe P3/P3-live). Quoted
    program tokens fail under PowerShell and `& '...'` fails under cmd, so
    neither is used. A non-space-free launcher directory warns.
    """
    python = python or sys.executable or "python3"
    hook_path = os.path.join(teamster_dir, "lib", "hook", "codex-hook.py")
    command = _join_command([python, hook_path])

    command_windows = ""
    if windows_launcher:
        command_windows = windows_launcher
    elif _is_windows():
        command_windows = ntpath.join(teamster_dir, "bin", "codex-hook.cmd")
    if command_windows and any(c.isspace() for c in command_windows):
        print(f"WARNING: the Windows hook launcher path contains whitespace "
              f"({command_windows!r}); codex hooks need an unquoted path, so this "
              f"hook will not fire. Install Teamster under a space-free directory.",
              file=sys.stderr)

    specs = [
        {"event": event, "matcher": ".*", "command": command,
         "command_windows": command_windows, "timeout_sec": timeout_sec}
        for event in ("SessionStart", "PreToolUse", "PostToolUse")
    ]
    # Not tool events: no matcher (mirrors the hub's TeamsterHookSpecs).
    specs += [
        {"event": event, "matcher": "", "command": command,
         "command_windows": command_windows, "timeout_sec": timeout_sec}
        for event in ("UserPromptSubmit", "Stop")
    ]
    return specs


# ---------------------------------------------------------------------------
# codex resolution + `codex app-server` hooks/list (P4: ask codex for the
# trust key and hash instead of re-deriving them)
# ---------------------------------------------------------------------------

def _release_sort_key(name: str):
    return [(0, int(p)) if p.isdigit() else (1, p) for p in re.split(r"[.\-]", name)]


def _standalone_codex_candidates():
    if not _is_windows():
        return []
    codex_home = os.environ.get("CODEX_HOME") or os.path.join(os.path.expanduser("~"), ".codex")
    bins = [os.path.join(codex_home, "packages", "standalone", "current", "bin")]
    releases = os.path.join(codex_home, "packages", "standalone", "releases")
    try:
        for name in sorted(os.listdir(releases), key=_release_sort_key, reverse=True):
            bins.append(os.path.join(releases, name, "bin"))
    except OSError:
        pass
    return [os.path.join(b, "codex.exe") for b in bins]


def resolve_codex() -> str:
    """Absolute path of the codex executable, or "". On Windows the
    standalone install's real bin directory is tried before PATH because the
    PATH entry is a junction that sshd sessions cannot traverse."""
    for candidate in _standalone_codex_candidates():
        if os.path.isfile(candidate):
            return candidate
    return shutil.which("codex") or ""


def codex_argv(codex_path: str, *args: str):
    """argv for running codex_path. An npm `codex.cmd` shim cannot be
    executed directly by subprocess, so it goes through cmd /c."""
    if _is_windows() and os.path.splitext(codex_path)[1].lower() in (".cmd", ".bat"):
        return [os.environ.get("COMSPEC") or "cmd.exe", "/c", codex_path, *args]
    return [codex_path, *args]


def hooks_list(codex_path: str, timeout: float = 30.0):
    """Returns the user-source hook entries from `codex app-server`'s
    hooks/list (each has key, eventName, command, currentHash, trustStatus),
    or None when codex cannot answer (missing, old, hung)."""
    try:
        proc = subprocess.Popen(
            codex_argv(codex_path, "app-server"),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    except OSError:
        return None

    lines = queue.Queue()

    def pump():
        for raw in iter(proc.stdout.readline, b""):
            lines.put(raw)
        lines.put(None)

    threading.Thread(target=pump, daemon=True).start()

    def send(obj):
        proc.stdin.write((json.dumps(obj) + "\n").encode("utf-8"))
        proc.stdin.flush()

    def wait_for(msg_id, deadline):
        while True:
            left = deadline - time.time()
            if left <= 0:
                return None
            try:
                raw = lines.get(timeout=left)
            except queue.Empty:
                return None
            if raw is None:
                return None
            try:
                obj = json.loads(raw.decode("utf-8", "replace"))
            except ValueError:
                continue
            if isinstance(obj, dict) and obj.get("id") == msg_id:
                return obj

    deadline = time.time() + timeout
    try:
        send({"id": 1, "method": "initialize",
              "params": {"clientInfo": {"name": "teamster-remote-codex-setup", "version": "1"}}})
        if wait_for(1, deadline) is None:
            return None
        send({"method": "initialized"})
        send({"id": 2, "method": "hooks/list", "params": {}})
        resp = wait_for(2, deadline)
    except (OSError, ValueError):
        return None
    finally:
        for step in (lambda: proc.stdin.close(), proc.terminate,
                     lambda: proc.wait(timeout=5), lambda: proc.stdout.close()):
            try:
                step()
            except Exception:
                pass
        try:
            proc.kill()
        except Exception:
            pass

    if not resp or not isinstance(resp.get("result"), dict):
        return None
    entries = []
    for group in resp["result"].get("data") or []:
        for hook in group.get("hooks") or []:
            if hook.get("source") == "user":
                entries.append(hook)
    return entries


def _match_listed_hooks(specs, entries):
    """Maps each spec index to the (key, currentHash, trustStatus) codex
    reports for its handler, matched on event and effective command."""
    snake_to_spec = {}
    for i, spec in enumerate(specs):
        snake_to_spec.setdefault(hook_event_snake(spec["event"]), []).append(i)
    matched = {}
    for entry in entries:
        key = entry.get("key", "")
        parts = key.rsplit(":", 3)
        if len(parts) != 4:
            continue
        for i in snake_to_spec.get(parts[1], []):
            if i not in matched and entry.get("command") == effective_command(specs[i]):
                matched[i] = (key, entry.get("currentHash", ""), entry.get("trustStatus", ""))
                break
    return matched


def _render_hook_state(entries_by_spec, specs, config_path):
    body = ["[hooks.state]", ""]
    for i, spec in enumerate(specs):
        if i in entries_by_spec:
            key, h = entries_by_spec[i][0], entries_by_spec[i][1]
        else:
            key = hook_state_key(config_path, spec["event"], 0, 0)
            h = trusted_hash(spec["event"], spec["matcher"], effective_command(spec), spec["timeout_sec"])
        body.append(f"[hooks.state.{_quote_toml_string(key)}]")
        body.append(f"trusted_hash = {_quote_toml_string(h)}")
        body.append("")
    return "\n".join(body)


def write_hooks(config_path: str, specs, codex_path: str = "") -> bool:
    """Upserts hook registrations AND their trust-state blocks, both
    AlwaysUpsert (Codex silently invalidates trust the instant a hook
    definition changes, so re-deriving + re-writing both every run is what
    makes an upgrade self-heal instead of leaving hooks silently inert).

    Registrations are written first with trust state from the local hash
    port. When codex_path is given, `codex app-server` hooks/list then supplies
    the real key and hash for each handler (the key embeds the config path
    exactly as codex spells it, and the group index is whatever codex
    assigned after any operator-authored hooks), and the state block is
    rewritten from those. A handler codex does not report keeps the port's
    value; any handler still untrusted afterwards is reported on stderr."""
    try:
        with open(config_path, encoding="utf-8") as f:
            content = f.read()
    except FileNotFoundError:
        content = ""

    hooks_body = []
    for spec in specs:
        hooks_body.append(_render_hook_registration(
            spec["event"], spec["matcher"], spec["command"], spec["timeout_sec"],
            spec.get("command_windows", "")))
        hooks_body.append("")

    content, hooks_result = upsert_section(content, "hooks", "\n".join(hooks_body), "", ALWAYS_UPSERT)
    content, state_result = upsert_section(
        content, "hooks-state", _render_hook_state({}, specs, config_path), "", ALWAYS_UPSERT)

    wrote = False
    if hooks_result["changed"] or state_result["changed"]:
        _write_gated(config_path, content, "hooks")
        wrote = True

    if not codex_path:
        return wrote

    entries = hooks_list(codex_path)
    if entries is None:
        print("WARNING: could not read hook trust from `codex app-server` hooks/list; "
              "using the locally computed hashes", file=sys.stderr)
        return wrote
    matched = _match_listed_hooks(specs, entries)
    if len(matched) != len(specs):
        print(f"WARNING: codex lists {len(matched)} of {len(specs)} Teamster hooks; "
              f"the rest keep locally computed trust hashes", file=sys.stderr)

    state_body = _render_hook_state(matched, specs, config_path)
    content, state_result = upsert_section(content, "hooks-state", state_body, "", ALWAYS_UPSERT)
    if matched and state_body != _render_hook_state({}, specs, config_path):
        _write_gated(config_path, content, "hooks trust")
        wrote = True
        entries = hooks_list(codex_path) or entries
        matched = _match_listed_hooks(specs, entries)

    untrusted = [specs[i]["event"] for i, m in matched.items() if m[2] != "trusted"]
    if untrusted:
        print(f"WARNING: codex reports these Teamster hooks as not trusted: "
              f"{', '.join(untrusted)}", file=sys.stderr)
    return wrote


# ---------------------------------------------------------------------------
# Skills — full remove-then-copy per directory (skills.go's InstallSkills)
# ---------------------------------------------------------------------------

def _remove_all(path: str) -> None:
    """Mirrors Go's os.RemoveAll: removes path whether it's a symlink, a
    plain file, or a directory tree; a no-op if it doesn't exist."""
    if os.path.islink(path) or os.path.isfile(path):
        os.remove(path)
    elif os.path.isdir(path):
        shutil.rmtree(path)


def install_skills(src_skills_dir: str, codex_home: str):
    """Copies each skill directory under src_skills_dir into
    <codex_home>/skills/<name>/, overwriting any previous Teamster-owned
    copy — no marker merge, skills are pure generated content (no
    operator-hand-edit case worth preserving), matches InstallSkills."""
    dest_root = os.path.join(codex_home, "skills")
    os.makedirs(dest_root, exist_ok=True)

    installed = []
    for name in sorted(os.listdir(src_skills_dir)):
        src = os.path.join(src_skills_dir, name)
        if not os.path.isdir(src):
            continue
        dst = os.path.join(dest_root, name)
        _remove_all(dst)
        shutil.copytree(src, dst, symlinks=True)
        installed.append(name)
    return installed


# ---------------------------------------------------------------------------
# AGENTS.md merge — reads the SAME shared data file the Go installer reads
# (LESSONS.md §1: single-sourced, never a second copy of this text).
# ---------------------------------------------------------------------------

CODEX_AGENTS_MARKER = "## Getting Started with Teamster (Codex)"
AGENTS_BEGIN = "<!-- teamster:begin agents-protocol -->"
AGENTS_END = "<!-- teamster:end agents-protocol -->"
_AGENTS_BLOCK_RE = re.compile(
    r"\n?" + re.escape(AGENTS_BEGIN) + r".*?" + re.escape(AGENTS_END) + r"\n?", re.DOTALL)


def _read_text_bom_aware(path: str):
    """Reads a text file as bytes and decodes it by BOM: UTF-16 LE/BE (what
    Windows PowerShell 5.1's `>` / Out-File write), UTF-8 with BOM, else
    UTF-8. Returns (text, (codec, bom, newline)) with LF-normalised text; the
    triple (including the dominant line ending) is what _write_text_encoded
    needs to round-trip the file. Raises
    UnicodeDecodeError for anything else (e.g. cp1252) so the caller can warn
    and leave the file alone."""
    with open(path, "rb") as f:
        raw = f.read()
    for bom, codec in ((b"\xff\xfe", "utf-16-le"), (b"\xfe\xff", "utf-16-be"),
                       (b"\xef\xbb\xbf", "utf-8")):
        if raw.startswith(bom):
            raw = raw[len(bom):]
            break
    else:
        bom, codec = b"", "utf-8"
    text = raw.decode(codec)
    crlf = text.count("\r\n")
    lone_lf = text.count("\n") - crlf
    newline = "\r\n" if crlf > lone_lf else "\n"
    return text.replace("\r\n", "\n").replace("\r", "\n"), (codec, bom, newline)


def _write_text_encoded(path: str, content: str, enc) -> None:
    """Writes LF text back in the encoding (and BOM) the file was read in, so
    merging never silently re-encodes an operator-owned file: their editor or
    shell keeps working with it, and the only change is Teamster's block. The
    dominant line ending (CRLF vs LF) is kept too."""
    codec, bom, newline = enc
    with open(path, "wb") as f:
        f.write(bom + content.replace("\n", newline).encode(codec))


def _warn_not_utf8(path: str) -> None:
    print(f"WARNING: {path} is not UTF-8 or a BOM-marked Unicode file (Codex cannot "
          f"read it either); Teamster section not merged. Re-save it as UTF-8 and re-run setup", file=sys.stderr)


AGENTS_OK = "ok"
AGENTS_SKIPPED_NOT_UTF8 = "skipped-not-utf8"


def merge_codex_agents_md(teamster_dir: str, codex_home: str) -> str:
    protocol_path = os.path.join(teamster_dir, "lib", "codex-plugin", "agents-protocol.md")
    with open(protocol_path, encoding="utf-8") as f:
        protocol = f.read()

    target = os.path.join(codex_home, "AGENTS.md")
    override_path = os.path.join(codex_home, "AGENTS.override.md")
    using_override = False
    if os.path.exists(override_path):
        target = override_path
        using_override = True

    existing = ""
    encoding = ("utf-8", b"", "\n")
    if os.path.exists(target):
        try:
            existing, encoding = _read_text_bom_aware(target)
        except UnicodeDecodeError:
            _warn_not_utf8(target)
            return AGENTS_SKIPPED_NOT_UTF8
    was_utf16 = encoding[0].startswith("utf-16")
    if was_utf16:
        # Codex silently ignores a UTF-16 AGENTS.md, so merging into it in
        # place would leave the protocol invisible. UTF-8 with BOM is read by
        # Codex and still decoded correctly by Windows PowerShell 5.1.
        encoding = ("utf-8", b"\xef\xbb\xbf", encoding[2])

    block = AGENTS_BEGIN + "\n" + protocol.rstrip("\n") + "\n" + AGENTS_END + "\n"
    if _AGENTS_BLOCK_RE.search(existing):
        content = _AGENTS_BLOCK_RE.sub(lambda m: ("\n" if m.group(0).startswith("\n") else "") + block,
                                       existing, count=1)
    elif protocol and protocol in existing:
        content = existing.replace(protocol, block, 1)
    elif CODEX_AGENTS_MARKER in existing:
        print(f"WARNING: {target} has a Teamster section from an older kit; left unchanged. "
              f"To update it, delete that section and re-run setup", file=sys.stderr)
        return AGENTS_OK
    else:
        content = existing.rstrip("\n") + "\n" if existing else ""
        content += block
    if content == existing and not was_utf16:
        return AGENTS_OK

    if using_override:
        print(f"Note: {override_path} exists and fully overrides AGENTS.md on this "
              f"Codex install -- merging Teamster's protocol there instead so it "
              f"actually takes effect.")

    os.makedirs(os.path.dirname(target), exist_ok=True)
    backup_path = backup(target)
    _write_text_encoded(target, content, encoding)
    if was_utf16:
        print(f"NOTE: {target} was UTF-16, which Codex cannot read; converted to "
              f"UTF-8 (previous copy: {backup_path})")
    return AGENTS_OK


# ---------------------------------------------------------------------------
# CODEX_HOME resolution — mirrors DefaultConfigPath (codexconfig/mcpserver.go)
# ---------------------------------------------------------------------------

def default_config_path(home: str) -> str:
    codex_home = os.environ.get("CODEX_HOME", "")
    if codex_home:
        return os.path.join(codex_home, "config.toml")
    return os.path.join(home, ".codex", "config.toml")


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def uninstall_config(config_path: str) -> bool:
    """Removes only Teamster's marker-bounded blocks from config.toml
    (MCP servers, otel, hooks and their trust state), doctor-gated. True iff
    anything was removed."""
    try:
        with open(config_path, encoding="utf-8") as f:
            content = f.read()
    except FileNotFoundError:
        return False
    names = [_mcp_server_section_name(sid) for sid in CODEX_SERVERS] + ["otel", "hooks", "hooks-state"]
    updated = content
    for name in names:
        updated = remove_section(updated, name)
    if updated == content:
        return False
    _write_gated(config_path, updated, "uninstall")
    return True


def uninstall_skills(src_skills_dir: str, codex_home: str):
    """Removes the skill directories install_skills copied, by the names in
    the staged source tree."""
    removed = []
    for name in sorted(os.listdir(src_skills_dir)):
        if not os.path.isdir(os.path.join(src_skills_dir, name)):
            continue
        dst = os.path.join(codex_home, "skills", name)
        if os.path.lexists(dst):
            _remove_all(dst)
            removed.append(name)
    return removed


def unmerge_codex_agents_md(teamster_dir: str, codex_home: str) -> str:
    """Removes the block merge_codex_agents_md wrote, from whichever of
    AGENTS.override.md / AGENTS.md carries it: by its begin/end delimiters,
    or for a legacy install by the exact text of the staged
    agents-protocol.md. Returns "removed", or "partial" (with a warning) when
    a Teamster section is still present afterwards."""
    protocol_path = os.path.join(teamster_dir, "lib", "codex-plugin", "agents-protocol.md")
    try:
        with open(protocol_path, encoding="utf-8") as f:
            protocol = f.read()
    except FileNotFoundError:
        protocol = ""
    status = "removed"
    for name in ("AGENTS.override.md", "AGENTS.md"):
        target = os.path.join(codex_home, name)
        try:
            existing, encoding = _read_text_bom_aware(target)
        except FileNotFoundError:
            continue
        except UnicodeDecodeError:
            _warn_not_utf8(target)
            status = "partial"
            continue
        updated = _AGENTS_BLOCK_RE.sub("\n", existing)
        if updated == existing and protocol and protocol in existing:
            updated = existing.replace(protocol, "")
        if updated != existing:
            backup(target)
            _write_text_encoded(target, updated, encoding)
        if CODEX_AGENTS_MARKER in updated:
            print(f"WARNING: {target} still contains the Teamster section "
                  f"'{CODEX_AGENTS_MARKER}'; its text differs from the staged copy, "
                  f"so remove that section by hand", file=sys.stderr)
            status = "partial"
    return status


WINDOWS_CODEX_FLOOR = (0, 174, 0)
EXIT_CODEX_REFUSED = 3


def parse_codex_version(text: str):
    """(major, minor, patch) from `codex --version` output, or None."""
    for field in reversed(text.split()):
        m = re.match(r"v?(\d+)\.(\d+)\.(\d+)", field)
        if m:
            return tuple(int(g) for g in m.groups())
    return None


def windows_floor_error(version_text: str) -> str:
    """Why this codex is refused on Windows, or "" when it is acceptable."""
    floor = ".".join(str(n) for n in WINDOWS_CODEX_FLOOR)
    parsed = parse_codex_version(version_text)
    if parsed is None:
        return (f"cannot read the codex version (got {version_text.strip()!r}); "
                f"Windows requires codex >= {floor}. Run `codex --version` in this account: "
                f"if it shows {floor} or newer, re-run; otherwise upgrade Codex "
                f"(or install with Codex skipped)")
    if parsed < WINDOWS_CODEX_FLOOR:
        return (f"codex {'.'.join(str(n) for n in parsed)} is older than the Windows "
                f"floor {floor}; upgrade codex and re-run")
    return ""


def main() -> int:
    parser = argparse.ArgumentParser(
        description="remote-codex-setup: wire Codex CLI config on a Teamster remote")
    parser.add_argument("--server", required=True, help="hub address host:port")
    parser.add_argument("--teamster-dir", default=os.environ.get("TEAMSTER_BASEDIR") or os.path.join(os.path.expanduser("~"), "teamster"))
    parser.add_argument("--codex-mode", choices=("auto", "install", "none"), default="auto")
    parser.add_argument("--otel-codex-port", type=int, default=0)
    parser.add_argument("--otel-environment", default="production")
    parser.add_argument("--host", default="",
                        help="accepted for compatibility; the hook reads host and hub URL "
                             "from <basedir>/etc/teamster-remote.json")
    parser.add_argument("--python3", dest="python3", default="",
                        help="absolute interpreter for the hook command (default: this interpreter)")
    parser.add_argument("--check-only", action="store_true",
                        help="resolve codex and apply the version floor, write nothing")
    parser.add_argument("--uninstall", action="store_true",
                        help="remove Teamster's Codex config blocks, AGENTS.md text and skills")
    parser.add_argument("--hook-launcher-windows", default="",
                        help="absolute path of codex-hook.cmd (default on Windows: <teamster-dir>\\bin\\codex-hook.cmd)")
    args = parser.parse_args()

    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(errors="replace")
        except (AttributeError, ValueError):
            pass

    if args.uninstall:
        home = os.path.expanduser("~")
        config_path = default_config_path(home)
        codex_home = os.path.dirname(config_path)
        try:
            uninstall_config(config_path)
            skills_src = os.path.join(args.teamster_dir, "lib", "codex-plugin", "skills")
            if os.path.isdir(skills_src):
                uninstall_skills(skills_src, codex_home)
            else:
                print(f"WARNING: {skills_src} not found — Codex skills left in place", file=sys.stderr)
            agents_status = unmerge_codex_agents_md(args.teamster_dir, codex_home)
        except Exception as exc:
            print(f"ERROR: Codex uninstall failed: {exc}", file=sys.stderr)
            return 1
        print(f"CODEX_STATUS={agents_status}")
        return 0

    if args.codex_mode == "none":
        print("Codex wiring skipped (--codex-mode=none)")
        print("CODEX_STATUS=skipped")
        return 0

    codex_path = resolve_codex()
    if not codex_path:
        if args.codex_mode == "install":
            print("ERROR: --codex-mode=install requires codex on PATH, but it was not found",
                  file=sys.stderr)
            return 1
        print("codex not detected on PATH — skipping Codex wiring (auto-detect)")
        print("CODEX_STATUS=skipped")
        return 0

    version = "unknown"
    version_text = ""
    try:
        out = subprocess.run(codex_argv(codex_path, "--version"), capture_output=True, timeout=10)
        version_text = out.stdout.decode("utf-8", "replace")
        if not version_text.strip():
            version_text = out.stderr.decode("utf-8", "replace")
        fields = version_text.split()
        if fields:
            version = fields[-1]
    except Exception:
        pass

    if _is_windows():
        reason = windows_floor_error(version_text)
        if reason:
            print(f"FLOOR: {reason}", file=sys.stderr)
            print("CODEX_STATUS=refused")
            return EXIT_CODEX_REFUSED

    if args.check_only:
        print(f"Codex {version} would be wired")
        print("CODEX_STATUS=wired")
        return 0

    home = os.path.expanduser("~")
    config_path = default_config_path(home)
    codex_home = os.path.dirname(config_path)
    teamster_dir = args.teamster_dir

    try:
        write_mcp_servers(config_path, args.server)

        if args.otel_codex_port:
            endpoint = f"http://{args.server.split(':')[0]}:{args.otel_codex_port}/"
            write_otel_config(config_path, args.otel_environment, endpoint)

        skills_src = os.path.join(teamster_dir, "lib", "codex-plugin", "skills")
        if os.path.isdir(skills_src):
            install_skills(skills_src, codex_home)
        else:
            print(f"WARNING: {skills_src} not found — skipping Codex skills install", file=sys.stderr)

        agents_status = merge_codex_agents_md(teamster_dir, codex_home)

        specs = teamster_hook_specs(teamster_dir, args.python3, args.hook_launcher_windows)
        write_hooks(config_path, specs, codex_path)
    except Exception as exc:
        print(f"ERROR: Codex wiring failed: {exc}", file=sys.stderr)
        return 1

    print(f"Codex wiring complete (codex {version})")
    if agents_status == AGENTS_SKIPPED_NOT_UTF8:
        print("WARNING: AGENTS.md was NOT merged (it is not UTF-8, so Codex cannot read it "
              "either); Codex will not see Teamster's protocol until you re-save it as UTF-8 "
              "and re-run setup")
        print(f"CODEX_AGENTS_MD={AGENTS_SKIPPED_NOT_UTF8}")
    print("CODEX_STATUS=wired")
    return 0


if __name__ == "__main__":
    sys.exit(main())
