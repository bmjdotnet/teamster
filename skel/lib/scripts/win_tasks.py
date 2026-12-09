#!/usr/bin/env python3
"""Windows Task Scheduler registration and the codex-hook.cmd launcher.

Used by remote-setup.py at install time. Every Windows call goes through one
injectable runner (argv -> (rc, output)) so the exact argv and XML bytes can be
asserted on any OS.

Design facts (windows-probe P5, P3-live F1):
  * UTF-16 XML registered with `schtasks /create /xml /f`.
  * <UserId> is the SID from `whoami /user`: USERDOMAIN is WORKGROUP inside
    sshd sessions, which schtasks cannot map.
  * Tasks run pythonw.exe directly (no console window, no .cmd wrapper).
  * codex-hook.cmd runs the real python.exe from a space-free <basedir>\\bin.
"""
import ntpath
import os
import re
import subprocess
import sys
import tempfile
from typing import NamedTuple, Optional
from xml.sax.saxutils import escape

TASK_FOLDER = "\\Teamster"

_CMD_UNSAFE = re.compile(r'[%^&|<>()!"\r\n]')
_PAST_START = "2000-01-01T00:00:00"


class WinTasksError(Exception):
    pass


class Task(NamedTuple):
    name: str
    script: str
    interval_minutes: Optional[int] = None
    at_logon: bool = False
    restart_on_failure: bool = False
    description: str = ""


def default_tasks():
    return [
        Task("token-scraper", "token-scraper.py", interval_minutes=1,
             description="Teamster token scraper (every minute)"),
        Task("codex-scraper", "codex-scraper.py", interval_minutes=10,
             description="Teamster Codex scraper (every 10 minutes)"),
        Task("codex-rollout-context", "codex-rollout-context.py", at_logon=True,
             restart_on_failure=True,
             description="Teamster Codex context gauge tailer (at logon)"),
    ]


def default_runner(argv, timeout=60):
    try:
        p = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                           timeout=timeout)
    except FileNotFoundError as e:
        return 127, str(e)
    except subprocess.TimeoutExpired:
        return 124, "timeout after %ss" % timeout
    return p.returncode, p.stdout.decode("utf-8", "replace")


def task_path(name):
    return "%s\\%s" % (TASK_FOLDER, name)


def current_user_sid(runner=None):
    rc, out = (runner or default_runner)(["whoami", "/user", "/fo", "csv", "/nh"])
    if rc != 0:
        return ""
    parts = [x.strip().strip('"') for x in out.strip().split('","')]
    sid = parts[-1].strip('"') if parts else ""
    return sid if sid.startswith("S-1-") else ""


def _interval(minutes):
    if not isinstance(minutes, int) or isinstance(minutes, bool) or minutes < 1:
        raise WinTasksError("interval_minutes must be a positive integer")
    return "PT%dM" % minutes


def build_task_xml(pythonw, script, sid, *, interval_minutes=None, at_logon=False,
                   restart_on_failure=False, description="", workdir=""):
    if not sid:
        raise WinTasksError("could not resolve the user SID")
    if interval_minutes is None and not at_logon:
        raise WinTasksError("task needs interval_minutes or at_logon")
    uid = "<UserId>%s</UserId>" % escape(sid)
    repetition = ""
    if interval_minutes is not None:
        repetition = ("<Repetition><Interval>%s</Interval>"
                      "<StopAtDurationEnd>false</StopAtDurationEnd></Repetition>"
                      % _interval(interval_minutes))
    triggers = ""
    if interval_minutes is not None:
        triggers += ("<TimeTrigger><StartBoundary>%s</StartBoundary><Enabled>true</Enabled>%s</TimeTrigger>"
                     % (_PAST_START, repetition))
    triggers += "<LogonTrigger><Enabled>true</Enabled>%s</LogonTrigger>" % uid
    restart = ("<RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure>"
               if restart_on_failure else "")
    return (
        '<?xml version="1.0" encoding="UTF-16"?>\r\n'
        '<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">\r\n'
        '  <RegistrationInfo><Description>%s</Description></RegistrationInfo>\r\n'
        '  <Triggers>%s</Triggers>\r\n'
        '  <Principals><Principal id="Author">%s<LogonType>InteractiveToken</LogonType>'
        '<RunLevel>LeastPrivilege</RunLevel></Principal></Principals>\r\n'
        '  <Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>'
        '<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>'
        '<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>'
        '<ExecutionTimeLimit>PT0S</ExecutionTimeLimit><StartWhenAvailable>true</StartWhenAvailable>'
        '%s<Enabled>true</Enabled></Settings>\r\n'
        '  <Actions Context="Author"><Exec><Command>%s</Command>'
        '<Arguments>"%s"</Arguments>%s</Exec></Actions>\r\n'
        '</Task>\r\n' % (escape(description), triggers, uid, restart,
                         escape(pythonw), escape(script),
                         "<WorkingDirectory>%s</WorkingDirectory>" % escape(workdir) if workdir else ""))


def xml_bytes(xml):
    return xml.encode("utf-16")


def register(name, xml, runner=None):
    run = runner or default_runner
    fd, path = tempfile.mkstemp(prefix="teamster-task-", suffix=".xml")
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(xml_bytes(xml))
        rc, out = run(["schtasks", "/create", "/tn", task_path(name), "/xml", path, "/f"])
    finally:
        try:
            os.unlink(path)
        except OSError:
            pass
    return {"name": name, "ok": rc == 0, "rc": rc, "detail": out.strip()}


def query_task(name, runner=None):
    rc, out = (runner or default_runner)(["schtasks", "/query", "/tn", task_path(name)])
    return {"exists": rc == 0, "rc": rc, "out": out}


def list_tasks(runner=None):
    rc, out = (runner or default_runner)(["schtasks", "/query", "/fo", "csv", "/nh"])
    if rc != 0:
        return []
    prefix = TASK_FOLDER + "\\"
    names = []
    for line in out.splitlines():
        first = line.split('","', 1)[0].strip().strip('"')
        if first.lower().startswith(prefix.lower()):
            names.append(first[len(prefix):])
    return sorted(set(names))


def run_task(name, runner=None):
    rc, out = (runner or default_runner)(["schtasks", "/run", "/tn", task_path(name)])
    return {"name": name, "ok": rc == 0, "rc": rc, "detail": out.strip()}


def _is_running(name, run):
    rc, out = run(["schtasks", "/query", "/tn", task_path(name), "/fo", "csv", "/nh"])
    if rc != 0:
        return False
    fields = [x.strip().strip('"') for x in out.strip().splitlines()[0].split('","')] if out.strip() else []
    return len(fields) >= 3 and fields[2].lower() == "running"


def end_task(name, runner=None):
    run = runner or default_runner
    if not query_task(name, run)["exists"]:
        return {"name": name, "ok": True, "rc": 0, "detail": "absent"}
    rc, out = run(["schtasks", "/end", "/tn", task_path(name)])
    if rc != 0 and not _is_running(name, run):
        return {"name": name, "ok": True, "rc": rc, "detail": "not running"}
    return {"name": name, "ok": rc == 0, "rc": rc, "detail": out.strip()}


def delete(name, runner=None):
    run = runner or default_runner
    if not query_task(name, run)["exists"]:
        return {"name": name, "ok": True, "rc": 0, "detail": "absent"}
    rc, out = run(["schtasks", "/delete", "/tn", task_path(name), "/f"])
    return {"name": name, "ok": rc == 0, "rc": rc, "detail": out.strip()}


def ensure_tasks(basedir, pythonw, tasks=None, *, runner=None, sid=None):
    if not ntpath.isabs(pythonw) or not pythonw.lower().endswith("pythonw.exe"):
        raise WinTasksError("pythonw must be an absolute path to pythonw.exe: %r" % pythonw)
    run = runner or default_runner
    if sid is None:
        sid = current_user_sid(run)
    if not sid:
        return [{"name": t.name, "ok": False, "rc": -1, "detail": "could not resolve the user SID"}
                for t in (default_tasks() if tasks is None else tasks)]
    results = []
    for t in (default_tasks() if tasks is None else tasks):
        script = ntpath.join(basedir, "lib", "scripts", t.script)
        xml = build_task_xml(pythonw, script, sid, interval_minutes=t.interval_minutes,
                             at_logon=t.at_logon, restart_on_failure=t.restart_on_failure,
                             description=t.description, workdir=basedir)
        results.append(register(t.name, xml, run))
    return results


def remove_tasks(names=None, *, runner=None):
    run = runner or default_runner
    whole = names is None
    if whole:
        names = sorted(set(list_tasks(run)) | {t.name for t in default_tasks()})
    results = [delete(n, run) for n in names]
    if whole and all(r["ok"] for r in results):
        rc, out = run(["powershell", "-NoProfile", "-Command",
                       "try{$s=New-Object -ComObject Schedule.Service;$s.Connect();"
                       "try{$null=$s.GetFolder('%s')}catch{exit 0};"
                       "$s.GetFolder('\\').DeleteFolder('%s',0)}catch{exit 1}" % (TASK_FOLDER, TASK_FOLDER.lstrip("\\"))])
        results.append({"name": TASK_FOLDER + " (folder)", "ok": rc == 0, "rc": rc, "detail": out.strip()})
    return results


def check_basedir(basedir):
    if not basedir or " " in basedir or "\t" in basedir:
        raise WinTasksError("basedir must not contain spaces: %r" % basedir)
    try:
        basedir.encode("ascii")
    except UnicodeEncodeError:
        raise WinTasksError("basedir must be ASCII: %r" % basedir)
    if _CMD_UNSAFE.search(basedir):
        raise WinTasksError("basedir contains characters unsafe in a .cmd file: %r" % basedir)


def write_codex_hook_cmd(basedir, python_exe, hook_script=None):
    check_basedir(basedir)
    if not ntpath.isabs(python_exe) or not python_exe.lower().endswith("python.exe"):
        raise WinTasksError("python_exe must be an absolute path to python.exe: %r" % python_exe)
    for label, val in (("python_exe", python_exe), ("hook_script", hook_script or "")):
        try:
            val.encode("ascii")
        except UnicodeEncodeError:
            raise WinTasksError("%s must be ASCII: %r" % (label, val))
        if _CMD_UNSAFE.search(val):
            raise WinTasksError("%s contains characters unsafe in a .cmd file: %r" % (label, val))
    hook = hook_script or ntpath.join(basedir, "lib", "hook", "codex-hook.py")
    body = "@echo off\r\n\"%s\" \"%s\" %%*\r\nexit /b %%ERRORLEVEL%%\r\n" % (python_exe, hook)
    bindir = os.path.join(basedir, "bin")
    os.makedirs(bindir, exist_ok=True)
    path = os.path.join(bindir, "codex-hook.cmd")
    with open(path, "wb") as f:
        f.write(body.encode("ascii"))
    return path


if __name__ == "__main__":
    sys.stderr.write("win_tasks is a library for remote-setup.py\n")
    sys.exit(2)
