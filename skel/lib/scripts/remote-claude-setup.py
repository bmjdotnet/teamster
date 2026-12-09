#!/usr/bin/env python3
"""remote-claude-setup: wires Claude Code on a native-Windows remote.

Called by remote-setup.py (the Windows orchestrator) from the installed tree. It
is the Windows counterpart of steps 1, 2, 2b, 3 and 4 of remote-setup.sh and
keeps that script's merge semantics: one entry of ours per hook event (rewritten
in place, duplicates dropped), foreign entries never touched, the operator's own
statusLine chained rather than replaced, settings.json backed up first.

What differs on Windows, each point verified live on 2.1.336 (probe-results/
FINDINGS-AUTO.md and FINDINGS-GUIDED.md):
- Hooks use the exec form {"command": <abs python.exe>, "args": [teamster.py]}:
  spawned directly, no shell, so Git Bash vs PowerShell vs cmd never matters.
  "onFailure": "continue" stops a broken hook from blocking tool calls on a
  desktop without Git Bash. Both need Claude >= 2.1.295, below the floor here.
- statusLine has no exec form, so it runs under Git Bash when Claude finds it
  and under PowerShell otherwise. The command is built for the shell Claude will
  pick (see statusline_command). Paths use forward slashes: Git Bash eats
  backslashes.
- The plugin goes in through `claude plugin marketplace add` + `plugin install`
  (P-C4: works for a local dir on 2.1.336, idempotent). A hand-written cache is
  the fallback only.
- The Claude floor is 2.1.336 (D5); an older Claude is refused, an absent one
  is skipped.

Output: exactly one CLAUDE_STATUS=<wired|skipped|refused|removed|partial> line on stdout, plus
CLAUDE_VERSION=<x.y.z> when known. Exit 0 on wired/skipped/removed/partial, 3 on a
refusal (floor, Store-stub python, unreadable version) with the reason on
stderr, 1 on any real failure. --uninstall needs no claude binary, floor or python:
settings.json and the CLAUDE.md block are plain file edits and always run. When claude
cannot be found the MCP registrations in .claude.json cannot be removed, so it prints
what remains and the commands to run and reports `partial`. Nothing remaining depends on
the basedir: the MCP registrations are plain HTTP URLs and the plugin files are cleaned. All writes are UTF-8 without BOM, LF, atomic
(tmp + os.replace with a retry on Windows PermissionError).
"""
from __future__ import annotations

import argparse
import datetime
import glob
import json
import ntpath
import os
import posixpath
import re
import shutil
import subprocess
import sys
import time

CLAUDE_FLOOR = (2, 1, 336)
EXIT_REFUSED = 3
EXIT_FAILED = 1

HOOK_EVENTS = ("UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop",
               "SubagentStart", "SubagentStop", "TeammateIdle", "TaskCompleted")
MCP_IDS = ("activity", "wms", "roster", "health", "mailbox")
PERMISSION_GLOBS = tuple("mcp__%s__*" % i for i in MCP_IDS)
PLUGIN_ID = "teamster@teamster"
CHAIN_VAR = "TEAMSTER_STATUSLINE_CHAIN"
STATUSLINE_REFRESH_S = 10
KEEP_BACKUPS = 5
CLI_TIMEOUT_S = 90


class Refused(Exception):
    pass


class Failed(Exception):
    pass


def _is_windows() -> bool:
    return os.name == "nt"


def _pm():
    return ntpath if _is_windows() else posixpath


def parse_version(text: str):
    m = re.search(r"(\d+)\.(\d+)\.(\d+)", text or "")
    return tuple(int(g) for g in m.groups()) if m else None


def _fmt(v) -> str:
    return ".".join(str(n) for n in v)


def floor_error(version_text: str) -> str:
    """Why this Claude Code is refused, or "" when it is acceptable."""
    have = parse_version(version_text)
    if have is None:
        return ("cannot read the Claude Code version (got %r); the Windows floor is %s"
                % ((version_text or "").strip(), _fmt(CLAUDE_FLOOR)))
    if have < CLAUDE_FLOOR:
        return ("Claude Code %s is older than the Windows floor %s; update Claude Code and re-run"
                % (_fmt(have), _fmt(CLAUDE_FLOOR)))
    return ""


def _fwd(p: str) -> str:
    return p.replace("\\", "/")


def _same_path(a: str, b: str) -> bool:
    if not a or not b:
        return False
    norm = lambda p: ntpath.normcase(ntpath.normpath(_fwd(p))) if _is_windows() else posixpath.normpath(p)
    return norm(a) == norm(b)


# ---------------------------------------------------------------------------
# files
# ---------------------------------------------------------------------------

def write_atomic(path: str, text: str) -> None:
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "wb") as f:
        f.write(text.replace("\r\n", "\n").encode("utf-8"))
    for attempt in range(5):
        try:
            os.replace(tmp, path)
            return
        except PermissionError:
            if attempt == 4:
                try:
                    os.unlink(tmp)
                except OSError:
                    pass
                raise
            time.sleep(0.2)


def write_json(path: str, doc) -> None:
    write_atomic(path, json.dumps(doc, indent=2, ensure_ascii=False) + "\n")


def read_json(path: str, default):
    """The parsed file, `default` when it does not exist. Raises Failed on a file
    that exists but cannot be read as a JSON object: it is never overwritten."""
    try:
        with open(path, "rb") as f:
            raw = f.read()
    except FileNotFoundError:
        return default
    except OSError as e:
        raise Failed("cannot read %s: %s" % (path, e))
    try:
        doc = json.loads(raw.decode("utf-8-sig"))
    except ValueError as e:
        raise Failed("cannot parse %s as JSON (left untouched): %s" % (path, e))
    if not isinstance(doc, dict):
        raise Failed("%s is not a JSON object (left untouched)" % path)
    return doc


def backup(path: str) -> str:
    """Copy path aside before it is rewritten: <path>.pre-teamster once, plus a
    timestamped .bak unless the newest one already holds the same bytes. Returns
    the backup path, or "" when there was nothing to preserve."""
    if not os.path.exists(path):
        return ""
    with open(path, "rb") as f:
        data = f.read()
    pre = path + ".pre-teamster"
    if not os.path.exists(pre):
        with open(pre, "wb") as f:
            f.write(data)
    baks = sorted(glob.glob(glob.escape(path) + ".*.bak"))
    if baks:
        try:
            with open(baks[-1], "rb") as f:
                if f.read() == data:
                    return baks[-1]
        except OSError:
            pass
    dst = "%s.%s.bak" % (path, time.strftime("%Y%m%dT%H%M%SZ", time.gmtime()))
    with open(dst, "wb") as f:
        f.write(data)
    for old in sorted(glob.glob(glob.escape(path) + ".*.bak"))[:-KEEP_BACKUPS]:
        try:
            os.unlink(old)
        except OSError:
            pass
    return dst


# ---------------------------------------------------------------------------
# running claude
# ---------------------------------------------------------------------------

def _kill_tree(proc) -> None:
    try:
        if _is_windows():
            subprocess.run(["taskkill", "/T", "/F", "/PID", str(proc.pid)], capture_output=True, timeout=20)
        else:
            proc.kill()
    except Exception:
        try:
            proc.kill()
        except Exception:
            pass


def run(argv, timeout=CLI_TIMEOUT_S, env=None):
    """(rc, stdout, stderr); rc is None on a timeout (the process tree is killed)."""
    print("  $ " + " ".join(argv), flush=True)
    try:
        proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, env=env)
    except OSError as e:
        return 127, "", str(e)
    try:
        out, err = proc.communicate(timeout=timeout)
    except subprocess.TimeoutExpired:
        _kill_tree(proc)
        try:
            out, err = proc.communicate(timeout=10)
        except Exception:
            out, err = b"", b""
        return None, out.decode("utf-8", "replace"), err.decode("utf-8", "replace")
    return proc.returncode, out.decode("utf-8", "replace"), err.decode("utf-8", "replace")


class Claude:
    def __init__(self, path: str):
        self.path = path
        low = path.lower()
        self.prefix = ["cmd.exe", "/c", path] if low.endswith((".cmd", ".bat")) else [path]
        self.env = dict(os.environ, DISABLE_AUTOUPDATER="1")
        self.env.pop("CLAUDE_CODE_SESSION_ID", None)

    def call(self, *args, timeout=CLI_TIMEOUT_S):
        return run(self.prefix + list(args), timeout=timeout, env=self.env)

    def version_text(self) -> str:
        rc, out, err = self.call("--version", timeout=30)
        if rc != 0:
            return ""
        m = re.search(r"\d+\.\d+\.\d+ \(Claude Code\)", (out or "") + "\n" + (err or ""))
        return m.group(0) if m else (out or "").strip()


def find_claude(explicit: str, home: str):
    if explicit:
        return explicit if os.path.isfile(explicit) else ""
    found = shutil.which("claude")
    if found:
        return found
    for name in ("claude.exe", "claude"):
        cand = os.path.join(home, ".local", "bin", name)
        if os.path.isfile(cand):
            return cand
    return ""


# ---------------------------------------------------------------------------
# python and shell resolution
# ---------------------------------------------------------------------------

def resolve_python(python: str) -> str:
    """The interpreter written into hooks: a real python.exe, never pythonw.exe
    (a console-less interpreter has no stdin for the hook) and never the
    WindowsApps Store stub (it opens the Store instead of running)."""
    if not python:
        raise Refused("--python is required")
    p = python
    if _is_windows():
        p = ntpath.normpath(p)
        if "\\windowsapps\\" in p.lower():
            raise Refused("%s is a Microsoft Store alias, not a real Python; install python.org Python and re-run" % p)
        if ntpath.basename(p).lower() == "pythonw.exe":
            sibling = ntpath.join(ntpath.dirname(p), "python.exe")
            if os.path.isfile(sibling):
                p = sibling
    if not os.path.isfile(p):
        raise Failed("--python %s does not exist" % p)
    return p


def find_git_bash(env=None, which=shutil.which) -> str:
    """The bash.exe Claude Code would use for shell-form commands, or "" when it
    would fall back to PowerShell. Mirrors Claude's lookup: CLAUDE_CODE_GIT_BASH_PATH,
    then git on PATH, then the standard Git for Windows locations. The System32
    WSL stub and WindowsApps aliases are never accepted."""
    if not _is_windows():
        return ""
    env = os.environ if env is None else env

    def ok(p):
        low = p.lower().replace("/", "\\")
        return bool(p) and os.path.isfile(p) and "\\windows\\system32\\" not in low and "\\windowsapps\\" not in low

    explicit = env.get("CLAUDE_CODE_GIT_BASH_PATH", "")
    if ok(explicit):
        return explicit
    git = which("git")
    if git:
        root = ntpath.dirname(ntpath.dirname(ntpath.abspath(git)))
        for rel in (("bin", "bash.exe"), ("usr", "bin", "bash.exe")):
            cand = ntpath.join(root, *rel)
            if ok(cand):
                return cand
    for var, sub in (("ProgramFiles", ""), ("ProgramFiles(x86)", ""), ("LOCALAPPDATA", "Programs")):
        base = env.get(var, "")
        if base:
            cand = ntpath.join(base, sub, "Git", "bin", "bash.exe") if sub else ntpath.join(base, "Git", "bin", "bash.exe")
            if ok(cand):
                return cand
    return ""


def statusline_command(python: str, script: str, git_bash: bool) -> str:
    """The statusLine command for the shell Claude will use.

    - Git Bash (the form that fired live in P-C3-live): "<fwd python.exe>" <fwd script>.
    - PowerShell with no spaces in either path: unquoted, which both shells run.
    - PowerShell with a space: a quoted program is a string literal there, so the
      call operator is needed: & "<python.exe>" "<script>".
    """
    py, sc = _fwd(python), _fwd(script)
    spaced = " " in py or " " in sc
    q = lambda s: '"%s"' % s if " " in s else s
    if git_bash:
        return '"%s" %s' % (py, q(sc))
    if not spaced:
        return "%s %s" % (py, sc)
    return '& "%s" "%s"' % (py, sc)


def is_teamster_statusline(cmd) -> bool:
    return isinstance(cmd, str) and bool(re.search(r"teamster-statusline\.(py|sh)\b", _fwd(cmd)))


# ---------------------------------------------------------------------------
# settings.json merge (pure: dict in, dict out)
# ---------------------------------------------------------------------------

class Params:
    def __init__(self, server, host, teamster_dir, python, git_bash, home):
        pm = _pm()
        self.server = server
        self.host = host
        self.teamster_dir = teamster_dir
        self.python = python
        self.git_bash = git_bash
        self.lib_dir = pm.join(teamster_dir, "lib")
        self.hook_py = pm.join(teamster_dir, "lib", "hook", "teamster.py")
        self.hook_bin = pm.join(teamster_dir, "bin", "teamster")
        self.statusline_py = pm.join(teamster_dir, "lib", "scripts", "teamster-statusline.py")
        self.default_basedir = pm.join(home, "teamster")


def _is_ours_hook(h, p: Params) -> bool:
    if not isinstance(h, dict):
        return False
    cmd = h.get("command")
    if isinstance(cmd, str) and (_same_path(cmd, p.hook_bin) or cmd == "~/teamster/bin/teamster"):
        return True
    args = h.get("args")
    return isinstance(args, list) and bool(args) and isinstance(args[-1], str) and _same_path(args[-1], p.hook_py)


def hook_fields(p: Params) -> dict:
    return {"type": "command", "command": p.python, "args": [p.hook_py], "timeout": 10, "onFailure": "continue"}


def merge_hooks(settings: dict, p: Params) -> None:
    fields = hook_fields(p)
    hooks = settings.setdefault("hooks", {})
    for event in HOOK_EVENTS:
        entries = hooks.setdefault(event, [])
        found = False
        for entry in list(entries):
            if not isinstance(entry, dict):
                continue
            kept = []
            for h in entry.get("hooks", []):
                if _is_ours_hook(h, p):
                    if found:
                        continue
                    for k in ("args", "onFailure"):
                        h.pop(k, None)
                    h.update(fields)
                    found = True
                kept.append(h)
            if kept:
                entry["hooks"] = kept
            elif "hooks" in entry:
                entries.remove(entry)
        if not found:
            entries.append({"matcher": "", "hooks": [dict(fields)]})


def merge_statusline(settings: dict, p: Params) -> None:
    existing = settings.get("statusLine", {})
    cmd = existing.get("command", "") if isinstance(existing, dict) else ""
    if cmd and not is_teamster_statusline(cmd):
        settings.setdefault("env", {})[CHAIN_VAR] = cmd
    settings["statusLine"] = {
        "type": "command",
        "command": statusline_command(p.python, p.statusline_py, bool(p.git_bash)),
        "refreshInterval": STATUSLINE_REFRESH_S,
    }


def merge_settings(settings: dict, p: Params) -> dict:
    merge_hooks(settings, p)
    merge_statusline(settings, p)
    env = settings.setdefault("env", {})
    env["TEAMSTER_HOOK_SERVER_URL"] = "http://%s/event" % p.server
    env["TEAMSTER_HOST"] = p.host
    env["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"] = "1"
    if _same_path(p.teamster_dir, p.default_basedir):
        env.pop("TEAMSTER_BASEDIR", None)
    else:
        env["TEAMSTER_BASEDIR"] = p.teamster_dir
    allow = settings.setdefault("permissions", {}).setdefault("allow", [])
    for pat in PERMISSION_GLOBS:
        if pat not in allow:
            allow.append(pat)
    extra = settings.setdefault("extraKnownMarketplaces", {})
    if "teamster" not in extra:
        extra["teamster"] = {"source": {"source": "directory", "path": p.lib_dir}}
    settings.setdefault("enabledPlugins", {})[PLUGIN_ID] = True
    return settings


def _prune_empty(d: dict, key: str) -> None:
    if key in d and d[key] in ({}, []):
        del d[key]


def unmerge_settings(settings: dict, p: Params) -> dict:
    """Remove only what merge_settings put there. Entries that were not ours, and
    containers that still hold something else, stay."""
    hooks = settings.get("hooks")
    if isinstance(hooks, dict):
        for event in HOOK_EVENTS:
            entries = hooks.get(event)
            if not isinstance(entries, list):
                continue
            for entry in list(entries):
                if not isinstance(entry, dict) or not isinstance(entry.get("hooks"), list):
                    continue
                kept = [h for h in entry["hooks"] if not _is_ours_hook(h, p)]
                if len(kept) != len(entry["hooks"]):
                    if kept:
                        entry["hooks"] = kept
                    else:
                        entries.remove(entry)
            _prune_empty(hooks, event)
    _prune_empty(settings, "hooks")

    env = settings.get("env")
    sl = settings.get("statusLine")
    if isinstance(sl, dict) and is_teamster_statusline(sl.get("command", "")):
        chain = env.get(CHAIN_VAR) if isinstance(env, dict) else None
        if chain:
            settings["statusLine"] = {"type": "command", "command": chain}
        else:
            del settings["statusLine"]
    if isinstance(env, dict):
        for k in ("TEAMSTER_HOOK_SERVER_URL", "TEAMSTER_HOST", "TEAMSTER_BASEDIR", CHAIN_VAR):
            env.pop(k, None)
    _prune_empty(settings, "env")

    perms = settings.get("permissions")
    if isinstance(perms, dict) and isinstance(perms.get("allow"), list):
        perms["allow"] = [a for a in perms["allow"] if a not in PERMISSION_GLOBS]
        _prune_empty(perms, "allow")
        _prune_empty(settings, "permissions")

    extra = settings.get("extraKnownMarketplaces")
    if isinstance(extra, dict):
        extra.pop("teamster", None)
        _prune_empty(settings, "extraKnownMarketplaces")
    enabled = settings.get("enabledPlugins")
    if isinstance(enabled, dict):
        enabled.pop(PLUGIN_ID, None)
        _prune_empty(settings, "enabledPlugins")
    return settings


# ---------------------------------------------------------------------------
# plugin install
# ---------------------------------------------------------------------------

def _plugin_entry(claude: Claude):
    rc, out, _ = claude.call("plugin", "list", "--json")
    if rc != 0:
        return None
    try:
        for e in json.loads(out):
            if isinstance(e, dict) and e.get("id") == PLUGIN_ID:
                return e
    except ValueError:
        pass
    return None


def _plugin_current(claude: Claude, plugin_dir: str) -> bool:
    e = _plugin_entry(claude)
    return bool(e and e.get("enabled") and _same_path(e.get("readFromFolder", ""), plugin_dir))


def populate_cache(config_dir: str, plugin_dir: str, marketplace_dir: str) -> str:
    """The pre-CLI route remote-setup.sh uses: copy the plugin into Claude's cache
    and write known_marketplaces.json / installed_plugins.json by hand."""
    cache = os.path.join(config_dir, "plugins", "cache", "teamster", "teamster", "unknown")
    try:
        if os.path.exists(cache):
            shutil.rmtree(cache)
        shutil.copytree(plugin_dir, cache)
    except OSError as e:
        raise Failed("could not copy the plugin to %s: %s" % (cache, e))
    known_path = os.path.join(config_dir, "plugins", "known_marketplaces.json")
    inst_path = os.path.join(config_dir, "plugins", "installed_plugins.json")
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.000Z")
    known = read_json(known_path, {})
    known["teamster"] = {"source": {"source": "directory", "path": marketplace_dir},
                         "installLocation": marketplace_dir, "lastUpdated": stamp}
    write_json(known_path, known)
    installed = read_json(inst_path, {})
    if not installed.get("version"):
        installed["version"] = 2
    installed.setdefault("plugins", {})[PLUGIN_ID] = [{
        "scope": "user", "installPath": cache, "version": "unknown", "installedAt": stamp, "lastUpdated": stamp}]
    write_json(inst_path, installed)
    return cache


def install_plugin(claude: Claude, config_dir: str, plugin_dir: str, marketplace_dir: str) -> str:
    if _plugin_current(claude, plugin_dir):
        return "already installed (loads from %s)" % plugin_dir
    claude.call("plugin", "uninstall", PLUGIN_ID)
    claude.call("plugin", "marketplace", "remove", "teamster")
    rc1, _, e1 = claude.call("plugin", "marketplace", "add", marketplace_dir)
    rc2, _, e2 = claude.call("plugin", "install", PLUGIN_ID) if rc1 == 0 else (None, "", "")
    if rc1 == 0 and rc2 == 0 and _plugin_current(claude, plugin_dir):
        return "installed with claude plugin install"
    print("WARNING: claude plugin install did not complete (marketplace add rc=%s %s; install rc=%s %s); "
          "writing the plugin cache directly" % (rc1, e1.strip()[:200], rc2, e2.strip()[:200]), file=sys.stderr)
    return "cache populated at " + populate_cache(config_dir, plugin_dir, marketplace_dir)


def uninstall_plugin(claude, config_dir: str) -> None:
    if claude:
        claude.call("plugin", "uninstall", PLUGIN_ID)
        claude.call("plugin", "marketplace", "remove", "teamster")
    shutil.rmtree(os.path.join(config_dir, "plugins", "cache", "teamster"), ignore_errors=True)
    for name, edit in (("installed_plugins.json", lambda d: d.get("plugins", {}).pop(PLUGIN_ID, None)),
                       ("known_marketplaces.json", lambda d: d.pop("teamster", None))):
        path = os.path.join(config_dir, "plugins", name)
        try:
            doc = read_json(path, None)
        except Failed:
            continue
        if doc is not None:
            before = json.dumps(doc, sort_keys=True)
            edit(doc)
            if json.dumps(doc, sort_keys=True) != before:
                write_json(path, doc)


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------

def register_mcps(claude: Claude, server: str) -> None:
    for ident in MCP_IDS:
        claude.call("mcp", "remove", "--scope", "user", ident)
        rc, _, err = claude.call("mcp", "add", "--transport", "http", "--scope", "user", ident,
                                 "http://%s/mcp/%s" % (server, ident))
        if rc != 0:
            raise Failed("could not register the %s MCP: %s" % (ident, err.strip()[:300]))
        print("  registered %s MCP -> http://%s/mcp/%s" % (ident, server, ident), flush=True)


def run_helper(python: str, script: str, *args) -> int:
    rc, out, err = run([python, script] + list(args), timeout=120)
    if out.strip():
        print(out.rstrip(), flush=True)
    if rc != 0 and err.strip():
        print(err.rstrip(), file=sys.stderr, flush=True)
    return -1 if rc is None else rc


def config_dir_for(home: str) -> str:
    d = os.environ.get("CLAUDE_CONFIG_DIR")
    return os.path.expanduser(d) if d else os.path.join(home, ".claude")


def build_parser():
    ap = argparse.ArgumentParser(description="Wire Claude Code on a native-Windows remote.")
    ap.add_argument("--server", help="hub address host:port")
    ap.add_argument("--teamster-dir", default=os.environ.get("TEAMSTER_BASEDIR") or "")
    ap.add_argument("--host", default="", help="short host label (as in teamster-remote.json)")
    ap.add_argument("--python", default="", help="absolute path of the real python.exe for the hooks")
    ap.add_argument("--claude-bin", default="")
    ap.add_argument("--claude-mode", choices=("auto", "install", "none"), default="auto")
    ap.add_argument("--home", default="", help=argparse.SUPPRESS)
    mode = ap.add_mutually_exclusive_group()
    mode.add_argument("--check-only", action="store_true", help="find claude and check the floor; write nothing")
    mode.add_argument("--uninstall", action="store_true", help="remove only what this script added")
    return ap


def main(argv=None) -> int:
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except (AttributeError, ValueError):
            pass
    args = build_parser().parse_args(argv)
    home = args.home or os.path.expanduser("~")
    try:
        return _run(args, home)
    except Refused as e:
        print("ERROR: %s" % e, file=sys.stderr)
        print("CLAUDE_STATUS=refused")
        return EXIT_REFUSED
    except Failed as e:
        print("ERROR: %s" % e, file=sys.stderr)
        return EXIT_FAILED


def _run(args, home: str) -> int:
    if args.uninstall:
        return _uninstall(args, home)
    if args.claude_mode == "none":
        print("Claude wiring skipped (--claude-mode=none)")
        print("CLAUDE_STATUS=skipped")
        return 0

    path = find_claude(args.claude_bin, home)
    if not path:
        if args.claude_mode == "install" or args.claude_bin:
            raise Failed("Claude Code not found (%s)" % (args.claude_bin or "not on PATH or in ~/.local/bin"))
        print("claude not detected - skipping Claude wiring (auto-detect)")
        print("CLAUDE_STATUS=skipped")
        return 0

    claude = Claude(path)
    version_text = claude.version_text()
    reason = floor_error(version_text)
    if reason:
        raise Refused(reason)
    version = _fmt(parse_version(version_text))
    print("CLAUDE_VERSION=" + version)

    if not args.teamster_dir:
        raise Failed("--teamster-dir is required")
    teamster_dir = args.teamster_dir.rstrip("\\/") or args.teamster_dir
    if _is_windows() and " " in teamster_dir:
        raise Refused("the basedir %r contains a space; choose a path without spaces (--basedir)" % teamster_dir)
    python = resolve_python(args.python)

    if args.check_only:
        print("Claude Code %s is acceptable; would wire it" % version)
        print("CLAUDE_STATUS=wired")
        return 0

    config_dir = config_dir_for(home)
    settings_path = os.path.join(config_dir, "settings.json")
    git_bash = find_git_bash()
    params = Params(args.server or "", args.host, teamster_dir, python, git_bash, home)

    if not args.server or not args.host:
        raise Failed("--server and --host are required")
    plugin_dir = _pm().join(teamster_dir, "lib", "plugin")
    for need in (params.hook_py, params.statusline_py, plugin_dir):
        if not os.path.exists(need):
            raise Failed("staged file missing: %s" % need)

    print("==> remote-claude-setup: configuring Claude Code %s for hub %s" % (version, args.server))
    current = read_json(settings_path, {})
    backup(settings_path)

    print("--> Step 2b: checking Claude Code against the mod floor...")
    rc = run_helper(python, os.path.join(teamster_dir, "lib", "scripts", "mod-floor.py"),
                    "--plugin-dir", plugin_dir, "--floor-file", os.path.join(teamster_dir, "lib", "claude-mod-floor"),
                    "--marker", os.path.join(teamster_dir, "lib", "mod-status.json"),
                    "--claude-version", version_text.splitlines()[0])
    if rc != 0:
        print("WARNING: mod floor could not be decided; hooks/ module left as shipped")

    print("--> Step 3: installing the Teamster plugin...")
    print("  " + install_plugin(claude, config_dir, plugin_dir, params.lib_dir))

    print("--> Step 2: registering MCPs...")
    register_mcps(claude, args.server)

    print("--> Step 1: merging %s..." % settings_path)
    settings = read_json(settings_path, {}) if os.path.exists(settings_path) else dict(current)
    before = json.dumps(settings, sort_keys=True)
    merge_settings(settings, params)
    if json.dumps(settings, sort_keys=True) != before or not os.path.exists(settings_path):
        write_json(settings_path, settings)
        print("  settings.json updated")
    else:
        print("  settings.json already current")
    shell = "Git Bash (%s)" % git_bash if git_bash else "PowerShell (no Git Bash found)"
    print("  hooks: exec form, python %s" % python)
    print("  statusLine under %s: %s" % (shell, settings["statusLine"]["command"]))
    if not git_bash and (" " in python or " " in teamster_dir):
        print("WARNING: a space in the python or basedir path and no Git Bash found: the statusLine uses the "
              "PowerShell call operator form, which fails if Claude later finds Git Bash", file=sys.stderr)
    print("  TEAMSTER_HOOK_SERVER_URL = http://%s/event" % args.server)
    print("  TEAMSTER_HOST            = %s" % args.host)

    print("--> Step 4: updating CLAUDE.md...")
    rc = run_helper(python, os.path.join(teamster_dir, "lib", "scripts", "claude-md-merge.py"),
                    os.path.join(teamster_dir, "lib", "claude-md-block.json"), os.path.join(config_dir, "CLAUDE.md"))
    if rc != 0:
        raise Failed("claude-md-merge.py could not update %s" % os.path.join(config_dir, "CLAUDE.md"))

    print("CLAUDE_STATUS=wired")
    return 0


BLOCK_BEGIN_PREFIX = "<!-- teamster:begin claude-md:"
BLOCK_END = "<!-- teamster:end claude-md -->"


def remove_claude_md_block(content: str, begin_prefix: str = BLOCK_BEGIN_PREFIX, end: str = BLOCK_END):
    """(new_content, removed). Removes the managed block, sentinel to sentinel, only
    when there is exactly one well-ordered pair outside a code fence; anything else
    (none, unbalanced, a legacy unmarked section) is left alone. Text outside the
    block is returned byte for byte, apart from the one blank line that separated it."""
    lines = content.splitlines(keepends=True)
    fenced = False
    begins, ends = [], []
    for i, line in enumerate(lines):
        t = line.strip()
        if t.startswith(("```", "~~~")):
            fenced = not fenced
            continue
        if fenced:
            continue
        if t.startswith(begin_prefix):
            begins.append(i)
        elif t == end:
            ends.append(i)
    if len(begins) != 1 or len(ends) != 1 or ends[0] < begins[0]:
        return content, False
    first, last = begins[0], ends[0] + 1
    if last < len(lines) and not lines[last].strip():
        last += 1
    elif first > 0 and not lines[first - 1].strip():
        first -= 1
    return "".join(lines[:first] + lines[last:]), True


def _block_markers(teamster_dir: str):
    try:
        with open(_pm().join(teamster_dir, "lib", "claude-md-block.json"), "rb") as f:
            b = json.loads(f.read().decode("utf-8-sig"))
        return b["begin_prefix"], b["end"]
    except (OSError, ValueError, KeyError):
        return BLOCK_BEGIN_PREFIX, BLOCK_END


def _uninstall(args, home: str) -> int:
    """Needs no claude binary, no floor and no python: the hooks and statusLine in
    settings.json must go even when claude is gone or too old, because the caller
    deletes the files they point at. Only the CLI-side removals need claude."""
    if not args.teamster_dir:
        raise Failed("--teamster-dir is required")
    teamster_dir = args.teamster_dir.rstrip("\\/") or args.teamster_dir
    config_dir = config_dir_for(home)
    settings_path = os.path.join(config_dir, "settings.json")
    params = Params(args.server or "", args.host, teamster_dir, "", "", home)
    print("==> remote-claude-setup: removing Teamster's Claude Code wiring")
    if os.path.exists(settings_path):
        settings = read_json(settings_path, {})
        before = json.dumps(settings, sort_keys=True)
        unmerge_settings(settings, params)
        if json.dumps(settings, sort_keys=True) != before:
            backup(settings_path)
            write_json(settings_path, settings)
            print("  settings.json cleaned")

    md_path = os.path.join(config_dir, "CLAUDE.md")
    if os.path.exists(md_path):
        try:
            with open(md_path, "rb") as f:
                text = f.read().decode("utf-8-sig")
            new, removed = remove_claude_md_block(text, *_block_markers(teamster_dir))
        except OSError as e:
            raise Failed("cannot read %s: %s" % (md_path, e))
        if removed:
            backup(md_path)
            write_atomic(md_path, new)
            print("  CLAUDE.md protocol block removed")
        else:
            print("  CLAUDE.md: no single managed block found, left as is")

    path = find_claude(args.claude_bin, home)
    claude = Claude(path) if path else None
    uninstall_plugin(claude, config_dir)
    if claude:
        for ident in MCP_IDS:
            claude.call("mcp", "remove", "--scope", "user", ident)
        print("  left in place: CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS in the settings env")
        print("CLAUDE_STATUS=removed")
        return 0
    print("claude not found: settings.json, CLAUDE.md and the plugin files are cleaned, but these remain:", file=sys.stderr)
    print("  MCP registrations (in .claude.json): %s" % ", ".join(MCP_IDS), file=sys.stderr)
    for ident in MCP_IDS:
        print("    claude mcp remove --scope user %s" % ident, file=sys.stderr)
    print("  left in place: CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS in the settings env")
    print("CLAUDE_STATUS=partial")
    return 0


if __name__ == "__main__":
    sys.exit(main())
