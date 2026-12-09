#!/usr/bin/env python3
"""remote-claude-setup.py: the Windows Claude Code wiring.

Pure merge logic is tested with Windows-style paths by patching _is_windows (so
ntpath is used); the end-to-end cases run main() against a stub `claude` and a
staged tree on the local filesystem. NOT exercised on Linux: a real claude.exe,
Git Bash discovery on a real Windows box, the taskkill path of a timed-out
child, real Windows file locking (PermissionError is simulated)."""
import contextlib
import importlib.util
import io
import json
import ntpath
import os
import shutil
import stat
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
LIB = os.path.abspath(os.path.join(HERE, ".."))


def _load():
    spec = importlib.util.spec_from_file_location("rcs", os.path.join(HERE, "remote-claude-setup.py"))
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


rcs = _load()

WIN = mock.patch.object(rcs, "_is_windows", return_value=True)


def rd(path, mode="r"):
    with open(path, mode, **({} if "b" in mode else {"encoding": "utf-8"})) as f:
        return f.read()


def wr(path, data):
    with open(path, "wb" if isinstance(data, bytes) else "w", **({} if isinstance(data, bytes) else {"encoding": "utf-8"})) as f:
        f.write(data)


def win_params(**kw):
    d = dict(server="hub:9125", host="winbox", teamster_dir="C:\\Users\\bj\\teamster",
             python="C:\\Python313\\python.exe", git_bash="C:\\Program Files\\Git\\bin\\bash.exe",
             home="C:\\Users\\bj")
    d.update(kw)
    return rcs.Params(**d)


class VersionTest(unittest.TestCase):
    def test_floor(self):
        self.assertEqual(rcs.floor_error("2.1.336 (Claude Code)"), "")
        self.assertEqual(rcs.floor_error("2.1.337 (Claude Code)"), "")
        self.assertEqual(rcs.floor_error("3.0.0"), "")
        self.assertIn("older than the Windows floor 2.1.336", rcs.floor_error("2.1.335 (Claude Code)"))
        self.assertIn("cannot read", rcs.floor_error(""))
        self.assertIn("cannot read", rcs.floor_error("garbage"))


class StatuslineCommandTest(unittest.TestCase):
    PY = "C:\\Python313\\python.exe"
    SC = "C:\\Users\\bj\\teamster\\lib\\scripts\\teamster-statusline.py"

    def test_git_bash_form_is_the_live_verified_one(self):
        self.assertEqual(rcs.statusline_command(self.PY, self.SC, True),
                         '"C:/Python313/python.exe" C:/Users/bj/teamster/lib/scripts/teamster-statusline.py')

    def test_powershell_no_spaces_is_unquoted(self):
        self.assertEqual(rcs.statusline_command(self.PY, self.SC, False),
                         "C:/Python313/python.exe C:/Users/bj/teamster/lib/scripts/teamster-statusline.py")

    def test_powershell_with_spaces_uses_call_operator(self):
        py = "C:\\Program Files\\Python313\\python.exe"
        self.assertEqual(rcs.statusline_command(py, self.SC, False),
                         '& "C:/Program Files/Python313/python.exe" "C:/Users/bj/teamster/lib/scripts/teamster-statusline.py"')

    def test_git_bash_with_spaces_quotes_both(self):
        py = "C:\\Program Files\\Python313\\python.exe"
        sc = "C:\\Users\\a b\\teamster\\lib\\scripts\\teamster-statusline.py"
        self.assertEqual(rcs.statusline_command(py, sc, True),
                         '"C:/Program Files/Python313/python.exe" "C:/Users/a b/teamster/lib/scripts/teamster-statusline.py"')

    def test_no_backslashes_ever_reach_the_command(self):
        for gb in (True, False):
            self.assertNotIn("\\", rcs.statusline_command(self.PY, self.SC, gb))

    def test_is_ours(self):
        for c in ('"C:/p/python.exe" C:/x/teamster/lib/scripts/teamster-statusline.py',
                  "C:\\x\\teamster-statusline.py", "/h/teamster/lib/scripts/teamster-statusline.sh"):
            self.assertTrue(rcs.is_teamster_statusline(c), c)
        for c in ("npx -y ccstatusline", "", None, "python my-statusline.py"):
            self.assertFalse(rcs.is_teamster_statusline(c), c)


class MergeTest(unittest.TestCase):
    def setUp(self):
        p = WIN.start()
        self.addCleanup(WIN.stop)
        self.p = win_params()

    def test_fresh_settings(self):
        s = rcs.merge_settings({}, self.p)
        for ev in rcs.HOOK_EVENTS:
            (entry,) = s["hooks"][ev]
            (h,) = entry["hooks"]
            self.assertEqual(h, {"type": "command", "command": "C:\\Python313\\python.exe",
                                 "args": ["C:\\Users\\bj\\teamster\\lib\\hook\\teamster.py"],
                                 "timeout": 10, "onFailure": "continue"})
        self.assertEqual(s["env"]["TEAMSTER_HOOK_SERVER_URL"], "http://hub:9125/event")
        self.assertEqual(s["env"]["TEAMSTER_HOST"], "winbox")
        self.assertEqual(s["env"]["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"], "1")
        self.assertNotIn("TEAMSTER_BASEDIR", s["env"])
        self.assertEqual(s["permissions"]["allow"], list(rcs.PERMISSION_GLOBS))
        self.assertEqual(s["enabledPlugins"], {"teamster@teamster": True})
        self.assertEqual(s["extraKnownMarketplaces"]["teamster"]["source"]["path"], "C:\\Users\\bj\\teamster\\lib")
        self.assertEqual(s["statusLine"]["refreshInterval"], 10)

    def test_default_basedir_clears_env_and_other_sets_it(self):
        s = rcs.merge_settings({"env": {"TEAMSTER_BASEDIR": "stale"}}, self.p)
        self.assertNotIn("TEAMSTER_BASEDIR", s["env"])
        s = rcs.merge_settings({}, win_params(teamster_dir="D:\\tools\\teamster"))
        self.assertEqual(s["env"]["TEAMSTER_BASEDIR"], "D:\\tools\\teamster")

    def test_default_basedir_compare_is_case_insensitive(self):
        s = rcs.merge_settings({}, win_params(teamster_dir="c:\\users\\BJ\\Teamster"))
        self.assertNotIn("TEAMSTER_BASEDIR", s["env"])

    def test_idempotent(self):
        once = rcs.merge_settings({}, self.p)
        twice = rcs.merge_settings(json.loads(json.dumps(once)), self.p)
        self.assertEqual(once, twice)

    def test_foreign_entries_are_never_touched(self):
        foreign_hook = {"matcher": "Bash", "hooks": [{"type": "command", "command": "C:\\mine\\audit.exe"}]}
        s = rcs.merge_settings({"hooks": {"PreToolUse": [foreign_hook]}, "model": "sonnet",
                                "permissions": {"allow": ["Bash(ls)"], "deny": ["Bash(rm *)"]},
                                "enabledPlugins": {"other@x": True}}, self.p)
        self.assertEqual(s["hooks"]["PreToolUse"][0], foreign_hook)
        self.assertEqual(len(s["hooks"]["PreToolUse"]), 2)
        self.assertEqual(s["model"], "sonnet")
        self.assertEqual(s["permissions"]["deny"], ["Bash(rm *)"])
        self.assertEqual(s["permissions"]["allow"][0], "Bash(ls)")
        self.assertTrue(s["enabledPlugins"]["other@x"])

    def test_string_form_converted_in_place_and_duplicates_dropped(self):
        old = {"type": "command", "command": "C:\\Users\\bj\\teamster\\bin\\teamster", "timeout": 10}
        dup = {"type": "command", "command": "python", "args": ["c:/users/bj/teamster/lib/hook/teamster.py"]}
        other = {"type": "command", "command": "keepme"}
        s = {"hooks": {"Stop": [{"matcher": "", "hooks": [old, other]}, {"matcher": "", "hooks": [dup]}]}}
        rcs.merge_settings(s, self.p)
        stop = s["hooks"]["Stop"]
        ours = [h for e in stop for h in e["hooks"] if h.get("args")]
        self.assertEqual(len(ours), 1)
        self.assertEqual(ours[0]["onFailure"], "continue")
        self.assertIn(other, [h for e in stop for h in e["hooks"]])
        self.assertEqual(len(stop), 1)

    def test_foreign_statusline_becomes_the_chain_and_is_kept_on_rerun(self):
        s = rcs.merge_settings({"statusLine": {"type": "command", "command": "npx -y ccstatusline"}}, self.p)
        self.assertEqual(s["env"]["TEAMSTER_STATUSLINE_CHAIN"], "npx -y ccstatusline")
        self.assertTrue(rcs.is_teamster_statusline(s["statusLine"]["command"]))
        rcs.merge_settings(s, self.p)
        self.assertEqual(s["env"]["TEAMSTER_STATUSLINE_CHAIN"], "npx -y ccstatusline")

    def test_old_sh_statusline_is_ours_not_a_chain(self):
        s = rcs.merge_settings({"statusLine": {"type": "command",
                               "command": "C:/Users/bj/teamster/lib/scripts/teamster-statusline.sh"}}, self.p)
        self.assertNotIn("TEAMSTER_STATUSLINE_CHAIN", s["env"])

    def test_existing_marketplace_entry_is_kept(self):
        mine = {"source": {"source": "directory", "path": "X:\\elsewhere"}}
        s = rcs.merge_settings({"extraKnownMarketplaces": {"teamster": mine}}, self.p)
        self.assertEqual(s["extraKnownMarketplaces"]["teamster"], mine)


class UnmergeTest(unittest.TestCase):
    def setUp(self):
        p = WIN.start()
        self.addCleanup(WIN.stop)
        self.p = win_params()

    def test_round_trip_on_empty_settings_leaves_nothing_of_ours(self):
        s = rcs.merge_settings({}, self.p)
        rcs.unmerge_settings(s, self.p)
        self.assertEqual(s, {"env": {"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS": "1"}})

    def test_foreign_survives_and_chain_is_restored(self):
        foreign = {"matcher": "Bash", "hooks": [{"type": "command", "command": "audit.exe"}]}
        s = rcs.merge_settings({"hooks": {"PreToolUse": [foreign]}, "model": "sonnet",
                                "statusLine": {"type": "command", "command": "npx -y ccstatusline"},
                                "permissions": {"allow": ["Bash(ls)"]}, "env": {"MINE": "1"}}, self.p)
        rcs.unmerge_settings(s, self.p)
        self.assertEqual(s["hooks"], {"PreToolUse": [foreign]})
        self.assertEqual(s["statusLine"], {"type": "command", "command": "npx -y ccstatusline"})
        self.assertEqual(s["permissions"], {"allow": ["Bash(ls)"]})
        self.assertEqual(s["model"], "sonnet")
        self.assertEqual(s["env"].get("MINE"), "1")
        self.assertNotIn("TEAMSTER_STATUSLINE_CHAIN", s["env"])
        self.assertNotIn("TEAMSTER_HOST", s["env"])

    def test_a_foreign_statusline_is_not_removed(self):
        s = {"statusLine": {"type": "command", "command": "mine.exe"}}
        rcs.unmerge_settings(s, self.p)
        self.assertEqual(s["statusLine"]["command"], "mine.exe")


class ClaudeMdRemovalTest(unittest.TestCase):
    B = "<!-- teamster:begin claude-md: managed -->\n"
    E = "<!-- teamster:end claude-md -->\n"

    def test_removes_one_block_and_one_separating_blank(self):
        text = "head\n\n" + self.B + "body\n" + self.E + "\ntail\n"
        self.assertEqual(rcs.remove_claude_md_block(text), ("head\n\ntail\n", True))

    def test_block_at_eof_takes_the_blank_before_it(self):
        text = "head\n\n" + self.B + "x\n" + self.E
        self.assertEqual(rcs.remove_claude_md_block(text), ("head\n", True))

    def test_crlf_text_outside_is_preserved(self):
        text = "a\r\n\r\n" + self.B.replace("\n", "\r\n") + "b\r\n" + self.E.replace("\n", "\r\n") + "z\r\n"
        self.assertEqual(rcs.remove_claude_md_block(text), ("a\r\nz\r\n", True))

    def test_unbalanced_duplicate_fenced_and_absent_are_left_alone(self):
        for text in ("x\n", self.B + "x\n", "x\n" + self.E, self.B + self.E + self.B + self.E,
                     self.E + self.B, "```\n" + self.B + "x\n" + self.E + "```\n"):
            self.assertEqual(rcs.remove_claude_md_block(text), (text, False), text)


class PythonAndShellTest(unittest.TestCase):
    def test_store_stub_is_refused(self):
        with WIN:
            with self.assertRaises(rcs.Refused):
                rcs.resolve_python("C:\\Users\\bj\\AppData\\Local\\Microsoft\\WindowsApps\\python.exe")

    def test_pythonw_maps_to_python_sibling(self):
        with WIN, mock.patch("os.path.isfile", return_value=True):
            self.assertEqual(rcs.resolve_python("C:\\Python313\\pythonw.exe"), "C:\\Python313\\python.exe")

    def test_missing_python_fails(self):
        with self.assertRaises(rcs.Failed):
            rcs.resolve_python("/no/such/python")

    def test_git_bash_order_and_rejections(self):
        have = {"C:\\Git\\bin\\bash.exe"}
        isfile = lambda p: p in have or p in ("C:\\Windows\\System32\\bash.exe", "C:\\X\\WindowsApps\\bash.exe")
        with WIN, mock.patch("os.path.isfile", side_effect=isfile):
            self.assertEqual(rcs.find_git_bash({"CLAUDE_CODE_GIT_BASH_PATH": "C:\\Windows\\System32\\bash.exe"}, lambda n: None), "")
            self.assertEqual(rcs.find_git_bash({"CLAUDE_CODE_GIT_BASH_PATH": "C:\\X\\WindowsApps\\bash.exe"}, lambda n: None), "")
            self.assertEqual(rcs.find_git_bash({}, lambda n: "C:\\Git\\cmd\\git.exe"), "C:\\Git\\bin\\bash.exe")
            self.assertEqual(rcs.find_git_bash({"ProgramFiles": "C:\\"}, lambda n: None), "C:\\Git\\bin\\bash.exe")
            self.assertEqual(rcs.find_git_bash({}, lambda n: None), "")

    def test_git_bash_is_never_reported_off_windows(self):
        self.assertEqual(rcs.find_git_bash({"CLAUDE_CODE_GIT_BASH_PATH": __file__}, lambda n: None), "")


class FilesTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d, True)

    def test_write_is_utf8_no_bom_lf_and_atomic(self):
        path = os.path.join(self.d, "s.json")
        rcs.write_json(path, {"k": "caf\u00e9 \u65e5\u672c"})
        raw = rd(path, "rb")
        self.assertFalse(raw.startswith(b"\xef\xbb\xbf"))
        self.assertNotIn(b"\r", raw)
        self.assertTrue(raw.endswith(b"\n"))
        self.assertEqual(json.loads(raw.decode("utf-8"))["k"], "caf\u00e9 \u65e5\u672c")
        self.assertFalse(os.path.exists(path + ".tmp"))

    def test_replace_retries_on_permission_error(self):
        path = os.path.join(self.d, "s.json")
        real = os.replace
        calls = []

        def flaky(a, b):
            calls.append(1)
            if len(calls) < 3:
                raise PermissionError("locked")
            return real(a, b)
        with mock.patch.object(rcs.os, "replace", flaky), mock.patch.object(rcs.time, "sleep"):
            rcs.write_atomic(path, "{}\n")
        self.assertEqual(len(calls), 3)
        self.assertTrue(os.path.exists(path))

    def test_replace_gives_up_and_cleans_the_tmp(self):
        path = os.path.join(self.d, "s.json")
        with mock.patch.object(rcs.os, "replace", side_effect=PermissionError("locked")), mock.patch.object(rcs.time, "sleep"):
            with self.assertRaises(PermissionError):
                rcs.write_atomic(path, "{}\n")
        self.assertFalse(os.path.exists(path + ".tmp"))

    def test_read_json_tolerates_bom_and_refuses_garbage(self):
        p = os.path.join(self.d, "a.json")
        wr(p, b"\xef\xbb\xbf" + b'{"a": 1}')
        self.assertEqual(rcs.read_json(p, {}), {"a": 1})
        wr(p, b"{nope")
        with self.assertRaises(rcs.Failed):
            rcs.read_json(p, {})
        wr(p, b"[1]")
        with self.assertRaises(rcs.Failed):
            rcs.read_json(p, {})
        self.assertEqual(rcs.read_json(os.path.join(self.d, "none.json"), {"x": 1}), {"x": 1})

    def test_backup_pre_teamster_once_dedupes_and_prunes(self):
        p = os.path.join(self.d, "settings.json")
        self.assertEqual(rcs.backup(p), "")
        wr(p, "one")
        b1 = rcs.backup(p)
        self.assertEqual(rd(p + ".pre-teamster"), "one")
        self.assertEqual(rcs.backup(p), b1)
        wr(p, "two")
        with mock.patch.object(rcs.time, "strftime", return_value="20260101T000000Z"):
            rcs.backup(p)
        self.assertEqual(rd(p + ".pre-teamster"), "one")
        for i in range(8):
            wr(p, "v%d" % i)
            with mock.patch.object(rcs.time, "strftime", return_value="2027010%dT000000Z" % i):
                rcs.backup(p)
        self.assertLessEqual(len([n for n in os.listdir(self.d) if n.endswith(".bak")]), rcs.KEEP_BACKUPS)


STUB = r'''#!%(py)s
import json, os, sys
st = os.environ["STUB_STATE"]
try:
    s = json.load(open(st))
except Exception:
    s = {"calls": [], "plugin": None, "mcp": []}
a = sys.argv[1:]
s["calls"].append(a)
out, rc = "", 0
if a[:1] == ["--version"]:
    out = os.environ.get("STUB_VERSION", "2.1.340 (Claude Code)")
elif a[:2] == ["mcp", "add"]:
    s["mcp"].append(a[-2])
elif a[:2] == ["mcp", "remove"]:
    s["mcp"] = [m for m in s["mcp"] if m != a[-1]]
elif a[:3] == ["plugin", "list", "--json"]:
    out = json.dumps([s["plugin"]] if s["plugin"] else [])
elif a[:3] == ["plugin", "marketplace", "add"]:
    s["market"] = a[3]
    rc = 1 if os.environ.get("STUB_PLUGIN_FAIL") else 0
elif a[:2] == ["plugin", "install"]:
    s["plugin"] = {"id": "teamster@teamster", "enabled": True,
                   "readFromFolder": os.path.join(s["market"], "plugin")}
elif a[:2] == ["plugin", "uninstall"] or a[:3] == ["plugin", "marketplace", "remove"]:
    s["plugin"] = None
json.dump(s, open(st, "w"))
sys.stdout.write(out)
sys.exit(rc)
'''


class EndToEndTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d, True)
        self.home = os.path.join(self.d, "home")
        self.base = os.path.join(self.d, "teamster")
        self.cfg = os.path.join(self.home, ".claude")
        os.makedirs(self.home)
        for rel in ("lib/hook", "lib/scripts", "lib/plugin/skills"):
            os.makedirs(os.path.join(self.base, rel))
        for src, dst in (("hook/teamster.py", "lib/hook/teamster.py"),
                         ("scripts/teamster-statusline.py", "lib/scripts/teamster-statusline.py"),
                         ("scripts/mod-floor.py", "lib/scripts/mod-floor.py"),
                         ("scripts/claude-md-merge.py", "lib/scripts/claude-md-merge.py"),
                         ("claude-mod-floor", "lib/claude-mod-floor"),
                         ("claude-md-block.json", "lib/claude-md-block.json")):
            shutil.copy(os.path.join(LIB, src), os.path.join(self.base, dst))
        wr(os.path.join(self.base, "lib", "plugin", "skills", "x.md"), "x")
        self.state = os.path.join(self.d, "stub-state.json")
        self.claude = os.path.join(self.d, "claude-stub")
        wr(self.claude, STUB % {"py": sys.executable})
        os.chmod(self.claude, os.stat(self.claude).st_mode | stat.S_IXUSR)
        if sys.platform == "win32":
            # Windows cannot exec a #! script. Wrap it the way npm ships claude
            # (claude.cmd), so these tests also drive the cmd.exe /c prefix path.
            cmd = self.claude + ".cmd"
            wr(cmd, ('@"%s" "%s" %%*\r\n' % (sys.executable, self.claude)).encode())
            self.claude = cmd
        env = {k: v for k, v in os.environ.items() if k not in ("CLAUDE_CONFIG_DIR", "STUB_VERSION", "STUB_PLUGIN_FAIL")}
        env["STUB_STATE"] = self.state
        p = mock.patch.dict(os.environ, env, clear=True)
        p.start()
        self.addCleanup(p.stop)

    def run_main(self, *extra, claude=True):
        argv = ["--server", "hub:9125", "--teamster-dir", self.base, "--host", "winbox",
                "--python", sys.executable, "--home", self.home]
        if claude:
            argv += ["--claude-bin", self.claude]
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = rcs.main(argv + list(extra))
        return rc, out.getvalue(), err.getvalue()

    def settings(self):
        return json.loads(rd(os.path.join(self.cfg, "settings.json")))

    def stub(self):
        return json.loads(rd(self.state))

    def test_wires_everything(self):
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0, err)
        self.assertIn("CLAUDE_STATUS=wired", out)
        self.assertIn("CLAUDE_VERSION=2.1.340", out)
        s = self.settings()
        h = s["hooks"]["Stop"][0]["hooks"][0]
        self.assertEqual((h["command"], h["args"], h["onFailure"]),
                         (sys.executable, [os.path.join(self.base, "lib", "hook", "teamster.py")], "continue"))
        self.assertEqual(s["env"]["TEAMSTER_HOOK_SERVER_URL"], "http://hub:9125/event")
        self.assertEqual(sorted(self.stub()["mcp"]), sorted(rcs.MCP_IDS))
        self.assertTrue(self.stub()["plugin"]["enabled"])
        md = rd(os.path.join(self.cfg, "CLAUDE.md"))
        self.assertIn("teamster", md.lower())
        self.assertTrue(os.path.exists(os.path.join(self.base, "lib", "mod-status.json")))

    def test_rerun_is_idempotent(self):
        self.run_main()
        first = rd(os.path.join(self.cfg, "settings.json"), "rb")
        md = rd(os.path.join(self.cfg, "CLAUDE.md"), "rb")
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0, err)
        self.assertEqual(rd(os.path.join(self.cfg, "settings.json"), "rb"), first)
        self.assertEqual(rd(os.path.join(self.cfg, "CLAUDE.md"), "rb"), md)
        self.assertIn("already installed", out)
        self.assertEqual([c for c in self.stub()["calls"] if c[:2] == ["plugin", "install"]].__len__(), 1)
        self.assertLessEqual(len([n for n in os.listdir(self.cfg) if n.endswith(".bak")]), 1)

    def test_below_the_floor_is_refused_and_nothing_is_written(self):
        os.environ["STUB_VERSION"] = "2.1.300 (Claude Code)"
        rc, out, err = self.run_main()
        self.assertEqual(rc, rcs.EXIT_REFUSED)
        self.assertIn("CLAUDE_STATUS=refused", out)
        self.assertIn("older than the Windows floor", err)
        self.assertFalse(os.path.exists(os.path.join(self.cfg, "settings.json")))
        self.assertEqual(self.stub()["mcp"], [])

    def test_unreadable_version_is_refused(self):
        os.environ["STUB_VERSION"] = "banana"
        rc, out, _ = self.run_main()
        self.assertEqual(rc, rcs.EXIT_REFUSED)

    def test_absent_claude_is_skipped_but_explicit_missing_is_a_failure(self):
        with mock.patch.object(rcs.shutil, "which", return_value=None):
            rc, out, _ = self.run_main(claude=False)
        self.assertEqual(rc, 0)
        self.assertIn("CLAUDE_STATUS=skipped", out)
        rc, out, err = self.run_main("--claude-bin", os.path.join(self.d, "nope"), claude=False)
        self.assertEqual(rc, rcs.EXIT_FAILED)
        with mock.patch.object(rcs.shutil, "which", return_value=None):
            rc, out, err = self.run_main("--claude-mode", "install", claude=False)
        self.assertEqual(rc, rcs.EXIT_FAILED)
        rc, out, _ = self.run_main("--claude-mode", "none")
        self.assertIn("CLAUDE_STATUS=skipped", out)

    def test_check_only_writes_nothing(self):
        rc, out, _ = self.run_main("--check-only")
        self.assertEqual(rc, 0)
        self.assertIn("CLAUDE_STATUS=wired", out)
        self.assertFalse(os.path.exists(self.cfg))
        self.assertEqual(self.stub()["mcp"], [])
        os.environ["STUB_VERSION"] = "2.0.0"
        rc, out, _ = self.run_main("--check-only")
        self.assertEqual(rc, rcs.EXIT_REFUSED)

    def test_corrupt_settings_are_left_untouched(self):
        os.makedirs(self.cfg)
        path = os.path.join(self.cfg, "settings.json")
        wr(path, "{broken")
        rc, out, err = self.run_main()
        self.assertEqual(rc, rcs.EXIT_FAILED)
        self.assertEqual(rd(path), "{broken")
        self.assertEqual(self.stub()["mcp"] if os.path.exists(self.state) else [], [])

    def test_foreign_settings_survive_and_are_backed_up(self):
        os.makedirs(self.cfg)
        path = os.path.join(self.cfg, "settings.json")
        orig = {"model": "sonnet", "theme": "auto", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "mine"}]}]}}
        wr(path, json.dumps(orig))
        rc, _, err = self.run_main()
        self.assertEqual(rc, 0, err)
        s = self.settings()
        self.assertEqual((s["model"], s["theme"]), ("sonnet", "auto"))
        self.assertEqual(s["hooks"]["Stop"][0]["hooks"][0]["command"], "mine")
        self.assertEqual(json.loads(rd(path + ".pre-teamster")), orig)

    def test_plugin_cli_failure_falls_back_to_the_cache(self):
        os.environ["STUB_PLUGIN_FAIL"] = "1"
        rc, out, err = self.run_main()
        self.assertEqual(rc, 0, err)
        self.assertIn("cache populated", out)
        inst = json.loads(rd(os.path.join(self.cfg, "plugins", "installed_plugins.json")))
        self.assertIn("teamster@teamster", inst["plugins"])
        self.assertTrue(os.path.isdir(inst["plugins"]["teamster@teamster"][0]["installPath"]))
        known = json.loads(rd(os.path.join(self.cfg, "plugins", "known_marketplaces.json")))
        self.assertEqual(known["teamster"]["installLocation"], os.path.join(self.base, "lib"))

    def test_claude_config_dir_is_honoured(self):
        alt = os.path.join(self.d, "altcfg")
        os.environ["CLAUDE_CONFIG_DIR"] = alt
        rc, _, err = self.run_main()
        self.assertEqual(rc, 0, err)
        self.assertTrue(os.path.exists(os.path.join(alt, "settings.json")))
        self.assertTrue(os.path.exists(os.path.join(alt, "CLAUDE.md")))
        self.assertFalse(os.path.exists(self.cfg))

    def test_missing_staged_files_fail_before_any_write(self):
        os.unlink(os.path.join(self.base, "lib", "hook", "teamster.py"))
        rc, _, err = self.run_main()
        self.assertEqual(rc, rcs.EXIT_FAILED)
        self.assertIn("staged file missing", err)
        self.assertFalse(os.path.exists(os.path.join(self.cfg, "settings.json")))

    def test_uninstall_removes_only_ours(self):
        os.makedirs(self.cfg)
        path = os.path.join(self.cfg, "settings.json")
        wr(path, json.dumps({"model": "sonnet", "statusLine": {"type": "command", "command": "npx -y ccstatusline"}}))
        self.run_main()
        rc, out, err = self.run_main("--uninstall")
        self.assertEqual(rc, 0, err)
        self.assertIn("CLAUDE_STATUS=removed", out)
        s = self.settings()
        self.assertEqual(s["model"], "sonnet")
        self.assertEqual(s["statusLine"]["command"], "npx -y ccstatusline")
        self.assertNotIn("hooks", s)
        self.assertNotIn("TEAMSTER_HOST", s.get("env", {}))
        self.assertEqual(self.stub()["mcp"], [])
        self.assertIsNone(self.stub()["plugin"])
        self.assertFalse(os.path.isdir(os.path.join(self.cfg, "plugins", "cache", "teamster")))

    def _wired_with_chain(self):
        os.makedirs(self.cfg)
        wr(os.path.join(self.cfg, "settings.json"), json.dumps({"model": "sonnet"}))
        self.run_main()

    def test_uninstall_without_claude_still_cleans_settings(self):
        os.environ["STUB_PLUGIN_FAIL"] = "1"
        self._wired_with_chain()
        del os.environ["STUB_PLUGIN_FAIL"]
        with mock.patch.object(rcs.shutil, "which", return_value=None):
            rc, out, err = self.run_main("--uninstall", claude=False)
        self.assertEqual(rc, 0, err)
        self.assertIn("CLAUDE_STATUS=partial", out)
        self.assertNotIn("CLAUDE_STATUS=removed", out)
        s = self.settings()
        self.assertNotIn("hooks", s)
        self.assertNotIn("statusLine", s)
        self.assertEqual(s["model"], "sonnet")
        self.assertIn("claude not found", err)
        self.assertIn("claude mcp remove --scope user wms", err)
        self.assertNotIn("teamster", rd(os.path.join(self.cfg, "CLAUDE.md")).lower())
        inst = json.loads(rd(os.path.join(self.cfg, "plugins", "installed_plugins.json")))
        self.assertNotIn("teamster@teamster", inst.get("plugins", {}))

    def test_uninstall_ignores_the_floor_a_hung_version_and_python(self):
        self._wired_with_chain()
        os.environ["STUB_VERSION"] = "2.0.0"
        rc, out, err = self.run_main("--uninstall", "--python", "/no/such/python")
        self.assertEqual(rc, 0, err)
        self.assertIn("CLAUDE_STATUS=removed", out)
        self.assertNotIn("hooks", self.settings())

    def test_uninstall_removes_the_claude_md_block_and_keeps_user_text(self):
        os.makedirs(self.cfg)
        md = os.path.join(self.cfg, "CLAUDE.md")
        wr(md, "# mine\n\nkeep me\n")
        self.run_main()
        self.assertIn("teamster:begin claude-md", rd(md))
        self.run_main("--uninstall")
        self.assertEqual(rd(md), "# mine\n\nkeep me\n")

    def test_version_parse_prefers_the_claude_banner_over_noise(self):
        c = rcs.Claude(self.claude)
        with mock.patch.object(c, "call", return_value=(0, "2.1.340 (Claude Code)\n", "node v18.0.0 warning")):
            self.assertEqual(rcs.parse_version(c.version_text()), (2, 1, 340))
        with mock.patch.object(c, "call", return_value=(0, "(node v18.0.0 deprecated)\n2.1.340 (Claude Code)\n", "")):
            self.assertEqual(rcs.parse_version(c.version_text()), (2, 1, 340))
        with mock.patch.object(c, "call", return_value=(1, "2.1.340 (Claude Code)", "")):
            self.assertEqual(c.version_text(), "")

    def test_store_stub_python_is_refused_before_writes(self):
        with WIN:
            rc, out, err = self.run_main("--python", "C:\\U\\WindowsApps\\python.exe")
        self.assertEqual(rc, rcs.EXIT_REFUSED)
        self.assertFalse(os.path.exists(os.path.join(self.cfg, "settings.json")))


if __name__ == "__main__":
    unittest.main()
