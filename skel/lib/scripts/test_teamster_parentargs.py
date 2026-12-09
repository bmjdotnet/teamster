import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "hook"))
import teamster  # noqa: E402

FIXTURE = os.path.join(HERE, "..", "..", "..", "src", "internal", "hook", "testdata",
                       "parentargs_parity.json")

LEAD = "997584b0-6d81-4edd-8949-ab0039338f13"
TEAMMATE_ARGV = ("/home/user/.local/share/claude/versions/2.1.317 --agent-id installer@session-997584b0"
                 " --agent-name installer --team-name session-997584b0 --parent-session-id " + LEAD)


def _load():
    with open(FIXTURE) as f:
        return json.load(f)


def _reader(table):
    def cmdline(pid):
        return table[str(pid)]["argv"]

    def ppid(pid):
        return table[str(pid)]["ppid"]
    return cmdline, ppid


class ParityTest(unittest.TestCase):
    """Same fixture as src/internal/hook/parity_test.go."""

    def test_walk(self):
        for c in _load()["walk"]:
            with self.subTest(c["name"]):
                cmdline, ppid = _reader(c["table"])
                self.assertEqual(teamster._walk_parent_args(cmdline, ppid, c["start"]), c["want"])

    def test_walk_owner_pid(self):
        for c in _load()["walk"]:
            with self.subTest(c["name"]):
                cmdline, ppid = _reader(c["table"])
                self.assertEqual(teamster._owner_claude_pid(cmdline, ppid, c["start"]), c["want_pid"])

    def test_apply(self):
        for c in _load()["apply"]:
            with self.subTest(c["name"]), tempfile.TemporaryDirectory() as d, \
                    mock.patch.object(teamster, "_parent_identity", return_value=c["identity"]):
                ev = dict(c["event"])
                teamster._apply_parent_identity(ev, d)
                got = {k: v for k, v in ev.items() if k not in c["event"]}
                self.assertEqual(got, c["want"])
                sid = c["event"].get("session_id") or "unknown"
                trace = os.path.exists(os.path.join(d, sid[:12] + ".argvskip"))
                self.assertEqual(trace, c["skip_trace"])


def _fake_proc(root, table):
    """Write a /proc-shaped tree: <root>/<pid>/{cmdline,stat}."""
    for pid, (argv, ppid) in table.items():
        os.makedirs(os.path.join(root, str(pid)))
        with open(os.path.join(root, str(pid), "cmdline"), "wb") as f:
            f.write(b"\0".join(a.encode() for a in argv) + b"\0")
        with open(os.path.join(root, str(pid), "stat"), "w") as f:
            f.write("%d (2.1.317 (x) y) S %d 1 2 3\n" % (pid, ppid))


class LinuxProcTest(unittest.TestCase):
    def test_reads_fake_proc_tree(self):
        with tempfile.TemporaryDirectory() as root:
            _fake_proc(root, {
                20: (["/bin/sh", "-c", "/home/user/teamster/bin/teamster"], 10),
                10: (TEAMMATE_ARGV.split(" "), 5),
            })
            real_open = open

            def fake_open(path, *a, **kw):
                if isinstance(path, str) and path.startswith("/proc/"):
                    path = os.path.join(root, path[len("/proc/"):])
                return real_open(path, *a, **kw)
            with mock.patch("builtins.open", fake_open):
                a = teamster._walk_parent_args(teamster._linux_cmdline, teamster._linux_ppid, 20)
                self.assertEqual(a["agent_name"], "installer")
                self.assertEqual(a["parent_session_id"], LEAD)
                self.assertIsNone(teamster._walk_parent_args(
                    teamster._linux_cmdline, teamster._linux_ppid, 99))

    def test_stat_ppid_anchors_on_last_paren(self):
        self.assertEqual(teamster._parse_stat_ppid("1200270 (2.1.317 (x) y) S 253446 1 2"), 253446)
        for bad in ("no parens", "1 (x) S"):
            with self.assertRaises(ValueError):
                teamster._parse_stat_ppid(bad)

    def test_live_walk_never_raises(self):
        # Runs against the real /proc of whatever launched the test.
        r = teamster._parent_identity()
        self.assertTrue(r is None or isinstance(r, dict))


class DarwinPsTest(unittest.TestCase):
    """macOS has no /proc: the walk reads ppid + args from ps, one call per hop."""

    def _ps(self, table, calls):
        def check_output(cmd, **kw):
            calls.append(cmd)
            self.assertEqual(cmd[:2], ["ps", "-p"])
            row = table.get(int(cmd[2]))
            if row is None:
                raise subprocess.CalledProcessError(1, cmd)
            return ("%5d %s\n" % (row[1], row[0])).encode()
        return check_output

    def test_walks_via_ps(self):
        table = {20: ("/bin/sh -c /Users/bmj/teamster/bin/teamster", 10), 10: (TEAMMATE_ARGV, 5)}
        calls = []
        with mock.patch.object(teamster.subprocess, "check_output", self._ps(table, calls)), \
                mock.patch.object(teamster.os.path, "isdir", return_value=False), \
                mock.patch.object(teamster.sys, "platform", "darwin"), \
                mock.patch.object(teamster.os, "getppid", return_value=20):
            a = teamster._parent_identity()
        self.assertEqual(a["agent_name"], "installer")
        self.assertEqual(a["agent_id"], "installer@session-997584b0")
        self.assertEqual(len(calls), 2, "one ps per hop")

    def test_direct_parent_still_works(self):
        # The pre-walk macOS shape: the flagged claude is the immediate parent.
        calls = []
        with mock.patch.object(teamster.subprocess, "check_output", self._ps({10: (TEAMMATE_ARGV, 5)}, calls)), \
                mock.patch.object(teamster.os.path, "isdir", return_value=False), \
                mock.patch.object(teamster.sys, "platform", "darwin"), \
                mock.patch.object(teamster.os, "getppid", return_value=10):
            self.assertEqual(teamster._parent_identity()["agent_name"], "installer")

    def test_ps_failure_is_no_identity(self):
        with mock.patch.object(teamster.subprocess, "check_output", side_effect=OSError("no ps")), \
                mock.patch.object(teamster.os.path, "isdir", return_value=False), \
                mock.patch.object(teamster.sys, "platform", "darwin"):
            self.assertIsNone(teamster._parent_identity())


class MainWiringTest(unittest.TestCase):
    def _run(self, payload, identity):
        out = io.StringIO()
        with tempfile.TemporaryDirectory() as d, \
                mock.patch.dict(os.environ, {"TEAMSTER_HOOK_SERVER_URL": "", "TEAMSTER_DEDUP_DIR": d, "TEAMSTER_BASEDIR": d}), \
                mock.patch.object(teamster, "_remote_config", return_value={}), \
                mock.patch.object(teamster, "_parent_identity", return_value=identity), \
                mock.patch.object(teamster.sys, "stdin", io.TextIOWrapper(io.BytesIO(json.dumps(payload).encode("utf-8")), encoding="utf-8")), \
                mock.patch.object(teamster.sys, "stdout", out):
            captured = {}
            real_redact = teamster._redact_event

            def spy(ev):
                captured.update(ev)
                real_redact(ev)
            with mock.patch.object(teamster, "_redact_event", spy):
                teamster.main()
            return captured

    def test_teammate_event_carries_argv_fields_and_no_team_name(self):
        ident = {"agent_name": "installer", "parent_session_id": LEAD, "agent_id": "installer@session-997584b0"}
        ev = self._run({"hook_event_name": "PreToolUse", "session_id": "s-teammate", "agent_type": "claude"}, ident)
        self.assertEqual(ev["_agent_name"], "@installer")
        self.assertEqual(ev["_agent_name_src"], "argv")
        self.assertEqual(ev["_parent_session_id"], LEAD)
        self.assertNotIn("_team_name", ev)

    def test_subagent_event_untouched(self):
        ident = {"agent_name": "installer", "parent_session_id": LEAD, "agent_id": "installer@session-997584b0"}
        ev = self._run({"hook_event_name": "PreToolUse", "session_id": "s-teammate",
                        "agent_type": "general-purpose", "agent_id": "a31"}, ident)
        for k in ("_agent_name", "_agent_name_src", "_parent_session_id"):
            self.assertNotIn(k, ev)


if __name__ == "__main__":
    unittest.main()
