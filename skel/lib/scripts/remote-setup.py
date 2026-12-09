#!/usr/bin/env python3
"""remote-setup.py: the Windows orchestrator for a Teamster remote client.

POSIX remotes keep remote-setup.sh. This script runs on the Windows host from
the staged tree the hub copied over (see install-remote.sh) and does, in order:

  preflight   Python and platform, space-free basedir, runtime floors (nothing
              is changed if any check refuses)
  layout      copy the stage into <basedir>, replacing the plugin trees
  config      <basedir>/etc/teamster-remote.json
  launcher    <basedir>/bin/codex-hook.cmd (win_tasks)
  runtimes    remote-claude-setup.py, remote-codex-setup.py
  tasks       Task Scheduler entries (win_tasks)
  ownership   reset owner/ACL of what an elevated ssh session created
  verify      check the hub /health

Exit codes: 0 done, 1 failed after changes began, 2 refused in preflight (no
change was made). `--uninstall` removes tasks, our config entries and our
files, and keeps user data (and <basedir>/var unless `--purge`).
"""
from __future__ import annotations

import argparse
import datetime
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

EXIT_OK = 0
EXIT_FAILED = 1
EXIT_REFUSED = 2

MIN_PYTHON = (3, 11)
CODEX_FLOOR = "0.174.0"
CLAUDE_FLOOR = "2.1.336"

HERE = os.path.dirname(os.path.abspath(__file__))
PLUGIN_TREES = ("plugin", ".claude-plugin", "codex-plugin")
STALE_SKILLS = (("plugin", "skills", "init"), ("plugin", "skills", "muster"))
SCRAPER_SCRIPTS = ("token-scraper", "codex-scraper")
REQUIRED_IN_STAGE = (
    ("lib", "hook", "teamster.py"),
    ("lib", "hook", "codex-hook.py"),
    ("lib", "scripts", "remote-claude-setup.py"),
    ("lib", "scripts", "remote-codex-setup.py"),
    ("lib", "scripts", "win_tasks.py"),
    ("lib", "plugin"),
    ("lib", "claude-md-block.json"),
    ("lib", "claude-mod-floor"),
    ("lib", "scripts", "teamster-statusline.py"),
    ("lib", "scripts", "mod-floor.py"),
    ("lib", "scripts", "claude-md-merge.py"),
    ("lib", "scripts", "codex-rollout-context.py"),
)
TASK_BASE = "token-scraper"
CODEX_TASKS = ("codex-scraper", "codex-rollout-context")
START_NOW = ("codex-rollout-context", TASK_BASE)
START_SETTLE_SECONDS = 2
LONG_RUNNING = "codex-rollout-context"
HIGH_INTEGRITY_SID = "S-1-16-12288"
SERVER_RE = re.compile(r"^[A-Za-z0-9._-]+:\d{1,5}$")
STATUS_RE = re.compile(r"^([A-Z_]+)=(.*)$")

_win_tasks = None


class Refusal(Exception):
    pass


def is_windows():
    return os.name == "nt"


def say(msg=""):
    print(msg)


def warn(msg):
    print("WARNING: " + msg, file=sys.stderr)


def load_win_tasks():
    global _win_tasks
    if _win_tasks is None:
        if HERE not in sys.path:
            sys.path.insert(0, HERE)
        import win_tasks
        _win_tasks = win_tasks
    return _win_tasks


def run_child(argv, env=None, timeout=900, input_bytes=None):
    """Run argv with UTF-8 forced on; returns (returncode, stdout, stderr)."""
    child_env = dict(os.environ if env is None else env)
    child_env["PYTHONUTF8"] = "1"
    try:
        p = subprocess.run(argv, env=child_env, capture_output=True, timeout=timeout,
                           input=input_bytes)
    except (OSError, subprocess.SubprocessError) as exc:
        return 127, "", "%s: %s" % (type(exc).__name__, exc)
    return (p.returncode, p.stdout.decode("utf-8", "replace"),
            p.stderr.decode("utf-8", "replace"))


def parse_status(text, key):
    found = ""
    for line in (text or "").splitlines():
        m = STATUS_RE.match(line.strip())
        if m and m.group(1) == key:
            found = m.group(2).strip()
    return found


def first_line(*texts):
    for t in texts:
        for line in (t or "").splitlines():
            if line.strip():
                return line.strip()
    return ""


def short_host():
    return socket.gethostname().split(".")[0]


def default_basedir():
    return os.path.join(os.path.expanduser("~"), "teamster")


def normalize_basedir(path):
    return os.path.normpath(os.path.abspath(os.path.expanduser(path)))


def read_config(path):
    if not path:
        return {}
    try:
        with open(path, "rb") as f:
            cfg = json.loads(f.read().decode("utf-8-sig"))
    except (OSError, ValueError) as exc:
        raise Refusal("cannot read --config %s: %s" % (path, exc))
    if not isinstance(cfg, dict):
        raise Refusal("--config %s is not a JSON object" % path)
    return cfg


def check_python(exe, version=None):
    version = version or sys.version_info[:3]
    if tuple(version[:2]) < MIN_PYTHON:
        raise Refusal("Python %d.%d or newer is required, this is %s (run with: py -3.11 ...)"
                      % (MIN_PYTHON + (".".join(str(x) for x in version[:3]),)))
    if not exe or not os.path.isabs(exe) or not os.path.isfile(exe):
        raise Refusal("cannot resolve a real python.exe (sys.executable=%r)" % exe)
    if "\\windowsapps\\" in exe.replace("/", "\\").lower():
        raise Refusal("%s is a Microsoft Store (WindowsApps) Python; install Python from python.org "
                      "or winget (Python.Python.3.12) and run with py -3" % exe)
    pythonw = os.path.join(os.path.dirname(exe), "pythonw.exe")
    if not os.path.isfile(pythonw):
        raise Refusal("pythonw.exe not found next to %s; scheduled tasks need it to run without a console" % exe)
    return pythonw


def check_stage(stage):
    for parts in REQUIRED_IN_STAGE:
        if not os.path.exists(os.path.join(stage, *parts)):
            raise Refusal("the staged tree %s is incomplete: missing %s" % (stage, "/".join(parts)))


def check_basedir(basedir):
    wt = load_win_tasks()
    try:
        wt.check_basedir(basedir)
    except wt.WinTasksError as exc:
        raise Refusal("%s (pass --basedir with a space-free ASCII path such as C:\\teamster)" % exc)


def runtime_argv(kind, python, script_root, basedir, server, host, cfg, mode,
                 launcher="", extra=()):
    script = os.path.join(script_root, "lib", "scripts", "remote-%s-setup.py" % kind)
    if kind == "claude":
        argv = [python, script, "--server", server, "--teamster-dir", basedir, "--host", host,
                "--python", python, "--claude-mode", mode]
    else:
        argv = [python, script, "--server", server, "--teamster-dir", basedir,
                "--codex-mode", mode, "--python3", python]
        if launcher:
            argv += ["--hook-launcher-windows", launcher]
        port = str(cfg.get("otel_codex_port") or "")
        if port.isdigit() and int(port) > 0:
            argv += ["--otel-codex-port", port]
            env_name = str(cfg.get("otel_environment") or "")
            if env_name:
                argv += ["--otel-environment", env_name]
    return argv + list(extra)


def check_runtime(kind, argv):
    """Run a runtime setup in --check-only mode. Returns its status
    (wired|skipped); raises Refusal when it refuses or cannot answer."""
    key = "CLAUDE_STATUS" if kind == "claude" else "CODEX_STATUS"
    rc, out, err = run_child(argv + ["--check-only"])
    status = parse_status(out, key)
    if rc != 0 or status == "refused":
        raise Refusal("%s: %s" % (kind, first_line(err, out) or "check failed (exit %d)" % rc))
    return status or "skipped"


def rmtree_force(path):
    """Remove a tree, returning the paths that could not be removed."""
    stuck = []

    def onerror(func, p, _exc):
        try:
            os.chmod(p, 0o700)
            func(p)
        except OSError:
            stuck.append(p)
    shutil.rmtree(path, onerror=onerror)
    return stuck


def copy_layout(stage, basedir, version):
    """Copy the staged tree into basedir. The plugin trees are replaced
    wholesale so files the hub no longer ships do not linger."""
    stuck = []
    os.makedirs(basedir, exist_ok=True)
    same = os.path.normcase(os.path.realpath(stage)) == os.path.normcase(os.path.realpath(basedir))
    if not same:
        for d in PLUGIN_TREES:
            target = os.path.join(basedir, "lib", d)
            if os.path.isdir(target):
                stuck += rmtree_force(target)
        shutil.copytree(stage, basedir, dirs_exist_ok=True)
    for parts in STALE_SKILLS:
        target = os.path.join(basedir, "lib", *parts)
        if os.path.isdir(target):
            stuck += rmtree_force(target)
    for name in SCRAPER_SCRIPTS:
        dst = os.path.join(basedir, "lib", "scripts", name + ".py")
        src = os.path.join(basedir, "bin", name)
        if not os.path.isfile(dst) and os.path.isfile(src):
            shutil.copyfile(src, dst)
    for sub in ("etc", "var", "bin"):
        os.makedirs(os.path.join(basedir, sub), exist_ok=True)
    stamp = version
    stage_version = os.path.join(stage, "VERSION")
    if not stamp and os.path.isfile(stage_version):
        with open(stage_version, encoding="utf-8") as f:
            stamp = f.read().strip()
    if stamp:
        with open(os.path.join(basedir, "VERSION"), "w", encoding="utf-8", newline="\n") as f:
            f.write(stamp + "\n")
    return stuck


def write_remote_json(basedir, server, host, otel_port):
    doc = {"version": 1, "hub_url": "http://%s/event" % server, "host": host, "basedir": basedir}
    port = str(otel_port or "")
    if port.isdigit() and int(port) > 0:
        doc["codex_otel_port"] = int(port)
    doc["written_by"] = "remote-setup"
    doc["written_at"] = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    path = os.path.join(basedir, "etc", "teamster-remote.json")
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8", newline="\n") as f:
        json.dump(doc, f, indent=2)
        f.write("\n")
    for attempt in range(5):
        try:
            os.replace(tmp, path)
            break
        except PermissionError:
            if attempt == 4:
                os.unlink(tmp)
                raise
            time.sleep(0.2)
    return path


def claude_config_dir():
    d = os.environ.get("CLAUDE_CONFIG_DIR")
    return os.path.expanduser(d) if d else os.path.join(os.path.expanduser("~"), ".claude")


def codex_home():
    d = os.environ.get("CODEX_HOME")
    return os.path.expanduser(d) if d else os.path.join(os.path.expanduser("~"), ".codex")


def ownership_targets(basedir):
    """(path, recursive) for everything the installer writes that an elevated ssh
    session leaves owned by Administrators. Bounded on purpose: session
    transcripts and rollouts under these homes are never ours to touch."""
    claude = claude_config_dir()
    codex = codex_home()
    home = os.path.expanduser("~")
    return [
        (basedir, True),
        (claude, False),
        (os.path.join(claude, "settings.json"), False),
        (os.path.join(claude, "CLAUDE.md"), False),
        (os.path.join(claude, "plugins"), True),
        (os.path.join(home, ".claude.json"), False),
        (os.path.join(claude, ".claude.json"), False),
        (codex, False),
        (os.path.join(codex, "config.toml"), False),
        (os.path.join(codex, "AGENTS.md"), False),
        (os.path.join(codex, "AGENTS.override.md"), False),
        (os.path.join(codex, "skills"), True),
    ]


def is_elevated(runner=None):
    rc, out, _err = (runner or run_child)(["whoami", "/groups"])
    return rc == 0 and HIGH_INTEGRITY_SID in out


def fix_ownership(basedir, sid, runner=None):
    """Hand ownership of what we created back to the user (SID) and grant them
    full control. Failures are reported, never fatal. Verified only live."""
    runner = runner or run_child
    results = []
    for path, recursive in ownership_targets(basedir):
        if not os.path.exists(path):
            continue
        flags = ["/T", "/C", "/Q"] if recursive else ["/C", "/Q"]
        perm = "(OI)(CI)F" if recursive else "F"
        owner = runner(["icacls", path, "/setowner", "*" + sid] + flags)
        grant = runner(["icacls", path, "/grant", "*%s:%s" % (sid, perm)] + flags)
        ok = owner[0] == 0 and grant[0] == 0
        results.append({"path": path, "ok": ok,
                        "detail": "" if ok else first_line(owner[2], owner[1], grant[2], grant[1])})
    return results


def end_running_tasks(wt):
    """Stop any running instance of our tasks: deleting or replacing files
    under a live pythonw leaves it running (and pinning basedir) until logoff."""
    end = getattr(wt, "end_task", None)
    if end is None:
        warn("win_tasks has no end_task; a running scraper may keep running until logoff")
        return
    for t in wt.default_tasks():
        r = end(t.name)
        if isinstance(r, dict) and not r.get("ok", True):
            warn("could not stop %s: %s" % (t.name, r.get("detail", "")))


def register_tasks(wt, basedir, pythonw, codex_wired):
    wanted = {TASK_BASE} | (set(CODEX_TASKS) if codex_wired else set())
    everything = list(wt.default_tasks())

    def short(task):
        return task.name.rsplit("\\", 1)[-1]

    keep = [t for t in everything if short(t) in wanted]
    drop = [t.name for t in everything if short(t) not in wanted]
    removed = wt.remove_tasks(drop) if drop else []
    results = wt.ensure_tasks(basedir, pythonw, keep)
    started = {t.name for t in keep if short(t) in START_NOW}
    runs = []
    for r in results:
        if r.get("ok") and r.get("name") in started:
            run = dict(wt.run_task(r["name"]))
            time.sleep(START_SETTLE_SECONDS)
            q = wt.query_task(r["name"])
            run["running"] = bool(q.get("exists")) and "running" in str(q.get("out", "")).lower()
            runs.append(run)
    return results, removed, runs


def check_hub(server):
    """GET http://<server>/health; returns (reachable, detail)."""
    url = "http://%s/health" % server
    try:
        with urllib.request.urlopen(url, timeout=3) as resp:
            return True, "HTTP %d" % resp.status
    except urllib.error.HTTPError as exc:
        return False, "HTTP %d" % exc.code
    except Exception as exc:
        return False, "%s: %s" % (type(exc).__name__, exc)


def verify_hub(server):
    """Report whether the hub answers /health. Unreachable is a warning: the hub
    may legitimately be down during an install. No event is sent."""
    reachable, detail = check_hub(server)
    say("    hub reachable: %s (%s)" % ("yes" if reachable else "no", detail))
    if not reachable:
        warn("the hub at http://%s did not answer (%s); events and cost data will not arrive "
             "until it is reachable from this host" % (server, detail))
    return reachable


def install(args, cfg):
    python = sys.executable
    pythonw = check_python(python)
    stage = os.path.abspath(args.stage) if args.stage else os.path.abspath(os.path.join(HERE, "..", ".."))
    basedir = normalize_basedir(args.basedir or default_basedir())
    server = args.server or cfg.get("server") or ""
    if not SERVER_RE.match(server):
        raise Refusal("hub address %r is not host:port (set server in --config or pass --server)" % server)
    check_stage(stage)
    check_basedir(basedir)
    wt = load_win_tasks()
    host = short_host()
    codex_mode = cfg.get("codex_mode") or "auto"
    claude_mode = cfg.get("claude_mode") or "auto"
    if codex_mode not in ("auto", "install", "none") or claude_mode not in ("auto", "install", "none"):
        raise Refusal("codex_mode/claude_mode must be auto, install or none")
    launcher = os.path.join(basedir, "bin", "codex-hook.cmd")

    say("==> Installing Teamster remote client on Windows (hub %s)" % server)
    say("--> Step 1: Preflight (python %s, basedir %s)" % (python, basedir))
    claude_check = check_runtime("claude", runtime_argv(
        "claude", python, stage, basedir, server, host, cfg, claude_mode))
    codex_check = check_runtime("codex", runtime_argv(
        "codex", python, stage, basedir, server, host, cfg, codex_mode, launcher))
    say("    claude: %s   codex: %s" % (claude_check, codex_check))
    if args.dry_run:
        say("[dry-run] copy %s -> %s; write etc/teamster-remote.json; run claude/codex setup; "
            "register tasks (%s%s); fix ownership if elevated; check hub /health"
            % (stage, basedir, TASK_BASE, ", " + ", ".join(CODEX_TASKS) if codex_check == "wired" else ""))
        return EXIT_OK

    failures = []
    say("--> Step 2: Stopping running tasks, then copying the client tree to %s" % basedir)
    end_running_tasks(wt)
    stuck = copy_layout(stage, basedir, str(cfg.get("version") or ""))
    if stuck:
        warn("%d file(s) under lib could not be replaced (in use?); close Claude Code and re-run "
             "to finish. First: %s" % (len(stuck), stuck[0]))

    say("--> Step 3: Writing etc/teamster-remote.json")
    say("    " + write_remote_json(basedir, server, host, cfg.get("otel_codex_port")))

    if codex_check == "wired":
        say("--> Step 4: Writing the Codex hook launcher")
        say("    " + wt.write_codex_hook_cmd(basedir, python))
    else:
        say("--> Step 4: Codex hook launcher skipped (Codex not wired)")

    installed = {"claude": "", "codex": ""}
    for step, kind, mode in ((5, "claude", claude_mode), (6, "codex", codex_mode)):
        say("--> Step %d: Wiring %s" % (step, kind))
        argv = runtime_argv(kind, python, basedir, basedir, server, host, cfg, mode, launcher)
        rc, out, err = run_child(argv)
        for line in (out + err).splitlines():
            say("    " + line)
        key = "CLAUDE_STATUS" if kind == "claude" else "CODEX_STATUS"
        installed[kind] = parse_status(out, key)
        if rc != 0:
            failures.append("%s setup exited %d" % (kind, rc))

    say("--> Step 7: Registering scheduled tasks")
    results, _removed, runs = register_tasks(wt, basedir, pythonw, installed["codex"] == "wired")
    for r in results:
        say("    %s: %s" % (r.get("name"), "ok" if r.get("ok") else "FAILED " + str(r.get("detail", ""))))
    running, pending, scheduled = [], [], []
    every = {str(t.name).rsplit("\\", 1)[-1]: t.interval_minutes
             for t in wt.default_tasks() if getattr(t, "interval_minutes", None)}
    for r in results:
        short_name = str(r.get("name")).rsplit("\\", 1)[-1]
        if r.get("ok") and short_name in every:
            scheduled.append("%s (every %d min)" % (short_name, every[short_name]))
    for r in runs:
        name = str(r.get("name"))
        short_name = name.rsplit("\\", 1)[-1]
        outcome = "ok" if r.get("ok") else "FAILED " + str(r.get("detail", ""))
        if short_name == LONG_RUNNING:
            say("    start %s: %s, %s" % (name, outcome, "running" if r.get("running") else "not running"))
            (running if r.get("running") else pending).append(short_name)
        else:
            say("    start %s: %s (a repeating one-shot; it runs and exits)" % (name, outcome))
    if LONG_RUNNING in pending:
        say("    codex-rollout-context is not running: it starts at your next logon; "
            "if you are logged on now, check %s"
            % os.path.join(basedir, "var", "codex-rollout-context.log"))
    bad = [r for r in results if not r.get("ok")]
    if bad and len(bad) == len(results):
        failures.append("no scheduled task could be registered")
    elif bad:
        warn("%d scheduled task(s) failed to register" % len(bad))

    say("--> Step 8: Ownership and ACLs")
    if is_elevated():
        sid = wt.current_user_sid()
        if sid:
            for r in fix_ownership(basedir, sid):
                if not r["ok"]:
                    warn("could not reset ownership of %s: %s" % (r["path"], r["detail"]))
            say("    reset owner/ACL for %s" % sid)
        else:
            warn("elevated session but the user SID is unknown; ownership left as is")
    else:
        say("    not elevated; nothing to reset")

    say("--> Step 9: Checking the hub")
    verify_hub(server)

    say("")
    if failures:
        print("ERROR: " + "; ".join(failures), file=sys.stderr)
        return EXIT_FAILED
    say("==> Installed. Scheduled: %s. Running now: %s. Pending (start at next logon): %s."
        % (", ".join(scheduled) or "none", ", ".join(running) or "none", ", ".join(pending) or "none"))
    return EXIT_OK


def remove_path(path, failures):
    try:
        if os.path.isdir(path) and not os.path.islink(path):
            rmtree_force(path)
        elif os.path.lexists(path):
            os.unlink(path)
    except OSError as exc:
        failures.append("%s: %s" % (path, exc))
    if os.path.lexists(path):
        failures.append("%s could not be removed (in use?)" % path)


def uninstall(args, cfg):
    python = sys.executable
    basedir = normalize_basedir(args.basedir or default_basedir())
    wt = load_win_tasks()
    failures = []
    say("==> Removing the Teamster remote client from %s" % basedir)

    say("--> Step 1: Stopping and removing scheduled tasks")
    end_running_tasks(wt)
    for r in wt.remove_tasks(None):
        say("    %s: %s" % (r.get("name"), "ok" if r.get("ok") else "FAILED " + str(r.get("detail", ""))))
        if not r.get("ok"):
            failures.append("task %s" % r.get("name"))

    host = short_host()
    runtime_failed = []
    manual = []
    for step, kind in ((2, "codex"), (3, "claude")):
        say("--> Step %d: Removing %s wiring" % (step, kind))
        script = os.path.join(basedir, "lib", "scripts", "remote-%s-setup.py" % kind)
        if not os.path.isfile(script):
            say("    %s not found; nothing to undo" % script)
            continue
        argv = runtime_argv(kind, python, basedir, basedir, cfg.get("server") or "unused:0", host,
                            cfg, "auto", extra=["--uninstall"])
        rc, out, err = run_child(argv)
        for line in (out + err).splitlines():
            say("    " + line)
        key = "CLAUDE_STATUS" if kind == "claude" else "CODEX_STATUS"
        status = parse_status(out, key)
        if rc != 0 or status == "failed":
            runtime_failed.append(kind)
            failures.append("%s --uninstall %s" % (kind, "exited %d" % rc if rc != 0 else "failed"))
        elif status == "partial":
            manual.append("%s: %s" % (kind, "\n    ".join(l for l in (out + err).splitlines() if l.strip())))

    if runtime_failed:
        say("--> Step 4: Keeping the client files: %s wiring is still in place and points at them"
            % ", ".join(runtime_failed))
        print("ERROR: " + "; ".join(failures) + "; fix the cause and re-run --uninstall "
              "(the tasks are already removed). Until then Claude Code or Codex hooks may still "
              "point into %s, so do not delete it by hand; to clean up manually, edit "
              "settings.json under %s and config.toml under %s"
              % (os.path.join(basedir, "lib"), claude_config_dir(), codex_home()), file=sys.stderr)
        return EXIT_FAILED

    say("--> Step 4: Removing client files (user data kept)")
    for name in ("bin", "lib", "etc", "VERSION"):
        remove_path(os.path.join(basedir, name), failures)
    var = os.path.join(basedir, "var")
    if args.purge:
        remove_path(var, failures)
    elif os.path.isdir(var):
        say("    kept %s (cursors and logs; use --purge to remove)" % var)
    try:
        os.rmdir(basedir)
    except OSError:
        pass

    if failures:
        print("ERROR: " + "; ".join(failures), file=sys.stderr)
        return EXIT_FAILED
    if manual:
        say("==> Removed, with manual cleanup left (nothing references the removed files):")
        for m in manual:
            say("  " + m)
    else:
        say("==> Removed.")
    return EXIT_OK


def build_parser():
    ap = argparse.ArgumentParser(description="Teamster remote client setup for Windows")
    ap.add_argument("--stage", help="extracted tarball root (default: two levels above this script)")
    ap.add_argument("--config", help="UTF-8 JSON: server, codex_mode, otel_codex_port, otel_environment, version")
    ap.add_argument("--server", help="hub host:port (overrides the config file)")
    ap.add_argument("--basedir", help="install directory (default %%USERPROFILE%%\\teamster; no spaces)")
    ap.add_argument("--dry-run", action="store_true", help="preflight and print the plan; change nothing")
    ap.add_argument("--uninstall", action="store_true", help="remove tasks, our config entries and our files")
    ap.add_argument("--purge", action="store_true", help="with --uninstall, also remove <basedir>\\var")
    return ap


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except (AttributeError, ValueError):
            pass
    args = build_parser().parse_args(argv)
    try:
        if not is_windows():
            raise Refusal("remote-setup.py is the Windows installer; use remote-setup.sh on this host")
        cfg = read_config(args.config)
        if args.uninstall:
            return uninstall(args, cfg)
        return install(args, cfg)
    except Refusal as exc:
        print("PREFLIGHT: %s" % exc, file=sys.stderr)
        return EXIT_REFUSED
    except Exception as exc:
        print("ERROR: %s: %s" % (type(exc).__name__, exc), file=sys.stderr)
        return EXIT_FAILED


if __name__ == "__main__":
    sys.exit(main())
