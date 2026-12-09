#!/usr/bin/env python3
"""Codex CLI hook client (Python). Reads a Codex hook event from stdin,
enriches with host identity, POSTs to the hub's hookd. Fire-and-forget.

Sibling of teamster.py (the Claude Code hook client) — imports its
redaction and error-logging helpers directly rather than re-implementing
them a third time (Go already has its own copy in internal/redact; this
file is Python's second copy of that logic, not a third). Deliberately
thinner than teamster.py's own main(): Codex v1 is solo-only (no Agent
Teams), so there is no dedup-file or session-mode-marker logic to port,
and no macOS agentName-from-transcript derivation (macOS is a remote client
only, and Codex has no teammate identity to derive). The same script runs
on the hub and on remote hosts; remote installs are covered in
docs/specs/REMOTE-INSTALL.md.

Design note: an earlier Go prototype of this client (cmd/codex-hook) was
superseded by operator directive — client-side hook code should be Python
wherever possible, avoiding a Go toolchain requirement on any host that
runs Codex, the same reasoning that keeps teamster.py itself in Python
for remote installs. The payload-mapping logic below is a direct port of
that prototype; only the language changed.

Registered via codexconfig.TeamsterHookSpecs (src/internal/codexconfig)
for SessionStart/PreToolUse/PostToolUse/UserPromptSubmit/Stop, alongside the matching
[hooks.state] trust blocks the installer writes — a hook with no trust
entry is silently never invoked, not an error this script can detect.

This client must NEVER:
  - write ~/.claude/current-session-id or any file the Claude-Code-specific
    WMS-attribution fallback reads (WP1's fail-safe requirement: a Codex
    process writing that file would silently steal attribution from a
    concurrent Claude Code session on the same host).
  - compute or write token cost — that's codex-scraper's job (WP3), which
    reads the rollout JSONL, the only channel that carries real per-turn
    token counts.

Reliability contract (non-negotiable, matches teamster.py and the Go hook
client): exit 0 in every case, including an unexpected exception — hooks
run synchronously, so a hung or crashing hook stalls every `codex`
invocation on the host. 2-second HTTP timeout. Every error is logged to
<basedir>/var/hook-errors.log (the same file teamster.py logs to) and
swallowed, never surfaced to Codex.

Hook output (verified on Codex 0.159.3 and 0.167.0): hookd's JSON response
is read (4 KiB cap) and echoed back to Codex on exactly two events:
  - PostToolUse: a non-empty `additionalContext` is printed as
    {"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":...}},
    which Codex puts in the model's context at the next tool boundary.
  - Stop: `decision == "block"` is printed as {"decision":"block","reason":...},
    which makes Codex continue the turn with the reason as a new prompt.
Every other event prints nothing. PreToolUse and UserPromptSubmit injection
is schema-documented only, so it is deliberately not echoed. See "Hook
output" in docs/specs/CODEX-INSTALL.md.
"""
from __future__ import annotations
import json
import os
import socket
import sys
import urllib.error
import urllib.request

# teamster.py lives alongside this file in the installed lib/hook/
# directory (both are copied there by the installer) — Python auto-adds a
# script's own directory to sys.path[0] when run directly, so this import
# resolves without any path manipulation, exactly like importing a
# same-directory module normally would.
from teamster import (_basedir, _log_error, _redact_event,  # noqa: E402
                      _remote_config, _remote_str)


def _hookd_port_from_yaml(path):
    """Extract hookd.port from <basedir>/etc/teamster.yaml without a YAML
    parser — this client stays pure stdlib, and PyYAML is a third-party
    dependency neither this file nor teamster.py may take on. Only
    understands the one shape this field needs: a top-level, unindented
    `hookd:` mapping containing an indented `port: N` line — matching what
    gopkg.in/yaml.v3's default marshaling of FileConfig
    (src/internal/config/yaml.go) actually produces (the file is written by
    cmd/teamster-install/yaml_config.go's yaml.Marshal call, not a static
    template, so this is the real on-disk shape, not a guess). Returns 0
    ("not found" / "use the default") on a missing file, an unexpected
    shape, or a non-integer value — never raises.
    """
    try:
        with open(path) as f:
            lines = f.readlines()
    except OSError:
        return 0
    in_hookd = False
    for raw_line in lines:
        line = raw_line.rstrip("\n")
        if not line.strip():
            continue
        indented = line[0] in (" ", "\t")
        key = line.strip()
        if not indented:
            in_hookd = key.split(":", 1)[0].strip() == "hookd"
            continue
        if in_hookd and key.startswith("port:"):
            try:
                return int(key.split(":", 1)[1].strip())
            except ValueError:
                return 0
    return 0


def _resolve_host_and_url():
    """Mirror the minimal subset of internal/config.Config this client
    needs (Host, HookServerURL), by hand — pure stdlib, so it cannot
    literally call config.LoadFile()'s gopkg.in/yaml.v3 parser. Precedence
    matches Go's Default()-then-Load(): compute the hub-local defaults
    (hostname + the hardcoded 9125 hookd port, exactly like
    internal/config.Default()), overlay <basedir>/etc/teamster.yaml's
    hookd.port if present, then let TEAMSTER_HOST/TEAMSTER_HOOK_SERVER_URL
    env vars win outright if set (yaml < env, same precedence Go's Load()
    documents).

    Host intentionally does NOT split at the first dot the way this
    file's own TEAMSTER_HOST-absent fallback for a REMOTE client would
    (see teamster.py, whose fallback is a short hostname for noisy FQDNs) —
    it matches internal/hook.getHostID()'s convention (the full
    os.Hostname()) instead. This script runs on the hub and on remote
    hosts alike, and Codex sessions should be labeled the same way a
    Claude Code session on the same host already is.

    This matters specifically because Codex hook handlers have no `env`
    field in config.toml (checked codex-rs's HookHandlerConfig struct) —
    unlike Claude Code hooks/MCP servers, there is no way to inject
    TEAMSTER_HOOK_SERVER_URL for this one process the way the installer
    already does for wms-mcp/activity-mcp. Falling through to env-only
    (teamster.py's own convention, fine for remotes whose settings.json DOES
    carry an env block) would leave this client silently non-functional on
    a plain `codex exec` unless the operator happened to export these vars
    in whatever shell launched codex.
    """
    hostname = socket.gethostname()
    remote = _remote_config()
    host = os.environ.get("TEAMSTER_HOST") or _remote_str(remote, "host") or hostname

    port = 9125
    yaml_path = os.path.join(_basedir(), "etc", "teamster.yaml")
    yaml_port = _hookd_port_from_yaml(yaml_path)
    if yaml_port:
        port = yaml_port

    url = (os.environ.get("TEAMSTER_HOOK_SERVER_URL")
           or _remote_str(remote, "hub_url")
           or f"http://{hostname}:{port}/event")
    return host, url


_MAX_RESPONSE = 4096


def _compact(obj):
    """Compact JSON matching Go's json.Marshal (sorted keys, HTML and
    U+2028/U+2029 escaped), so Codex sees the same bytes Claude Code does."""
    s = json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    for ch, esc in (("<", "\\u003c"), (">", "\\u003e"), ("&", "\\u0026"),
                    ("\u2028", "\\u2028"), ("\u2029", "\\u2029")):
        s = s.replace(ch, esc)
    return s


def _hook_output(event_name, reply):
    """Map hookd's JSON response to the stdout Codex consumes, or "" for
    nothing. Never raises: a malformed or oversized reply is just no output."""
    try:
        resp = json.loads(reply)
    except Exception:
        return ""
    if not isinstance(resp, dict):
        return ""
    if event_name == "PostToolUse":
        ctx = resp.get("additionalContext")
        if isinstance(ctx, str) and ctx:
            return _compact({"hookSpecificOutput": {
                "hookEventName": "PostToolUse", "additionalContext": ctx}})
    elif event_name == "Stop":
        reason = resp.get("reason")
        if resp.get("decision") == "block" and isinstance(reason, str) and reason:
            return _compact({"decision": "block", "reason": reason})
    return ""


def main():
    host, url = _resolve_host_and_url()

    try:
        if sys.stdin is None:
            return
        raw = sys.stdin.buffer.read().decode("utf-8", errors="replace")
        if not raw.strip():
            return
        event = json.loads(raw)
    except Exception as e:
        _log_error(host, url, type(e).__name__, str(e))
        return

    event.setdefault("_host", host)
    event["_runtime"] = "codex"
    # Capability marker: hookd only answers a Stop with decision:block when the
    # client declares it honours one.
    if event.get("hook_event_name") == "Stop":
        event["_stop_block"] = 1

    # Codex sends "model" on every hook event already (unlike Claude Code,
    # whose payload carries no model field at all) — just copy it over,
    # no settings.json lookup needed the way teamster.py's getModel() does.
    model = event.get("model")
    if model and not event.get("_model"):
        event["_model"] = model

    # Mask any credential inlined in a shell command before it ever leaves
    # this host. Reuses teamster.py's exact redaction rules verbatim (same
    # function, same regexes) — see that module's docstring for the
    # byte-parity-with-Go (internal/redact) rationale this shares.
    _redact_event(event)

    if not url:
        return

    # Cap large fields hookd's buildRecord never persists — same limits as
    # teamster.py (hookd's body limit is 1MB; a big MCP tool_response can
    # otherwise get the whole POST rejected outright).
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
        with urllib.request.urlopen(req, timeout=2) as resp:
            reply = resp.read(_MAX_RESPONSE)
        out = _hook_output(event.get("hook_event_name"), reply)
        if out:
            if sys.stdout is not None:
                sys.stdout.buffer.write(out.encode("utf-8"))
                sys.stdout.buffer.flush()
    except urllib.error.HTTPError as e:
        _log_error(host, url, "HTTPError",
                   f"event={event.get('hook_event_name')!r}: {e}",
                   http_status=e.code)
    except Exception as e:
        _log_error(host, url, type(e).__name__,
                   f"event={event.get('hook_event_name')!r}: {e}")
    # never block codex on hub unavailability


if __name__ == "__main__":
    # Belt-and-suspenders on top of main()'s own internal try/except blocks:
    # an unexpected exception anywhere in this script must still exit 0 —
    # hooks run synchronously in `codex`'s own process tree, so a nonzero
    # exit or an uncaught traceback is exactly the failure mode the
    # reliability contract exists to prevent.
    try:
        main()
    except Exception:
        pass
    sys.exit(0)
