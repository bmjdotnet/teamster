#!/usr/bin/env python3
"""teamster.py relays hookd's additionalContext byte-for-byte like the Go hook
client: same fixture as src/internal/hook/context_output_parity_test.go, plus
an end-to-end PreToolUse relay of hookd's mailbox send note.

Run with: python3 test_teamster_context_output.py
"""
from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

_HERE = os.path.dirname(os.path.abspath(__file__))
_HOOK = os.path.join(_HERE, "..", "hook", "teamster.py")
_FIXTURE = os.path.join(_HERE, "..", "..", "..", "src", "internal", "hook", "testdata",
                        "context_output_parity.json")
sys.path.insert(0, os.path.join(_HERE, "..", "hook"))
import teamster  # noqa: E402

NOTE = ("Your SendMessage to @store carried content. Prefer mailbox_queue(to=\"store\", body=...) "
        "and then SendMessage only the poke it returns. @store may be mid-turn and won't see a "
        "peer-to-peer message until its turn ends, and stacked messages clog its context; mail "
        "waits in its mailbox and arrives in order at its next check-in.")


class FixtureParityTest(unittest.TestCase):
    @unittest.skipUnless(os.path.exists(_FIXTURE), "Go fixture not in this tree")
    def test_matches_go_bytes(self):
        with open(_FIXTURE, encoding="utf-8") as f:
            cases = json.load(f)
        self.assertTrue(cases)
        for c in cases:
            with self.subTest(name=c["name"]):
                self.assertEqual(teamster._context_output(c["event"], c["context"]), c["want"])


class RelayTest(unittest.TestCase):
    """hookd answers a content-bearing SendMessage with a note; teamster.py
    must hand it to Claude Code unchanged and never block the call."""

    def setUp(self):
        self.home = tempfile.mkdtemp()
        reply = json.dumps({"status": "ok", "additionalContext": NOTE}).encode()

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                self.rfile.read(int(self.headers.get("Content-Length", 0)))
                self.send_response(200)
                self.send_header("Content-Length", str(len(reply)))
                self.end_headers()
                self.wfile.write(reply)

        self.httpd = HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def tearDown(self):
        self.httpd.shutdown()
        self.httpd.server_close()
        shutil.rmtree(self.home, ignore_errors=True)

    def test_send_note_relayed_verbatim(self):
        env = dict(os.environ, HOME=self.home,
                   TEAMSTER_HOOK_SERVER_URL=f"http://127.0.0.1:{self.httpd.server_port}/event",
                   TEAMSTER_DEDUP_DIR=os.path.join(self.home, "dedup"),
                   TEAMSTER_BASEDIR=os.path.join(self.home, "teamster"))
        event = {"hook_event_name": "PreToolUse", "session_id": "sess00000001",
                 "tool_name": "SendMessage",
                 "tool_input": {"to": "store", "message": "please fix it"}}
        out = subprocess.run([sys.executable, _HOOK], input=json.dumps(event).encode(),
                             capture_output=True, env=env, timeout=20).stdout
        self.assertEqual(out.decode("utf-8"), teamster._context_output("PreToolUse", NOTE))
        self.assertNotIn(b"permissionDecision", out)


if __name__ == "__main__":
    unittest.main()
