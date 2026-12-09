#!/usr/bin/env python3
"""teamster.py prints hookd's Stop block exactly like the Go hook client (same
fixture as src/internal/hook/stopblock_test.go), stamps _claude_pid, and never
puts CLAUDE_CODE_MESSAGING_* on the wire."""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
_HOOK = os.path.join(HERE, "..", "hook", "teamster.py")
sys.path.insert(0, os.path.join(HERE, "..", "hook"))
import teamster  # noqa: E402

FIXTURE = os.path.join(HERE, "..", "..", "..", "src", "internal", "hook", "testdata",
                       "stop_block_parity.json")


def _load():
    with open(FIXTURE) as f:
        return json.load(f)


class ParityTest(unittest.TestCase):
    def test_stop_block_output(self):
        for c in _load()["stop_block"]:
            with self.subTest(c["name"]):
                self.assertEqual(teamster._stop_block_output(c["reason"]), c["want"])

    def test_redact_messaging_keys(self):
        for c in _load()["redact"]:
            with self.subTest(c["name"]):
                self.assertEqual(teamster._redact(c["in"]), c["want"])


class WireTest(unittest.TestCase):
    def setUp(self):
        self.home = tempfile.mkdtemp()
        self.posted = []
        self.reply = b'{"status":"ok"}'
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                outer.posted.append(json.loads(body))
                self.send_response(200)
                self.send_header("Content-Length", str(len(outer.reply)))
                self.end_headers()
                self.wfile.write(outer.reply)

        self.httpd = HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def tearDown(self):
        self.httpd.shutdown()
        self.httpd.server_close()
        shutil.rmtree(self.home, ignore_errors=True)

    def _run(self, event, **extra_env):
        env = dict(os.environ, HOME=self.home,
                   TEAMSTER_HOOK_SERVER_URL=f"http://127.0.0.1:{self.httpd.server_port}/event",
                   TEAMSTER_DEDUP_DIR=os.path.join(self.home, "dedup"),
                   TEAMSTER_BASEDIR=os.path.join(self.home, "teamster"))
        env.update(extra_env)
        return subprocess.run([sys.executable, _HOOK], input=json.dumps(event).encode(),
                              capture_output=True, env=env, timeout=20).stdout.decode("utf-8")

    def test_stop_with_block_prints_exact_stdout(self):
        reason = 'mailbox: 3 item(s) waiting — call mailbox_checkin(agent="store")'
        self.reply = json.dumps({"status": "ok", "decision": "block", "reason": reason}).encode()
        out = self._run({"hook_event_name": "Stop", "session_id": "stopsess0001"})
        self.assertEqual(out, teamster._stop_block_output(reason))

    def test_stop_without_decision_prints_nothing(self):
        for body in (b'{"status":"ok"}', b'{"status":"ok","decision":"block"}',
                     b'{"status":"ok","decision":"approve","reason":"x"}', b""):
            with self.subTest(body=body):
                self.reply = body
                self.assertEqual(self._run({"hook_event_name": "Stop", "session_id": "stopsess0001"}), "")

    def test_block_ignored_on_other_events(self):
        self.reply = b'{"status":"ok","decision":"block","reason":"x"}'
        self.assertEqual(self._run({"hook_event_name": "PostToolUse", "session_id": "s0000000001",
                                    "tool_name": "Read"}), "")

    def test_claude_pid_is_stamped_from_the_walk(self):
        # Run in-process so the owner walk can be pinned.
        from unittest import mock
        sent = {}

        def fake_post(event, url, host, resp=None):
            sent.update(event)
            return ""
        ev = json.dumps({"hook_event_name": "PostToolUse", "session_id": "pidsess00001",
                         "tool_name": "Read", "_claude_pid": 1}).encode()
        for pid in (4242, None):
            sent.clear()
            with mock.patch.object(teamster, "_claude_pid", return_value=pid), \
                    mock.patch.object(teamster, "_post_event", fake_post), \
                    mock.patch.object(teamster, "_parent_identity", return_value=None), \
                    mock.patch.dict(os.environ, {"TEAMSTER_HOOK_SERVER_URL": "http://x/event",
                                                 "HOME": self.home,
                                                 "TEAMSTER_DEDUP_DIR": os.path.join(self.home, "d"),
                                                 "TEAMSTER_BASEDIR": os.path.join(self.home, "t")}), \
                    mock.patch("sys.stdin") as stdin:
                stdin.read.return_value = ev.decode()
                stdin.buffer.read.return_value = ev
                teamster.main()
            if pid:
                self.assertEqual(sent.get("_claude_pid"), 4242)
            else:
                self.assertNotIn("_claude_pid", sent)

    def test_stop_block_marker_on_stop_only(self):
        for name, want in (("Stop", True), ("PreToolUse", False), ("PostToolUse", False),
                           ("UserPromptSubmit", False), ("SubagentStop", False)):
            with self.subTest(name):
                self.posted.clear()
                self._run({"hook_event_name": name, "session_id": "markersess01",
                           "tool_name": "Read", "_stop_block": 1})
                self.assertTrue(self.posted)
                got = self.posted[0].get("_stop_block")
                if want:
                    self.assertEqual(got, 1)
                    self.assertIs(type(got), int)
                else:
                    self.assertNotIn("_stop_block", self.posted[0])

    def test_no_messaging_keys_on_the_wire(self):
        self._run({"hook_event_name": "PreToolUse", "session_id": "wiresess0001", "tool_name": "Read"},
                  CLAUDE_CODE_MESSAGING_SOCKET="/run/user/1000/cc-socks/x.sock",
                  CLAUDE_CODE_MESSAGING_TOKEN="tok")
        self.assertTrue(self.posted)
        wire = json.dumps(self.posted)
        self.assertNotIn("MESSAGING", wire)
        self.assertNotIn("cc-socks", wire)


class OwnerPidShapes(unittest.TestCase):
    def test_shapes(self):
        def mk(table):
            return (lambda pid: table[pid][0]), (lambda pid: table[pid][1])
        lead = {20: (["/bin/sh", "-c", "teamster"], 10),
                10: (["/home/u/.local/share/claude/versions/2.1.317"], 5)}
        self.assertEqual(teamster._owner_claude_pid(*mk(lead), 20), 10)
        pane = {20: (["/bin/sh", "-c", "teamster"], 10),
                10: (["claude", "--agent-name", "x", "--parent-session-id", "y"], 5)}
        self.assertEqual(teamster._owner_claude_pid(*mk(pane), 20), 10)
        none = {20: (["/bin/sh", "-c", "teamster"], 10), 10: (["/usr/bin/tmux"], 1)}
        self.assertIsNone(teamster._owner_claude_pid(*mk(none), 20))


if __name__ == "__main__":
    unittest.main()
