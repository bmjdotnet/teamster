"""Tests for remote-setup.py, the Windows orchestrator.

Nothing here runs on Windows. The platform check, python/pythonw resolution,
icacls and Task Scheduler are driven through patched seams (is_windows,
run_child, a fake win_tasks); what is NOT exercised is the real schtasks,
icacls, whoami, WindowsApps and elevated-ssh behaviour. Those need a live host.
"""
import contextlib
import importlib.util
import io
import json
import os
import shutil
import socket
import sys
import tempfile
import types
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location("remote_setup_py", os.path.join(HERE, "remote-setup.py"))
rs = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(rs)

SERVER = "hub.example.com:9125"
STAGE_FILES = (
    "lib/hook/teamster.py", "lib/hook/codex-hook.py",
    "lib/scripts/remote-claude-setup.py", "lib/scripts/remote-codex-setup.py", "lib/scripts/win_tasks.py",
    "lib/plugin/skills/a/SKILL.md", "lib/.claude-plugin/marketplace.json",
    "lib/codex-plugin/skills/c.md", "lib/claude-md-block.json", "bin/token-scraper", "bin/codex-scraper",
    "VERSION", "lib/claude-mod-floor", "lib/scripts/teamster-statusline.py", "lib/scripts/mod-floor.py",
    "lib/scripts/claude-md-merge.py", "lib/scripts/codex-rollout-context.py",
)


REAL_CHECK_HUB = rs.check_hub

class FakeTask:
    INTERVALS = {"token-scraper": 1, "codex-scraper": 10}

    def __init__(self, name):
        self.name = "\\Teamster\\" + name
        self.interval_minutes = self.INTERVALS.get(name)


class FakeWinTasks(types.SimpleNamespace):
    class WinTasksError(Exception):
        pass

    def __init__(self, log):
        super().__init__(log=log, sid="S-1-5-21-1-2-3-1001", bad_basedir=False, ensure_ok=True,
                         running=("token-scraper", "codex-rollout-context"))

    def check_basedir(self, basedir):
        self.log.append(("check_basedir", basedir))
        if self.bad_basedir:
            raise self.WinTasksError("basedir %r contains a space" % basedir)

    def default_tasks(self):
        return [FakeTask(n) for n in ("token-scraper", "codex-scraper", "codex-rollout-context")]

    def ensure_tasks(self, basedir, pythonw, tasks=None):
        self.log.append(("ensure_tasks", basedir, pythonw, [t.name for t in tasks]))
        return [{"name": t.name, "ok": self.ensure_ok, "rc": 0, "detail": "" if self.ensure_ok else "denied"}
                for t in tasks]

    def query_task(self, name, runner=None):
        self.log.append(("query_task", name))
        running = self.running and name.rsplit("\\", 1)[-1] in self.running
        return {"exists": True, "rc": 0, "out": "Status: Running" if running else "Status: Ready"}

    def end_task(self, name, runner=None):
        self.log.append(("end_task", name))
        return {"name": name, "ok": True, "rc": 0, "detail": ""}

    def run_task(self, name, runner=None):
        self.log.append(("run_task", name))
        return {"name": name, "ok": True, "rc": 0, "detail": ""}

    def remove_tasks(self, names=None):
        self.log.append(("remove_tasks", None if names is None else list(names)))
        return [{"name": n, "ok": True, "rc": 0, "detail": ""} for n in (names or ["\\Teamster\\token-scraper"])]

    def current_user_sid(self, runner=None):
        return self.sid

    def write_codex_hook_cmd(self, basedir, python_exe, hook_script=None):
        path = os.path.join(basedir, "bin", "codex-hook.cmd")
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write("@echo off\r\n")
        self.log.append(("write_codex_hook_cmd", path))
        return path


class Base(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="rsp-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.stage = os.path.join(self.root, "stage")
        self.basedir = os.path.join(self.root, "teamster")
        self.home = os.path.join(self.root, "home")
        os.makedirs(self.home)
        for rel in STAGE_FILES:
            p = os.path.join(self.stage, *rel.split("/"))
            os.makedirs(os.path.dirname(p), exist_ok=True)
            with open(p, "w") as f:
                f.write("1.2.3\n" if rel == "VERSION" else "x")
        self.pydir = os.path.join(self.root, "Python313")
        os.makedirs(self.pydir)
        self.python = os.path.join(self.pydir, "python.exe")
        for n in ("python.exe", "pythonw.exe"):
            open(os.path.join(self.pydir, n), "w").close()
        self.log = []
        self.hub_checks = []
        self.hub_up = True
        self.wt = FakeWinTasks(self.log)
        self.calls = []
        self.status = {"claude": ("wired", 0, ""), "codex": ("wired", 0, ""),
                       "claude_check": ("wired", 0, ""), "codex_check": ("wired", 0, "")}
        self.elevated = False
        self.config = os.path.join(self.root, "setup-config.json")
        self.write_config({"server": SERVER, "codex_mode": "auto", "otel_codex_port": "", "otel_environment": "",
                           "version": "9.9.9"})
        patches = [
            mock.patch.object(rs, "is_windows", lambda: True),
            mock.patch.object(rs, "_win_tasks", self.wt),
            mock.patch.object(rs, "run_child", self.fake_run),
            mock.patch.object(rs, "short_host", lambda: "BOX"),
            mock.patch.object(rs, "check_hub", self.fake_hub),
            mock.patch.object(rs, "START_SETTLE_SECONDS", 0),
            mock.patch.object(sys, "executable", self.python),
            mock.patch.dict(os.environ, {"HOME": self.home, "USERPROFILE": self.home}),
            mock.patch.object(rs, "HERE", os.path.join(self.stage, "lib", "scripts")),
        ]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        for var in ("CLAUDE_CONFIG_DIR", "CODEX_HOME"):
            os.environ.pop(var, None)

    def fake_hub(self, server):
        self.hub_checks.append(server)
        return self.hub_up, "HTTP 200" if self.hub_up else "URLError: refused"

    def write_config(self, doc, raw=None):
        with open(self.config, "wb") as f:
            f.write(raw if raw is not None else json.dumps(doc).encode("utf-8"))

    def fake_run(self, argv, env=None, timeout=900, input_bytes=None):
        self.calls.append(list(argv))
        joined = " ".join(argv)
        if argv[0] == "whoami":
            return 0, ("Mandatory Label\\High Mandatory Level  Label  S-1-16-12288  \n"
                       if self.elevated else "Mandatory Label\\Medium Mandatory Level  S-1-16-8192\n"), ""
        if argv[0] == "icacls":
            return 0, "", ""
        for kind, key in (("claude", "CLAUDE_STATUS"), ("codex", "CODEX_STATUS")):
            if "remote-%s-setup.py" % kind in joined:
                slot = kind + ("_check" if "--check-only" in argv else "")
                status, rc, err = self.status[slot]
                if "--uninstall" in argv:
                    return 0, "%s=removed\n" % key, ""
                return rc, "%s=%s\n" % (key, status), err
        if argv[0] == self.python and argv[1].endswith("teamster.py"):
            return 0, "", ""
        return 0, "", ""

    def run_main(self, *extra):
        argv = ["--stage", self.stage, "--config", self.config, "--basedir", self.basedir] + list(extra)
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = rs.main(argv)
        return rc, out.getvalue(), err.getvalue()

    def child_calls(self, kind, flag=None):
        out = []
        for c in self.calls:
            if any("remote-%s-setup.py" % kind in a for a in c) and (flag is None or flag in c):
                out.append(c)
        return out


class PreflightTests(Base):
    def assertRefused(self, *extra, text=""):
        rc, out, err = self.run_main(*extra)
        self.assertEqual(rc, rs.EXIT_REFUSED, out + err)
        self.assertTrue(err.startswith("PREFLIGHT:"), err)
        self.assertIn(text, err)
        self.assertFalse(os.path.exists(self.basedir), "a refusal must not change anything")
        return err

    def test_non_windows_is_refused(self):
        with mock.patch.object(rs, "is_windows", lambda: False):
            self.assertRefused(text="remote-setup.sh")

    def test_old_python_is_refused(self):
        with mock.patch.object(sys, "version_info", (3, 9, 13, "final", 0)):
            self.assertRefused(text="3.11")

    def test_store_python_is_refused(self):
        store = os.path.join(self.root, "AppData", "Local", "Microsoft", "WindowsApps", "python.exe")
        os.makedirs(os.path.dirname(store))
        open(store, "w").close()
        open(os.path.join(os.path.dirname(store), "pythonw.exe"), "w").close()
        with mock.patch.object(sys, "executable", store):
            self.assertRefused(text="WindowsApps")

    def test_missing_pythonw_is_refused(self):
        os.unlink(os.path.join(self.pydir, "pythonw.exe"))
        self.assertRefused(text="pythonw.exe")

    def test_space_in_basedir_is_refused_with_a_hint(self):
        self.wt.bad_basedir = True
        err = self.assertRefused(text="space")
        self.assertIn("C:\\teamster", err)

    def test_incomplete_stage_is_refused(self):
        os.unlink(os.path.join(self.stage, "lib", "scripts", "win_tasks.py"))
        self.assertRefused(text="win_tasks.py")

    def test_every_file_a_later_step_needs_is_checked_in_preflight(self):
        for rel in ("lib/claude-mod-floor", "lib/scripts/teamster-statusline.py", "lib/scripts/mod-floor.py",
                    "lib/scripts/claude-md-merge.py", "lib/scripts/codex-rollout-context.py"):
            with self.subTest(missing=rel):
                path = os.path.join(self.stage, *rel.split("/"))
                os.rename(path, path + ".off")
                try:
                    self.assertRefused(text=rel.split("/")[-1])
                finally:
                    os.rename(path + ".off", path)

    def test_bad_server_is_refused(self):
        self.write_config({"server": "no-port"})
        self.assertRefused(text="host:port")

    def test_claude_floor_refusal_happens_before_any_change(self):
        self.status["claude_check"] = ("refused", 3, "FLOOR: Claude Code 2.1.200 is below 2.1.336")
        self.assertRefused(text="2.1.200")
        self.assertEqual(self.child_calls("codex"), [], "codex must not even be probed after a refusal")

    def test_codex_floor_refusal_happens_before_any_change(self):
        self.status["codex_check"] = ("refused", 3, "FLOOR: codex 0.170.0 is below 0.174.0")
        self.assertRefused(text="0.170.0")

    def test_runtime_that_cannot_answer_the_check_is_a_refusal(self):
        self.status["claude_check"] = ("wired", 1, "Traceback: boom")
        self.assertRefused(text="boom")

    def test_missing_config_file_is_refused(self):
        os.unlink(self.config)
        self.assertRefused(text="--config")

    def test_absent_runtime_is_skipped_not_refused(self):
        self.status["claude_check"] = ("skipped", 0, "")
        self.status["claude"] = ("skipped", 0, "")
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0, out + err)

    def test_dry_run_changes_nothing(self):
        rc, out, err = self.run_main("--dry-run")
        self.assertEqual(rc, 0, err)
        self.assertIn("[dry-run]", out)
        self.assertFalse(os.path.exists(self.basedir))
        self.assertEqual([e for e in self.log if e[0] in ("ensure_tasks", "write_codex_hook_cmd")], [])


class InstallTests(Base):
    def test_full_install(self):
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0, out + err)
        for rel in ("lib/hook/teamster.py", "lib/plugin/skills/a/SKILL.md", "bin/codex-hook.cmd"):
            self.assertTrue(os.path.exists(os.path.join(self.basedir, *rel.split("/"))), rel)
        with open(os.path.join(self.basedir, "VERSION")) as f:
            self.assertEqual(f.read(), "9.9.9\n")
        self.assertIn("==> Installed.", out)

    def test_version_falls_back_to_the_stage_file(self):
        self.write_config({"server": SERVER})
        self.assertEqual(self.run_main()[0], 0)
        with open(os.path.join(self.basedir, "VERSION")) as f:
            self.assertEqual(f.read(), "1.2.3\n")

    def test_scraper_py_copies_are_made_when_not_staged(self):
        self.assertEqual(self.run_main()[0], 0)
        for n in ("token-scraper", "codex-scraper"):
            self.assertTrue(os.path.isfile(os.path.join(self.basedir, "lib", "scripts", n + ".py")), n)

    def test_plugin_trees_are_replaced_not_merged(self):
        stale = os.path.join(self.basedir, "lib", "plugin", "skills", "gone", "SKILL.md")
        os.makedirs(os.path.dirname(stale))
        open(stale, "w").close()
        old_init = os.path.join(self.basedir, "lib", "plugin", "skills", "init")
        os.makedirs(old_init)
        self.assertEqual(self.run_main()[0], 0)
        self.assertFalse(os.path.exists(stale))
        self.assertFalse(os.path.exists(old_init))
        self.assertTrue(os.path.exists(os.path.join(self.basedir, "lib", "plugin", "skills", "a", "SKILL.md")))

    def test_user_files_outside_the_replaced_trees_survive(self):
        keep = os.path.join(self.basedir, "var", "scraper-cursors.json")
        os.makedirs(os.path.dirname(keep))
        with open(keep, "w") as f:
            f.write("{}")
        self.assertEqual(self.run_main()[0], 0)
        self.assertTrue(os.path.exists(keep))

    def test_remote_json_matches_the_contract(self):
        self.assertEqual(self.run_main()[0], 0)
        path = os.path.join(self.basedir, "etc", "teamster-remote.json")
        with open(path, "rb") as f:
            raw = f.read()
        self.assertFalse(raw.startswith(b"\xef\xbb\xbf"))
        self.assertNotIn(b"\r", raw)
        doc = json.loads(raw)
        self.assertEqual(doc["version"], 1)
        self.assertEqual(doc["hub_url"], "http://%s/event" % SERVER)
        self.assertEqual(doc["host"], "BOX", "host is written verbatim, not lowercased")
        self.assertEqual(doc["basedir"], self.basedir)
        self.assertEqual(doc["written_by"], "remote-setup")
        self.assertRegex(doc["written_at"], r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$")
        self.assertNotIn("codex_otel_port", doc)
        self.assertFalse([n for n in os.listdir(os.path.dirname(path)) if n.endswith(".tmp")])

    def test_remote_json_carries_the_otel_port_and_forwards_it_to_codex(self):
        self.write_config({"server": SERVER, "otel_codex_port": "4329", "otel_environment": "prod"})
        self.assertEqual(self.run_main()[0], 0)
        with open(os.path.join(self.basedir, "etc", "teamster-remote.json")) as f:
            self.assertEqual(json.load(f)["codex_otel_port"], 4329)
        argv = self.child_calls("codex", None)[-1]
        self.assertEqual(argv[argv.index("--otel-codex-port") + 1], "4329")
        self.assertEqual(argv[argv.index("--otel-environment") + 1], "prod")

    def test_config_with_a_bom_is_read(self):
        self.write_config(None, raw=b"\xef\xbb\xbf" + json.dumps({"server": SERVER}).encode())
        self.assertEqual(self.run_main()[0], 0)

    def test_hook_launcher_is_written_before_the_codex_setup_runs(self):
        order = []
        real_write = self.wt.write_codex_hook_cmd
        self.wt.write_codex_hook_cmd = lambda *a, **k: (order.append("launcher"), real_write(*a, **k))[1]
        base_run = self.fake_run

        def spy(argv, **kw):
            if any("remote-codex-setup.py" in a for a in argv) and "--check-only" not in argv:
                order.append("codex")
            return base_run(argv, **kw)

        with mock.patch.object(rs, "run_child", spy):
            self.assertEqual(self.run_main()[0], 0)
        self.assertEqual(order, ["launcher", "codex"])

    def test_codex_argv_carries_python_and_the_launcher(self):
        self.assertEqual(self.run_main()[0], 0)
        argv = self.child_calls("codex")[-1]
        self.assertEqual(argv[0], self.python)
        self.assertEqual(argv[argv.index("--python3") + 1], self.python)
        self.assertEqual(argv[argv.index("--hook-launcher-windows") + 1],
                         os.path.join(self.basedir, "bin", "codex-hook.cmd"))
        self.assertEqual(argv[argv.index("--teamster-dir") + 1], self.basedir)
        self.assertIn(os.path.join(self.basedir, "lib", "scripts"), argv[1], "runs the installed copy")

    def test_claude_argv(self):
        self.assertEqual(self.run_main()[0], 0)
        argv = self.child_calls("claude")[-1]
        self.assertEqual(argv[argv.index("--host") + 1], "BOX")
        self.assertEqual(argv[argv.index("--python") + 1], self.python)
        self.assertEqual(argv[argv.index("--server") + 1], SERVER)
        self.assertEqual(argv[argv.index("--claude-mode") + 1], "auto")

    def test_all_tasks_registered_when_codex_wired(self):
        self.assertEqual(self.run_main()[0], 0)
        ens = [e for e in self.log if e[0] == "ensure_tasks"][-1]
        self.assertEqual(ens[2], os.path.join(self.pydir, "pythonw.exe"))
        self.assertEqual(sorted(n.rsplit("\\", 1)[-1] for n in ens[3]),
                         ["codex-rollout-context", "codex-scraper", "token-scraper"])
        self.assertEqual([e for e in self.log if e[0] == "remove_tasks"], [])

    def test_tasks_are_started_once_so_they_do_not_wait_for_the_next_logon(self):
        self.assertEqual(self.run_main()[0], 0)
        ran = sorted(e[1].rsplit("\\", 1)[-1] for e in self.log if e[0] == "run_task")
        self.assertEqual(ran, ["codex-rollout-context", "token-scraper"])
        order = [e[0] for e in self.log]
        self.assertLess(order.index("ensure_tasks"), order.index("run_task"))

    def test_nothing_is_started_for_a_task_that_failed_to_register(self):
        self.wt.ensure_ok = False
        self.run_main()
        self.assertEqual([e for e in self.log if e[0] == "run_task"], [])

    def test_only_the_token_scraper_when_codex_is_absent_and_stale_codex_tasks_go(self):
        self.status["codex_check"] = ("skipped", 0, "")
        self.status["codex"] = ("skipped", 0, "")
        self.assertEqual(self.run_main()[0], 0)
        ens = [e for e in self.log if e[0] == "ensure_tasks"][-1]
        self.assertEqual([n.rsplit("\\", 1)[-1] for n in ens[3]], ["token-scraper"])
        rem = [e for e in self.log if e[0] == "remove_tasks"][-1]
        self.assertEqual(sorted(n.rsplit("\\", 1)[-1] for n in rem[1]), ["codex-rollout-context", "codex-scraper"])
        self.assertEqual([e for e in self.log if e[0] == "write_codex_hook_cmd"], [])
        self.assertEqual([e[1].rsplit("\\", 1)[-1] for e in self.log if e[0] == "run_task"], ["token-scraper"])

    def test_a_failing_runtime_setup_fails_the_install_after_the_rest_ran(self):
        self.status["codex"] = ("wired", 1, "boom")
        rc, out, err = self.run_main()
        self.assertEqual(rc, rs.EXIT_FAILED)
        self.assertIn("codex setup exited 1", err)
        self.assertTrue([e for e in self.log if e[0] == "ensure_tasks"], "later steps still ran")

    def test_some_task_failures_warn_all_failures_fail(self):
        self.wt.ensure_ok = False
        rc, out, err = self.run_main()
        self.assertEqual(rc, rs.EXIT_FAILED)
        self.assertIn("no scheduled task could be registered", err)

    def test_running_tasks_are_stopped_before_files_are_replaced_and_before_they_are_started(self):
        order = []
        real_copy = rs.copy_layout

        def spy_copy(*a, **k):
            order.append("copy")
            return real_copy(*a, **k)

        with mock.patch.object(rs, "copy_layout", spy_copy):
            self.assertEqual(self.run_main()[0], 0)
        names = [e[0] for e in self.log]
        self.assertEqual(order, ["copy"])
        self.assertIn("end_task", names)
        self.assertLess(names.index("end_task"), names.index("ensure_tasks"))
        self.assertLess(max(i for i, n in enumerate(names) if n == "end_task"), names.index("run_task"))

    def test_task_start_results_and_the_logon_caveat_are_printed(self):
        rc, out, err = self.run_main()
        self.assertIn("start \\Teamster\\token-scraper: ok (a repeating one-shot", out)

    def test_hub_reachability_is_reported_and_no_event_is_sent(self):
        # check_hub is stubbed, so any connection attempted here is something else
        # talking to the hub (an install event, say): parity with remote-setup.sh is
        # that there is none. Tripping socket.connect catches every in-process
        # path (urllib, an opener, http.client, a raw socket), not just urlopen.
        with mock.patch.object(socket.socket, "connect",
                               side_effect=AssertionError("unexpected network connection")) as connect:
            rc, out, err = self.run_main()
        self.assertEqual(rc, 0)
        self.assertEqual(self.hub_checks, [SERVER])
        self.assertIn("hub reachable: yes (HTTP 200)", out)
        self.assertFalse(connect.called, "no install event: parity with remote-setup.sh")
        self.assertEqual([c for c in self.calls if len(c) > 1 and c[1].endswith("teamster.py")], [])

    def test_an_unreachable_hub_is_a_warning(self):
        self.hub_up = False
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0, "the hub may legitimately be down during an install")
        self.assertIn("hub reachable: no (URLError: refused)", out)
        self.assertIn("did not answer", err)

    def test_check_hub_treats_non_2xx_as_unreachable(self):
        import urllib.error
        err = urllib.error.HTTPError("u", 503, "x", {}, None)
        with mock.patch.object(rs.urllib.request, "urlopen", side_effect=err):
            self.assertEqual(REAL_CHECK_HUB("h:1"), (False, "HTTP 503"))

    def test_one_shot_scrapers_are_scheduled_never_pending(self):
        self.wt.running = ()
        rc, out, err = self.run_main()
        self.assertIn("Scheduled: token-scraper (every 1 min), codex-scraper (every 10 min).", out)
        self.assertIn("Running now: none. Pending (start at next logon): codex-rollout-context.", out)
        self.assertNotIn("Pending (start at next logon): token-scraper", out)
        self.assertNotIn("token-scraper: ok, not running", out)
        self.assertIn("codex-rollout-context is not running: it starts at your next logon; if you are logged on now, check", out)
        self.assertIn("codex-rollout-context.log", out)
        self.assertNotIn("==> Done", out)

    def test_scheduled_intervals_come_from_win_tasks(self):
        FakeTask.INTERVALS = {"token-scraper": 3, "codex-scraper": 7}
        self.addCleanup(setattr, FakeTask, "INTERVALS", {"token-scraper": 1, "codex-scraper": 10})
        rc, out, err = self.run_main()
        self.assertIn("Scheduled: token-scraper (every 3 min), codex-scraper (every 7 min).", out)

    def test_a_running_tailer_is_reported_running(self):
        self.wt.running = ("codex-rollout-context",)
        rc, out, err = self.run_main()
        self.assertIn("Running now: codex-rollout-context. Pending (start at next logon): none.", out)
        self.assertNotIn("is not running", out)

    def test_task_state_is_queried_after_the_start(self):
        self.assertEqual(self.run_main()[0], 0)
        names = [e[0] for e in self.log]
        self.assertLess(names.index("run_task"), names.index("query_task"))

    def test_files_that_cannot_be_replaced_are_reported(self):
        with mock.patch.object(rs, "rmtree_force", lambda p: [os.path.join(p, "locked.md")]):
            os.makedirs(os.path.join(self.basedir, "lib", "plugin"))
            rc, out, err = self.run_main()
        self.assertEqual(rc, 0)
        self.assertIn("could not be replaced", err)

    def test_rerun_is_idempotent(self):
        self.assertEqual(self.run_main()[0], 0)
        first = sorted(os.path.relpath(os.path.join(d, f), self.basedir)
                       for d, _s, fs in os.walk(self.basedir) for f in fs)
        self.assertEqual(self.run_main()[0], 0)
        second = sorted(os.path.relpath(os.path.join(d, f), self.basedir)
                        for d, _s, fs in os.walk(self.basedir) for f in fs)
        self.assertEqual(first, second)

    def test_running_the_installed_tree_in_place_skips_the_copy(self):
        self.assertEqual(self.run_main()[0], 0)
        # The plugin trees are wiped before a normal copy; in place, that would
        # delete the only copy of them, so they must survive untouched.
        kept = [os.path.join(self.basedir, *rel.split("/"))
                for rel in ("lib/plugin/skills/a/SKILL.md", "lib/.claude-plugin/marketplace.json",
                            "lib/codex-plugin/skills/c.md")]
        for p in kept:
            with open(p, "w") as f:
                f.write("keep")
        argv = ["--stage", self.basedir, "--config", self.config, "--basedir", self.basedir]
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            self.assertEqual(rs.main(argv + []), 0, err.getvalue())
        for p in kept:
            with open(p) as f:
                self.assertEqual(f.read(), "keep", p)


class OwnershipTests(Base):
    def icacls(self):
        return [c for c in self.calls if c[0] == "icacls"]

    def test_not_elevated_changes_no_ownership(self):
        self.assertEqual(self.run_main()[0], 0)
        self.assertEqual(self.icacls(), [])

    def test_elevated_resets_owner_and_acl_for_what_we_wrote(self):
        self.elevated = True
        claude = os.path.join(self.home, ".claude")
        codex = os.path.join(self.home, ".codex")
        os.makedirs(claude)
        os.makedirs(codex)
        for p in (os.path.join(claude, "settings.json"), os.path.join(codex, "config.toml")):
            open(p, "w").close()
        self.assertEqual(self.run_main()[0], 0)
        calls = self.icacls()
        owner = {c[1] for c in calls if c[2] == "/setowner"}
        grant = {c[1] for c in calls if c[2] == "/grant"}
        want = {self.basedir, os.path.join(claude, "settings.json"), os.path.join(codex, "config.toml")}
        self.assertTrue(want <= owner, owner)
        self.assertEqual(owner, grant)
        so = [c for c in calls if c[2] == "/setowner"][0]
        self.assertEqual(so[3], "*S-1-5-21-1-2-3-1001")
        base = [c for c in calls if c[1] == self.basedir and c[2] == "/setowner"][0]
        self.assertIn("/T", base)
        self.assertNotIn(os.path.join(self.home, ".claude", "projects"), owner, "session data is never touched")
        grants = {c[1]: c[3] for c in calls if c[2] == "/grant"}
        self.assertEqual(grants[self.basedir], "*S-1-5-21-1-2-3-1001:(OI)(CI)F")
        for plain in (claude, codex, os.path.join(claude, "settings.json")):
            self.assertEqual(grants[plain], "*S-1-5-21-1-2-3-1001:F",
                             "a non-recursive entry must not grant an inheritable ACE")

    def test_missing_paths_are_skipped(self):
        self.elevated = True
        self.assertEqual(self.run_main()[0], 0)
        self.assertEqual({c[1] for c in self.icacls()}, {self.basedir})

    def test_claude_config_dir_is_honoured(self):
        self.elevated = True
        alt = os.path.join(self.root, "altclaude")
        os.makedirs(alt)
        open(os.path.join(alt, "settings.json"), "w").close()
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": alt}):
            self.assertEqual(self.run_main()[0], 0)
        self.assertIn(os.path.join(alt, "settings.json"), {c[1] for c in self.icacls()})

    def test_claude_json_under_a_custom_config_dir_is_covered_and_nothing_else_is_recursed(self):
        self.elevated = True
        alt = os.path.join(self.root, "altclaude")
        os.makedirs(os.path.join(alt, "projects"))
        for n in (".claude.json", "settings.json"):
            open(os.path.join(alt, n), "w").close()
        open(os.path.join(self.home, ".claude.json"), "w").close()
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": alt}):
            self.assertEqual(self.run_main()[0], 0)
        owned = {c[1] for c in self.icacls() if c[2] == "/setowner"}
        self.assertIn(os.path.join(alt, ".claude.json"), owned)
        self.assertIn(os.path.join(self.home, ".claude.json"), owned)
        recursive = {c[1] for c in self.icacls() if c[2] == "/setowner" and "/T" in c}
        self.assertTrue(recursive <= {self.basedir, os.path.join(alt, "plugins"),
                                      os.path.join(self.home, ".codex", "skills")}, recursive)
        self.assertNotIn(self.home, recursive)

    def test_orchestrator_does_not_run_the_mod_floor_itself(self):
        self.assertEqual(self.run_main()[0], 0)
        self.assertEqual([c for c in self.calls if any("mod-floor" in a for a in c)], [])

    def test_icacls_failure_warns_but_does_not_fail_the_install(self):
        self.elevated = True
        base = self.fake_run

        def failing(argv, **kw):
            if argv[0] == "icacls":
                return 5, "", "Access is denied."
            return base(argv, **kw)

        with mock.patch.object(rs, "run_child", failing):
            rc, out, err = self.run_main()
        self.assertEqual(rc, 0, err)
        self.assertIn("could not reset ownership", err)

    def test_unknown_sid_leaves_ownership_alone_with_a_warning(self):
        self.elevated = True
        self.wt.sid = ""
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0)
        self.assertIn("SID is unknown", err)
        self.assertEqual(self.icacls(), [])


class UninstallTests(Base):
    def test_uninstall_removes_tasks_wiring_and_files_but_keeps_var(self):
        self.assertEqual(self.run_main()[0], 0)
        with open(os.path.join(self.basedir, "var", "cursors.json"), "w") as f:
            f.write("{}")
        self.calls.clear()
        self.log.clear()
        rc, out, err = self.run_main("--uninstall")
        self.assertEqual(rc, 0, out + err)
        self.assertEqual([e for e in self.log if e[0] == "remove_tasks"], [("remove_tasks", None)])
        self.assertTrue(self.child_calls("codex", "--uninstall"))
        self.assertTrue(self.child_calls("claude", "--uninstall"))
        self.assertFalse(os.path.exists(os.path.join(self.basedir, "lib")))
        self.assertFalse(os.path.exists(os.path.join(self.basedir, "bin")))
        self.assertFalse(os.path.exists(os.path.join(self.basedir, "etc")))
        self.assertTrue(os.path.exists(os.path.join(self.basedir, "var", "cursors.json")))

    def test_uninstall_runs_the_runtime_undo_before_deleting_their_scripts(self):
        self.assertEqual(self.run_main()[0], 0)
        seen = []
        base = self.fake_run

        def spy(argv, **kw):
            if "--uninstall" in argv:
                script = [a for a in argv if a.endswith("-setup.py")][0]
                seen.append(os.path.exists(script))
            return base(argv, **kw)

        with mock.patch.object(rs, "run_child", spy):
            self.assertEqual(self.run_main("--uninstall")[0], 0)
        self.assertEqual(seen, [True, True])

    def test_purge_also_removes_var_and_the_empty_basedir(self):
        self.assertEqual(self.run_main()[0], 0)
        self.assertEqual(self.run_main("--uninstall", "--purge")[0], 0)
        self.assertFalse(os.path.exists(self.basedir))

    def test_uninstall_without_an_install_is_a_clean_noop(self):
        rc, out, err = self.run_main("--uninstall")
        self.assertEqual(rc, 0, out + err)

    def test_uninstall_does_not_need_a_config_file(self):
        self.assertEqual(self.run_main()[0], 0)
        os.unlink(self.config)
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            self.assertEqual(rs.main(["--uninstall", "--basedir", self.basedir]), 0, err.getvalue())

    def test_failed_runtime_undo_keeps_the_files_their_wiring_points_at(self):
        self.assertEqual(self.run_main()[0], 0)
        base = self.fake_run

        def failing(argv, **kw):
            if "--uninstall" in argv and any("claude" in a for a in argv):
                return 3, "", "FLOOR: too old"
            return base(argv, **kw)

        self.log.clear()
        with mock.patch.object(rs, "run_child", failing):
            rc, out, err = self.run_main("--uninstall")
        self.assertEqual(rc, rs.EXIT_FAILED)
        self.assertIn("claude --uninstall exited 3", err)
        self.assertIn("re-run --uninstall", err)
        self.assertTrue(os.path.isdir(os.path.join(self.basedir, "lib")), "hooks still point into lib")
        self.assertEqual([e for e in self.log if e[0] == "remove_tasks"], [("remove_tasks", None)])
        rc2, out2, err2 = self.run_main("--uninstall")
        self.assertEqual(rc2, 0, err2)
        self.assertFalse(os.path.exists(os.path.join(self.basedir, "lib")))

    def _uninstall_with(self, kind, status, rc=0, text=""):
        self.assertEqual(self.run_main()[0], 0)
        base = self.fake_run

        def custom(argv, **kw):
            if "--uninstall" in argv and any("remote-%s-setup.py" % kind in a for a in argv):
                key = "CLAUDE_STATUS" if kind == "claude" else "CODEX_STATUS"
                return rc, "%s=%s\n%s" % (key, status, text), ""
            return base(argv, **kw)

        with mock.patch.object(rs, "run_child", custom):
            return self.run_main("--uninstall")

    def test_partial_uninstall_deletes_lib_and_prints_the_manual_cleanup(self):
        rc, out, err = self._uninstall_with("claude", "partial", 0,
                                            "claude mcp remove --scope user wms\n")
        self.assertEqual(rc, 0, err)
        self.assertFalse(os.path.exists(os.path.join(self.basedir, "lib")))
        self.assertIn("manual cleanup", out)
        self.assertIn("claude mcp remove --scope user wms", out.split("manual cleanup")[1])

    def test_failed_status_keeps_lib_even_with_exit_zero(self):
        rc, out, err = self._uninstall_with("codex", "failed", 0)
        self.assertEqual(rc, rs.EXIT_FAILED)
        self.assertTrue(os.path.isdir(os.path.join(self.basedir, "lib")))
        self.assertIn("do not delete it by hand", err)

    def test_uninstall_stops_running_tasks_before_removing_them(self):
        self.assertEqual(self.run_main()[0], 0)
        self.log.clear()
        self.assertEqual(self.run_main("--uninstall")[0], 0)
        names = [e[0] for e in self.log]
        self.assertEqual(sorted(e[1].rsplit("\\", 1)[-1] for e in self.log if e[0] == "end_task"),
                         ["codex-rollout-context", "codex-scraper", "token-scraper"])
        self.assertLess(max(i for i, n in enumerate(names) if n == "end_task"), names.index("remove_tasks"))


class HelperTests(unittest.TestCase):
    def test_parse_status_takes_the_last_matching_line(self):
        self.assertEqual(rs.parse_status("a\nCODEX_STATUS=skipped\nCODEX_STATUS=wired\n", "CODEX_STATUS"), "wired")
        self.assertEqual(rs.parse_status("nothing", "CODEX_STATUS"), "")

    def test_server_pattern(self):
        for ok in ("hub:9125", "hub.example.com:9125", "10.0.0.5:9125"):
            self.assertTrue(rs.SERVER_RE.match(ok), ok)
        for bad in ("hub", "http://hub:9125", "hub:9125/event", "hub :9125", ":9125"):
            self.assertFalse(rs.SERVER_RE.match(bad), bad)


if __name__ == "__main__":
    unittest.main()
