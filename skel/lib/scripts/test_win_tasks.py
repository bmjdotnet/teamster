"""win_tasks: argv and XML bytes asserted through an injected runner.

Untested here (needs a real Windows host): that schtasks accepts this exact
XML (the TimeTrigger-with-past-StartBoundary plus LogonTrigger combination was
not in the P5 probe, which used a logon trigger with repetition and a 2099 time
trigger), real logon firing, `cmd.exe` executing codex-hook.cmd, and
non-elevated registration.
"""
import importlib.util
import os
import shutil
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("win_tasks", os.path.join(HERE, "win_tasks.py"))
wt = importlib.util.module_from_spec(spec)
sys.modules["win_tasks"] = wt
spec.loader.exec_module(wt)

NS = {"t": "http://schemas.microsoft.com/windows/2004/02/mit/task"}
PYW = "C:\\Python313\\pythonw.exe"
SID = "S-1-5-21-1-2-3-1001"


def _read(p):
    with open(p, "rb") as f:
        return f.read()


class FakeRunner:
    def __init__(self, responses=None):
        self.calls = []
        self.xml = {}
        self.responses = responses or {}

    def __call__(self, argv):
        self.calls.append(list(argv))
        if argv[:2] == ["schtasks", "/create"]:
            with open(argv[argv.index("/xml") + 1], "rb") as f:
                self.xml[argv[argv.index("/tn") + 1]] = f.read()
        key = (argv[0], argv[1]) if len(argv) > 1 else (argv[0],)
        return self.responses.get(key, (0, ""))


def parse(xml):
    return ET.fromstring(xml.split("?>", 1)[1])


class BuildXml(unittest.TestCase):
    def test_repeating_task(self):
        x = wt.build_task_xml(PYW, "C:\\tm\\lib\\scripts\\a.py", SID, interval_minutes=1)
        r = parse(x)
        s = r.find("t:Settings", NS)
        self.assertEqual(s.find("t:MultipleInstancesPolicy", NS).text, "IgnoreNew")
        self.assertEqual(s.find("t:ExecutionTimeLimit", NS).text, "PT0S")
        self.assertIsNone(s.find("t:RestartOnFailure", NS))
        tt = r.find("t:Triggers/t:TimeTrigger", NS)
        self.assertEqual(tt.find("t:Repetition/t:Interval", NS).text, "PT1M")
        self.assertIsNotNone(r.find("t:Triggers/t:LogonTrigger", NS))
        p = r.find("t:Principals/t:Principal", NS)
        self.assertEqual(p.find("t:UserId", NS).text, SID)
        self.assertEqual(p.find("t:LogonType", NS).text, "InteractiveToken")
        self.assertEqual(p.find("t:RunLevel", NS).text, "LeastPrivilege")
        ex = r.find("t:Actions/t:Exec", NS)
        self.assertEqual(ex.find("t:Command", NS).text, PYW)
        self.assertEqual(ex.find("t:Arguments", NS).text, '"C:\\tm\\lib\\scripts\\a.py"')

    def test_logon_task_with_restart(self):
        x = wt.build_task_xml(PYW, "C:\\x.py", SID, at_logon=True, restart_on_failure=True)
        r = parse(x)
        self.assertIsNone(r.find("t:Triggers/t:TimeTrigger", NS))
        self.assertIsNone(r.find("t:Triggers/t:LogonTrigger/t:Repetition", NS))
        rf = r.find("t:Settings/t:RestartOnFailure", NS)
        self.assertEqual(rf.find("t:Count", NS).text, "999")

    def test_empty_sid_refused(self):
        with self.assertRaises(wt.WinTasksError):
            wt.build_task_xml(PYW, "C:\\x.py", "", at_logon=True)

    def test_logon_trigger_has_user_and_no_repetition(self):
        r = parse(wt.build_task_xml(PYW, "C:\\x.py", SID, interval_minutes=1))
        lt = r.find("t:Triggers/t:LogonTrigger", NS)
        self.assertEqual(lt.find("t:UserId", NS).text, SID)
        self.assertIsNone(lt.find("t:Repetition", NS))
        self.assertEqual(len(r.findall(".//t:Repetition", NS)), 1)

    def test_restart_count_999(self):
        r = parse(wt.build_task_xml(PYW, "C:\\x.py", SID, at_logon=True, restart_on_failure=True))
        self.assertEqual(r.find("t:Settings/t:RestartOnFailure/t:Count", NS).text, "999")

    def test_working_directory(self):
        r = parse(wt.build_task_xml(PYW, "C:\\x.py", SID, at_logon=True, workdir="C:\\tm"))
        self.assertEqual(r.find("t:Actions/t:Exec/t:WorkingDirectory", NS).text, "C:\\tm")

    def test_escaping(self):
        x = wt.build_task_xml(PYW, "C:\\a&b\\<x>.py", SID, at_logon=True, description="a & b")
        r = parse(x)
        self.assertEqual(r.find("t:Actions/t:Exec/t:Arguments", NS).text, '"C:\\a&b\\<x>.py"')
        self.assertEqual(r.find("t:RegistrationInfo/t:Description", NS).text, "a & b")

    def test_needs_a_trigger(self):
        with self.assertRaises(wt.WinTasksError):
            wt.build_task_xml(PYW, "C:\\x.py", SID)

    def test_bad_interval(self):
        for bad in (0, -1, "5", True):
            with self.assertRaises(wt.WinTasksError):
                wt.build_task_xml(PYW, "C:\\x.py", SID, interval_minutes=bad)

    def test_utf16_bytes(self):
        b = wt.xml_bytes(wt.build_task_xml(PYW, "C:\\x.py", SID, at_logon=True))
        self.assertEqual(b[:2], b"\xff\xfe")
        self.assertIn('encoding="UTF-16"', b.decode("utf-16"))


class Scheduler(unittest.TestCase):
    def test_sid(self):
        r = FakeRunner({("whoami", "/user"): (0, '"host\\bj","S-1-5-21-1-2-3-1001"\r\n')})
        self.assertEqual(wt.current_user_sid(r), SID)
        self.assertEqual(r.calls[0], ["whoami", "/user", "/fo", "csv", "/nh"])

    def test_sid_failure(self):
        self.assertEqual(wt.current_user_sid(FakeRunner({("whoami", "/user"): (1, "x")})), "")
        self.assertEqual(wt.current_user_sid(FakeRunner({("whoami", "/user"): (0, "garbage")})), "")

    def test_ensure_tasks_argv_and_xml(self):
        r = FakeRunner()
        res = wt.ensure_tasks("C:\\tm", PYW, runner=r, sid=SID)
        self.assertEqual([x["name"] for x in res],
                         ["token-scraper", "codex-scraper", "codex-rollout-context"])
        self.assertTrue(all(x["ok"] for x in res))
        for call, name in zip(r.calls, ["token-scraper", "codex-scraper", "codex-rollout-context"]):
            self.assertEqual(call[:4], ["schtasks", "/create", "/tn", "\\Teamster\\" + name])
            self.assertEqual(call[4], "/xml")
            self.assertEqual(call[6], "/f")
            self.assertFalse(os.path.exists(call[5]), "temp xml must be removed")
        x = parse(r.xml["\\Teamster\\token-scraper"].decode("utf-16"))
        self.assertEqual(x.find("t:Actions/t:Exec/t:Arguments", NS).text,
                         '"C:\\tm\\lib\\scripts\\token-scraper.py"')
        iv = {n: parse(r.xml["\\Teamster\\" + n].decode("utf-16"))
              .find("t:Triggers/t:TimeTrigger/t:Repetition/t:Interval", NS)
              for n in ("token-scraper", "codex-scraper")}
        self.assertEqual(iv["token-scraper"].text, "PT1M")
        self.assertEqual(iv["codex-scraper"].text, "PT10M")
        tail = parse(r.xml["\\Teamster\\codex-rollout-context"].decode("utf-16"))
        self.assertIsNotNone(tail.find("t:Settings/t:RestartOnFailure", NS))

    def test_ensure_queries_sid_when_unset(self):
        r = FakeRunner({("whoami", "/user"): (0, '"h\\u","%s"' % SID)})
        wt.ensure_tasks("C:\\tm", PYW, runner=r)
        self.assertEqual(r.calls[0][0], "whoami")
        x = parse(r.xml["\\Teamster\\token-scraper"].decode("utf-16"))
        self.assertEqual(x.find("t:Principals/t:Principal/t:UserId", NS).text, SID)

    def test_ensure_no_sid_registers_nothing(self):
        r = FakeRunner({("whoami", "/user"): (1, "x")})
        res = wt.ensure_tasks("C:\\tm", PYW, runner=r)
        self.assertFalse(any(x["ok"] for x in res))
        self.assertIn("SID", res[0]["detail"])
        self.assertEqual([c[0] for c in r.calls], ["whoami"])

    def test_ensure_sets_workdir(self):
        r = FakeRunner()
        wt.ensure_tasks("C:\\tm", PYW, runner=r, sid=SID)
        x = parse(r.xml["\\Teamster\\token-scraper"].decode("utf-16"))
        self.assertEqual(x.find("t:Actions/t:Exec/t:WorkingDirectory", NS).text, "C:\\tm")

    def test_ensure_reports_failure_without_raising(self):
        r = FakeRunner({("schtasks", "/create"): (1, "ERROR: Access is denied.")})
        res = wt.ensure_tasks("C:\\tm", PYW, runner=r, sid=SID)
        self.assertFalse(any(x["ok"] for x in res))
        self.assertIn("Access is denied", res[0]["detail"])

    def test_ensure_rejects_bad_pythonw(self):
        for bad in ("pythonw.exe", "C:\\Python313\\python.exe"):
            with self.assertRaises(wt.WinTasksError):
                wt.ensure_tasks("C:\\tm", bad, runner=FakeRunner(), sid=SID)

    def test_delete_absent_is_ok(self):
        r = FakeRunner({("schtasks", "/query"): (1, "not found")})
        res = wt.delete("token-scraper", r)
        self.assertTrue(res["ok"])
        self.assertEqual(res["detail"], "absent")
        self.assertEqual(len(r.calls), 1)

    def test_delete_present(self):
        r = FakeRunner()
        wt.delete("token-scraper", r)
        self.assertEqual(r.calls[1], ["schtasks", "/delete", "/tn", "\\Teamster\\token-scraper", "/f"])

    def test_remove_tasks_deletes_folder_when_clean(self):
        r = FakeRunner()
        res = wt.remove_tasks(runner=r)
        self.assertTrue(all(x["ok"] for x in res))
        self.assertTrue(res[-1]["name"].endswith("(folder)"))
        self.assertEqual(r.calls[-1][0], "powershell")
        self.assertIn("DeleteFolder('Teamster',0)", r.calls[-1][-1])

    def test_remove_tasks_none_deletes_every_task_in_folder(self):
        listing = ('"\\\\Teamster\\\\extra-task","N/A","Ready"\r\n'
                   '"\\\\Other\\\\x","N/A","Ready"\r\n'.replace("\\\\", "\\"))
        r = FakeRunner({("schtasks", "/query"): (0, listing)})
        res = wt.remove_tasks(runner=r)
        names = [x["name"] for x in res]
        self.assertIn("extra-task", names)
        self.assertIn("token-scraper", names)
        self.assertNotIn("x", names)
        self.assertEqual(r.calls[0], ["schtasks", "/query", "/fo", "csv", "/nh"])

    def test_folder_delete_script_treats_absent_folder_as_success(self):
        r = FakeRunner()
        wt.remove_tasks(runner=r)
        script = r.calls[-1][-1]
        probe = script.index("GetFolder('\\Teamster')}catch{exit 0}")
        self.assertLess(probe, script.index("DeleteFolder("))
        self.assertTrue(script.endswith("catch{exit 1}"))

    def test_remove_tasks_reports_folder_failure(self):
        r = FakeRunner({("powershell", "-NoProfile"): (1, "")})
        res = wt.remove_tasks(runner=r)
        self.assertFalse(res[-1]["ok"])

    def test_remove_tasks_keeps_folder_on_failure(self):
        r = FakeRunner({("schtasks", "/delete"): (1, "denied")})
        res = wt.remove_tasks(runner=r)
        self.assertFalse(all(x["ok"] for x in res))
        self.assertNotIn("powershell", [c[0] for c in r.calls])

    def test_end_task_absent(self):
        r = FakeRunner({("schtasks", "/query"): (1, "nope")})
        res = wt.end_task("a", r)
        self.assertTrue(res["ok"])
        self.assertEqual([c[1] for c in r.calls], ["/query"])

    def test_end_task_running(self):
        r = FakeRunner()
        res = wt.end_task("a", r)
        self.assertTrue(res["ok"])
        self.assertEqual(r.calls[1], ["schtasks", "/end", "/tn", "\\Teamster\\a"])

    def test_end_task_not_running_rc_error_is_ok(self):
        class R(FakeRunner):
            def __call__(self, argv):
                self.calls.append(list(argv))
                if argv[1] == "/end":
                    return 1, "ERROR: There is no running instance"
                if "/fo" in argv:
                    return 0, '"\\Teamster\\a","N/A","Ready"\r\n'
                return 0, ""
        res = wt.end_task("a", R())
        self.assertTrue(res["ok"])
        self.assertEqual(res["detail"], "not running")

    def test_end_task_still_running_after_failure_is_not_ok(self):
        class R(FakeRunner):
            def __call__(self, argv):
                self.calls.append(list(argv))
                if argv[1] == "/end":
                    return 1, "denied"
                if "/fo" in argv:
                    return 0, '"\\Teamster\\a","N/A","Running"\r\n'
                return 0, ""
        self.assertFalse(wt.end_task("a", R())["ok"])

    def test_remove_partial_list_leaves_folder(self):
        r = FakeRunner()
        wt.remove_tasks(["token-scraper"], runner=r)
        self.assertNotIn("powershell", [c[0] for c in r.calls])

    def test_query_and_run(self):
        r = FakeRunner({("schtasks", "/query"): (1, "nope")})
        self.assertFalse(wt.query_task("a", r)["exists"])
        self.assertEqual(r.calls[0], ["schtasks", "/query", "/tn", "\\Teamster\\a"])
        self.assertEqual(wt.run_task("a", r)["rc"], 0)
        self.assertEqual(r.calls[1], ["schtasks", "/run", "/tn", "\\Teamster\\a"])


class HookCmd(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(prefix="wt-hookcmd-", dir=os.environ.get("TMPDIR") or None)
        self.addCleanup(shutil.rmtree, self.d, True)

    def test_content(self):
        p = wt.write_codex_hook_cmd(self.d, "C:\\Python313\\python.exe")
        self.assertEqual(p, os.path.join(self.d, "bin", "codex-hook.cmd"))
        raw = _read(p)
        raw.decode("ascii")
        self.assertTrue(raw.startswith(b"@echo off\r\n"))
        self.assertNotIn(b"\n", raw.replace(b"\r\n", b""))
        lines = raw.decode().split("\r\n")
        self.assertEqual(lines[1], '"C:\\Python313\\python.exe" "%s\\lib\\hook\\codex-hook.py" %%*' % self.d)
        self.assertEqual(lines[2], "exit /b %ERRORLEVEL%")

    def test_python_path_with_spaces_is_quoted(self):
        p = wt.write_codex_hook_cmd(self.d, "C:\\Program Files\\Python\\python.exe")
        self.assertIn(b'"C:\\Program Files\\Python\\python.exe" ', _read(p))

    def test_rewrite_is_idempotent(self):
        a = wt.write_codex_hook_cmd(self.d, "C:\\p\\python.exe")
        b1 = _read(a)
        wt.write_codex_hook_cmd(self.d, "C:\\p\\python.exe")
        self.assertEqual(b1, _read(a))

    def test_refuses_space_basedir(self):
        with self.assertRaises(wt.WinTasksError):
            wt.write_codex_hook_cmd(os.path.join(self.d, "has space"), "C:\\p\\python.exe")

    def test_refuses_non_ascii_and_cmd_metachar_basedir(self):
        for bad in ("C:\\t\u00e9", "C:\\a&b", "C:\\100%", "C:\\a^b", ""):
            with self.assertRaises(wt.WinTasksError, msg=bad):
                wt.check_basedir(bad)

    def test_refuses_bad_python(self):
        for bad in ("python.exe", "C:\\p\\pythonw.exe", "C:\\p\\py\u00e9\\python.exe", "C:\\a&b\\python.exe"):
            with self.assertRaises(wt.WinTasksError, msg=bad):
                wt.write_codex_hook_cmd(self.d, bad)
        self.assertFalse(os.path.exists(os.path.join(self.d, "bin")))

    def test_custom_hook_script(self):
        p = wt.write_codex_hook_cmd(self.d, "C:\\p\\python.exe", "C:\\h\\codex-hook.py")
        self.assertIn(b'"C:\\h\\codex-hook.py" %*', _read(p))


class DefaultRunner(unittest.TestCase):
    def test_missing_binary(self):
        rc, _ = wt.default_runner(["definitely-not-a-real-binary-xyz"])
        self.assertEqual(rc, 127)

    def test_captures_output(self):
        rc, out = wt.default_runner([sys.executable, "-c", "print('hi')"])
        self.assertEqual((rc, out.strip()), (0, "hi"))


if __name__ == "__main__":
    unittest.main()
