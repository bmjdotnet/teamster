#!/usr/bin/env python3
"""UserPromptSubmit context parity for teamster.py with the Go hook client.

Mirrors src/internal/hook/solo_test.go (TestSolo_UserPromptSubmit_TeamHalfSuppressed)
and marker_test.go (TestMarker_*), and pins the instruction strings to the Go
constants in src/internal/hook/hook.go so the two clients cannot drift.

Run with: python3 test_teamster_prompt_inject.py
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

_HERE = os.path.dirname(os.path.abspath(__file__))
_HOOK = os.path.join(_HERE, "..", "hook", "teamster.py")
_HOOK_GO = os.path.join(_HERE, "..", "..", "..", "src", "internal", "hook", "hook.go")
sys.path.insert(0, os.path.join(_HERE, "..", "hook"))
import teamster  # noqa: E402

TEAM_CTX = teamster.ACTIVITY_INSTRUCTION + teamster.TEAM_DISPATCH_INSTRUCTION


def _go_const(src: str, name: str) -> str:
    m = re.search(r"^const " + name + r" = (.*?)\n(?!\s)", src, re.S | re.M)
    if not m:
        raise AssertionError(f"const {name} not found in hook.go")
    return "".join(json.loads(lit) for lit in re.findall(r'"(?:[^"\\]|\\.)*"', m.group(1)))


class _Hookd:
    """Stands in for hookd: records events, answers like handleEvent does for
    UserPromptSubmit (activity+dispatch, plus any extra nudge)."""

    def __init__(self, extra: str = ""):
        self.events = []
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                n = int(self.headers.get("Content-Length", 0))
                ev = json.loads(self.rfile.read(n))
                outer.events.append(ev)
                resp = {"status": "ok"}
                if ev.get("hook_event_name") == "UserPromptSubmit":
                    resp["additionalContext"] = TEAM_CTX + (("\n\n" + extra) if extra else "")
                body = json.dumps(resp).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self.httpd = HTTPServer(("127.0.0.1", 0), H)
        self.url = f"http://127.0.0.1:{self.httpd.server_port}/event"
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def stop(self):
        self.httpd.shutdown()
        self.httpd.server_close()


class _Case(unittest.TestCase):
    def setUp(self):
        self.home = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.home, ".claude"))
        self.dedup = os.path.join(self.home, "dedup")
        self.hookd = _Hookd()

    def tearDown(self):
        self.hookd.stop()
        shutil.rmtree(self.home, ignore_errors=True)

    def _with_team(self):
        d = os.path.join(self.home, ".claude", "teams", "someteam")
        os.makedirs(d)
        with open(os.path.join(d, "config.json"), "w") as f:
            f.write("{}")

    def _run(self, event: dict, solo_env: bool = False, url: str | None = None) -> str:
        env = {k: v for k, v in os.environ.items()
               if k not in ("TEAMSTER_SOLO", "TEAMSTER_HOOK_SERVER_URL")}
        env.update(HOME=self.home, USERPROFILE=self.home, TEAMSTER_DEDUP_DIR=self.dedup,
                   TEAMSTER_BASEDIR=os.path.join(self.home, "teamster"))
        if solo_env:
            env["TEAMSTER_SOLO"] = "1"
        u = self.hookd.url if url is None else url
        if u:
            env["TEAMSTER_HOOK_SERVER_URL"] = u
        out = subprocess.run([sys.executable, _HOOK], input=json.dumps(event).encode("utf-8"),
                             capture_output=True, env=env, timeout=20).stdout.decode("utf-8")
        if not out:
            return ""
        return json.loads(out)["hookSpecificOutput"]["additionalContext"]

    def prompt(self, sid="sess00000001", solo_env=False, url=None) -> str:
        return self._run({"hook_event_name": "UserPromptSubmit", "session_id": sid},
                         solo_env, url)

    def set_mode(self, mode, sid="sess00000001", solo_env=False):
        self._run({"hook_event_name": "PreToolUse", "session_id": sid,
                   "tool_name": "mcp__activity__setMode",
                   "tool_input": {"mode": mode}}, solo_env)


class StringsMatchGoTest(unittest.TestCase):
    @unittest.skipUnless(os.path.exists(_HOOK_GO), "hook.go not in this tree")
    def test_constants_match_hook_go(self):
        with open(_HOOK_GO, encoding="utf-8") as f:
            src = f.read()
        for name in ("ACTIVITY_INSTRUCTION", "TEAM_DISPATCH_INSTRUCTION", "BOOTSTRAP_NUDGE"):
            with self.subTest(name=name):
                self.assertEqual(getattr(teamster, name), _go_const(src, name))


class UserPromptSubmitTest(_Case):
    """TestSolo_UserPromptSubmit_TeamHalfSuppressed."""

    def test_solo_is_activity_only(self):
        for with_team in (False, True):
            with self.subTest(with_team=with_team):
                if with_team:
                    self._with_team()
                self.assertEqual(self.prompt(solo_env=True), teamster.ACTIVITY_INSTRUCTION)

    def test_team_no_team_dir_gets_bootstrap_nudge(self):
        got = self.prompt()
        self.assertEqual(got, TEAM_CTX + teamster.BOOTSTRAP_NUDGE)

    def test_team_with_team_dir_is_activity_plus_dispatch(self):
        no_team = self.prompt()
        self._with_team()
        with_team = self.prompt()
        self.assertEqual(with_team, TEAM_CTX)
        self.assertNotEqual(no_team, with_team)

    def test_context_without_hub(self):
        self._with_team()
        self.assertEqual(self.prompt(url=""), TEAM_CTX)

    def test_hub_extra_nudge_kept_once(self):
        self.hookd.stop()
        self.hookd = _Hookd(extra="PRESSURE: compact soon")
        self._with_team()
        got = self.prompt(solo_env=True)
        self.assertEqual(got, teamster.ACTIVITY_INSTRUCTION + "\n\nPRESSURE: compact soon")


class ModeMarkerTest(_Case):
    """TestMarker_*."""

    def test_set_mode_solo_overrides_env_team(self):
        self._with_team()
        self.assertEqual(self.prompt(), TEAM_CTX)
        self.set_mode("solo")
        self.assertEqual(teamster._read_mode_marker("sess00000001", self.dedup), "solo")
        self.assertEqual(self.prompt(), teamster.ACTIVITY_INSTRUCTION)

    def test_set_mode_team_reenforces(self):
        self.set_mode("solo")
        self.set_mode("team")
        self.assertEqual(teamster._read_mode_marker("sess00000001", self.dedup), "team")
        self.assertIn("named teammates", self.prompt())

    def test_team_marker_beats_env_solo(self):
        self.assertEqual(self.prompt(solo_env=True), teamster.ACTIVITY_INSTRUCTION)
        self.set_mode("team", solo_env=True)
        self.assertIn("named teammates", self.prompt(solo_env=True))

    def test_only_exact_values_count(self):
        os.makedirs(self.dedup)
        p = teamster._mode_marker_path("sess00000001", self.dedup)
        for content in ("", "SOLO", "solo\n\nx", "garbage", "teamx"):
            with open(p, "w") as f:
                f.write(content)
            self.assertEqual(teamster._read_mode_marker("sess00000001", self.dedup), "")
        for content, want in (("  solo  ", "solo"), ("team\n", "team")):
            with open(p, "w") as f:
                f.write(content)
            self.assertEqual(teamster._read_mode_marker("sess00000001", self.dedup), want)

    def test_stale_ignored_and_honored_read_refreshes(self):
        os.makedirs(self.dedup)
        p = teamster._mode_marker_path("sess00000001", self.dedup)
        with open(p, "w") as f:
            f.write("solo")
        old = time.time() - teamster._MODE_MARKER_TTL - 3600
        os.utime(p, (old, old))
        self.assertEqual(teamster._read_mode_marker("sess00000001", self.dedup), "")
        near = time.time() - teamster._MODE_MARKER_TTL + 60
        os.utime(p, (near, near))
        self.assertEqual(teamster._read_mode_marker("sess00000001", self.dedup), "solo")
        self.assertLess(time.time() - os.stat(p).st_mtime, 60)

    def test_mode_forwarded_to_hookd(self):
        self.set_mode("team")
        self.prompt()
        self.assertNotIn("_mode", self.hookd.events[0])
        self.assertEqual(self.hookd.events[-1].get("_mode"), "team")


if __name__ == "__main__":
    unittest.main()
