#!/usr/bin/env python3
"""Tests for hook/codex-hook.py: runs it as a subprocess against a stub hookd."""
import http.server
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import unittest

HOOK = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "hook", "codex-hook.py")


class _Stub(http.server.BaseHTTPRequestHandler):
    reply = b"{}"
    seen = []

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        type(self).seen.append(json.loads(body))
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(type(self).reply)

    def log_message(self, *a):
        pass


class CodexHookTest(unittest.TestCase):
    def setUp(self):
        _Stub.seen = []
        _Stub.reply = b"{}"
        self.srv = http.server.HTTPServer(("127.0.0.1", 0), _Stub)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.base = os.path.join(os.environ.get("TMPDIR", "/tmp"), "codex-hook-test-base")
        os.makedirs(self.base, exist_ok=True)

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def run_hook(self, event, reply, url=None):
        _Stub.reply = reply if isinstance(reply, bytes) else json.dumps(reply).encode()
        env = dict(os.environ)
        env["TEAMSTER_HOOK_SERVER_URL"] = url or "http://127.0.0.1:%d/event" % self.srv.server_port
        env["TEAMSTER_BASEDIR"] = self.base
        p = subprocess.run([sys.executable, HOOK], input=json.dumps(event).encode(),
                           capture_output=True, env=env, timeout=20)
        self.assertEqual(p.returncode, 0)
        return p.stdout.decode()

    def test_runtime_marker_on_wire(self):
        self.run_hook({"hook_event_name": "PreToolUse", "session_id": "s"}, {"status": "ok"})
        self.assertEqual(_Stub.seen[0]["_runtime"], "codex")

    def test_posttooluse_context(self):
        out = self.run_hook({"hook_event_name": "PostToolUse"},
                            {"status": "ok", "additionalContext": "mailbox: 1 item(s) <x> & y"})
        self.assertEqual(json.loads(out), {"hookSpecificOutput": {
            "hookEventName": "PostToolUse", "additionalContext": "mailbox: 1 item(s) <x> & y"}})
        self.assertNotIn("<", out)

    def test_posttooluse_empty_context_prints_nothing(self):
        self.assertEqual(self.run_hook({"hook_event_name": "PostToolUse"},
                                       {"status": "ok", "additionalContext": ""}), "")

    def test_stop_block(self):
        out = self.run_hook({"hook_event_name": "Stop"},
                            {"status": "ok", "decision": "block", "reason": "mailbox: 3 item(s) waiting"})
        self.assertEqual(out, '{"decision":"block","reason":"mailbox: 3 item(s) waiting"}')

    def test_stop_block_empty_reason_prints_nothing(self):
        for reply in ({"status": "ok", "decision": "block"},
                      {"status": "ok", "decision": "block", "reason": ""}):
            self.assertEqual(self.run_hook({"hook_event_name": "Stop"}, reply), "")

    def test_stop_block_marker_only_on_stop(self):
        for ev in ("SessionStart", "PreToolUse", "PostToolUse", "UserPromptSubmit"):
            self.run_hook({"hook_event_name": ev}, {"status": "ok"})
        self.run_hook({"hook_event_name": "Stop"}, {"status": "ok"})
        by_ev = {e["hook_event_name"]: e for e in _Stub.seen}
        self.assertEqual(by_ev["Stop"]["_stop_block"], 1)
        self.assertNotIsInstance(by_ev["Stop"]["_stop_block"], bool)
        for ev in ("SessionStart", "PreToolUse", "PostToolUse", "UserPromptSubmit"):
            self.assertNotIn("_stop_block", by_ev[ev])

    def test_stop_no_block(self):
        self.assertEqual(self.run_hook({"hook_event_name": "Stop"}, {"status": "ok"}), "")

    def test_other_events_print_nothing_even_with_fields(self):
        reply = {"status": "ok", "additionalContext": "c", "decision": "block", "reason": "r"}
        for ev in ("PreToolUse", "UserPromptSubmit", "SessionStart"):
            self.assertEqual(self.run_hook({"hook_event_name": ev}, reply), "")

    def test_garbage_and_oversize_reply_exit_zero_silent(self):
        self.assertEqual(self.run_hook({"hook_event_name": "Stop"}, b"not json"), "")
        big = b'{"status":"ok","decision":"block","reason":"' + b"x" * 8000 + b'"}'
        self.assertEqual(self.run_hook({"hook_event_name": "Stop"}, big), "")

    def test_hookd_down_exit_zero_silent(self):
        self.assertEqual(self.run_hook({"hook_event_name": "Stop"}, {}, url="http://127.0.0.1:1/event"), "")


    def _raw(self, event_bytes, env_extra=None, drop=(), base=None):
        env = dict(os.environ)
        for k in ("TEAMSTER_HOOK_SERVER_URL", "TEAMSTER_HOST", "PYTHONUTF8", "PYTHONIOENCODING"):
            env.pop(k, None)
        for k in drop:
            env.pop(k, None)
        env["TEAMSTER_BASEDIR"] = base or self.base
        env["HOME"] = base or self.base
        env.update(env_extra or {})
        return subprocess.run([sys.executable, HOOK], input=event_bytes,
                              capture_output=True, env=env, timeout=20)

    def test_utf8_stdio_with_cp1252_defaults(self):
        _Stub.reply = json.dumps({"status": "ok", "decision": "block",
                                  "reason": "caf\u00e9 \u2713 \u65e5\u672c"}).encode()
        url = "http://127.0.0.1:%d/event" % self.srv.server_port
        ev = json.dumps({"hook_event_name": "Stop", "last_assistant_message": "caf\u00e9 \u2713 \u65e5\u672c"},
                        ensure_ascii=False).encode("utf-8")
        p = self._raw(ev, {"TEAMSTER_HOOK_SERVER_URL": url, "PYTHONIOENCODING": "cp1252",
                           "LC_ALL": "C", "LANG": "C"})
        self.assertEqual(p.returncode, 0)
        self.assertEqual(_Stub.seen[0]["last_assistant_message"], "caf\u00e9 \u2713 \u65e5\u672c")
        self.assertEqual(json.loads(p.stdout.decode("utf-8")),
                         {"decision": "block", "reason": "caf\u00e9 \u2713 \u65e5\u672c"})

    def _write_remote(self, base, payload):
        os.makedirs(os.path.join(base, "etc"), exist_ok=True)
        with open(os.path.join(base, "etc", "teamster-remote.json"), "w", encoding="utf-8") as f:
            f.write(payload if isinstance(payload, str) else json.dumps(payload))

    def _fresh_base(self):
        d = tempfile.mkdtemp(prefix="codex-hook-")
        self.addCleanup(shutil.rmtree, d, True)
        return d

    def test_remote_json_supplies_url_and_host(self):
        base = self._fresh_base()
        self._write_remote(base, {"version": 1, "hub_url": "http://127.0.0.1:%d/event" % self.srv.server_port,
                                  "host": "winbox"})
        p = self._raw(json.dumps({"hook_event_name": "PreToolUse"}).encode(), base=base)
        self.assertEqual(p.returncode, 0)
        self.assertEqual(_Stub.seen[0]["_host"], "winbox")

    def test_env_beats_remote_json(self):
        base = self._fresh_base()
        self._write_remote(base, {"hub_url": "http://127.0.0.1:1/event", "host": "fromjson"})
        url = "http://127.0.0.1:%d/event" % self.srv.server_port
        self._raw(json.dumps({"hook_event_name": "PreToolUse"}).encode(), base=base,
                  env_extra={"TEAMSTER_HOOK_SERVER_URL": url, "TEAMSTER_HOST": "fromenv"})
        self.assertEqual(_Stub.seen[0]["_host"], "fromenv")

    def test_bad_remote_json_falls_through_silently(self):
        for payload in ("{not json", "[1,2]", '{"hub_url": 5, "host": null}', ""):
            base = self._fresh_base()
            self._write_remote(base, payload)
            url = "http://127.0.0.1:%d/event" % self.srv.server_port
            n = len(_Stub.seen)
            p = self._raw(json.dumps({"hook_event_name": "PreToolUse"}).encode(), base=base,
                          env_extra={"TEAMSTER_HOOK_SERVER_URL": url})
            self.assertEqual(p.returncode, 0, payload)
            self.assertEqual(p.stderr, b"", payload)
            self.assertEqual(len(_Stub.seen), n + 1, payload)

    def test_no_remote_json_uses_default_host(self):
        base = self._fresh_base()
        url = "http://127.0.0.1:%d/event" % self.srv.server_port
        self._raw(json.dumps({"hook_event_name": "PreToolUse"}).encode(), base=base,
                  env_extra={"TEAMSTER_HOOK_SERVER_URL": url})
        self.assertEqual(_Stub.seen[-1]["_host"], socket.gethostname())

    def test_dead_hub_is_silent_on_stderr_and_logs_to_var(self):
        base = self._fresh_base()
        p = self._raw(json.dumps({"hook_event_name": "Stop"}).encode(), base=base,
                      env_extra={"TEAMSTER_HOOK_SERVER_URL": "http://127.0.0.1:1/event"})
        self.assertEqual(p.returncode, 0)
        self.assertEqual(p.stderr, b"")
        self.assertEqual(p.stdout, b"")
        with open(os.path.join(base, "var", "hook-errors.log"), encoding="utf-8") as f:
            self.assertIn("URLError", f.read())

    def test_logging_works_without_stderr(self):
        base = self._fresh_base()
        env = dict(os.environ, TEAMSTER_BASEDIR=base, HOME=base,
                   TEAMSTER_HOOK_SERVER_URL="http://127.0.0.1:1/event")
        env.pop("PYTHONUTF8", None)
        code = ("import sys, runpy; sys.stderr = None; sys.path.insert(0, %r); "
                "runpy.run_path(%r, run_name='__main__')" % (os.path.dirname(HOOK), HOOK))
        p = subprocess.run([sys.executable, "-c", code],
                           input=json.dumps({"hook_event_name": "Stop"}).encode(),
                           capture_output=True, env=env, timeout=20)
        self.assertEqual(p.returncode, 0)
        self.assertTrue(os.path.exists(os.path.join(base, "var", "hook-errors.log")))

    def test_remote_json_found_via_script_tree_without_basedir_env(self):
        tree = self._fresh_base()
        hook_dir = os.path.join(tree, "lib", "hook")
        os.makedirs(hook_dir)
        for name in ("codex-hook.py", "teamster.py"):
            shutil.copy(os.path.join(os.path.dirname(HOOK), name), hook_dir)
        self._write_remote(tree, {"hub_url": "http://127.0.0.1:%d/event" % self.srv.server_port,
                                  "host": "treehost"})
        home = self._fresh_base()
        env = dict(os.environ, HOME=home, USERPROFILE=home)
        for k in ("TEAMSTER_BASEDIR", "TEAMSTER_HOOK_SERVER_URL", "TEAMSTER_HOST"):
            env.pop(k, None)
        p = subprocess.run([sys.executable, os.path.join(hook_dir, "codex-hook.py")],
                           input=json.dumps({"hook_event_name": "PreToolUse"}).encode(),
                           capture_output=True, env=env, timeout=20)
        self.assertEqual(p.returncode, 0)
        self.assertEqual(_Stub.seen[-1]["_host"], "treehost")

    def test_remote_json_hub_url_beats_yaml_port(self):
        base = self._fresh_base()
        os.makedirs(os.path.join(base, "etc"))
        with open(os.path.join(base, "etc", "teamster.yaml"), "w") as f:
            f.write("hookd:\n  port: 1\n")
        self._write_remote(base, {"hub_url": "http://127.0.0.1:%d/event" % self.srv.server_port})
        n = len(_Stub.seen)
        self._raw(json.dumps({"hook_event_name": "PreToolUse"}).encode(), base=base)
        self.assertEqual(len(_Stub.seen), n + 1)


if __name__ == "__main__":
    unittest.main()
