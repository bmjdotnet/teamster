#!/usr/bin/env python3
"""teamster.py on a remote: UTF-8 stdin regardless of the locale code page,
CLAUDE_CONFIG_DIR, and <basedir>/etc/teamster-remote.json resolution
(env > remote json > existing default)."""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
_HOOK = os.path.join(HERE, "..", "hook", "teamster.py")
sys.path.insert(0, os.path.join(HERE, "..", "hook"))
import teamster  # noqa: E402


class _Server:
    def __init__(self):
        outer = self
        self.posted = []

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                outer.posted.append(json.loads(body.decode("utf-8")))
                self.send_response(200)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"{}")

        self.httpd = HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()
        self.url = "http://127.0.0.1:%d/event" % self.httpd.server_port

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


class RemoteBase(unittest.TestCase):
    def setUp(self):
        self.home = tempfile.mkdtemp(dir=os.environ.get("TEAMSTER_TEST_TMP"))
        self.base = os.path.join(self.home, "teamster")
        os.makedirs(os.path.join(self.base, "etc"))
        self.srv = _Server()
        self.addCleanup(shutil.rmtree, self.home, True)
        self.addCleanup(self.srv.close)

    def write_remote(self, **kw):
        cfg = {"version": 1, "hub_url": self.srv.url, "host": "winbox", "basedir": self.base}
        cfg.update(kw)
        with open(os.path.join(self.base, "etc", "teamster-remote.json"), "w", encoding="utf-8", newline="\n") as f:
            json.dump(cfg, f)

    def run_hook(self, event, env_extra=None, drop=(), raw=None):
        env = {k: v for k, v in os.environ.items()
               if not k.startswith("TEAMSTER_") and k not in ("PYTHONUTF8", "PYTHONIOENCODING", "CLAUDE_CONFIG_DIR")}
        env.update(HOME=self.home, USERPROFILE=self.home, TEAMSTER_BASEDIR=self.base,
                   TEAMSTER_DEDUP_DIR=os.path.join(self.home, "dedup"),
                   TEAMSTER_HOOK_SERVER_URL="http://127.0.0.1:9/event")
        env.update(env_extra or {})
        for k in drop:
            env.pop(k, None)
        data = raw if raw is not None else json.dumps(event, ensure_ascii=False).encode("utf-8")
        return subprocess.run([sys.executable, _HOOK], input=data, capture_output=True, env=env, timeout=30)


class Utf8StdinTest(RemoteBase):
    def test_non_ascii_survives_a_legacy_locale(self):
        prompt = "caf\u00e9 \u2014 \u65e5\u672c\u8a9e \U0001f600"
        ev = {"hook_event_name": "UserPromptSubmit", "session_id": "utf8sess0001", "prompt": prompt}
        r = self.run_hook(ev, {"TEAMSTER_HOOK_SERVER_URL": self.srv.url, "PYTHONIOENCODING": "cp1252",
                               "PYTHONUTF8": "0", "LC_ALL": "C"})
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertTrue(self.srv.posted, r.stderr)
        self.assertEqual(json.dumps(self.srv.posted[0], ensure_ascii=False).count(prompt), 1)

    def test_bom_and_invalid_bytes_do_not_lose_the_event(self):
        good = json.dumps({"hook_event_name": "PostToolUse", "session_id": "bomsess00001", "tool_name": "Read"}).encode()
        self.run_hook(None, {"TEAMSTER_HOOK_SERVER_URL": self.srv.url}, raw=b"\xef\xbb\xbf" + good)
        self.assertEqual(len(self.srv.posted), 1)
        bad = json.dumps({"hook_event_name": "UserPromptSubmit", "session_id": "badsess00001", "prompt": "x"}).encode()
        bad = bad.replace(b'"x"', b'"\xff\xfe"')
        r = self.run_hook(None, {"TEAMSTER_HOOK_SERVER_URL": self.srv.url}, raw=bad)
        self.assertEqual(r.returncode, 0)
        self.assertEqual(len(self.srv.posted), 2)


class ConfigDirTest(unittest.TestCase):
    def test_has_team_honours_claude_config_dir(self):
        with tempfile.TemporaryDirectory() as d:
            home, cfg = os.path.join(d, "home"), os.path.join(d, "cfg")
            for root in (home, cfg):
                os.makedirs(os.path.join(root, "teams", "t1"), exist_ok=True)
            with open(os.path.join(cfg, "teams", "t1", "config.json"), "w") as f:
                f.write("{}")
            home_claude = os.path.join(home, ".claude")
            os.makedirs(os.path.join(home_claude, "teams"))
            with mock.patch("os.path.expanduser", side_effect=lambda p: home + p[1:] if p.startswith("~") else p):
                with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": cfg}):
                    self.assertTrue(teamster._has_team())
                env = {k: v for k, v in os.environ.items() if k != "CLAUDE_CONFIG_DIR"}
                with mock.patch.dict(os.environ, env, clear=True):
                    self.assertEqual(teamster._claude_config_dir(), home_claude)
                    self.assertFalse(teamster._has_team())

    def test_unset_or_empty_falls_back_to_home(self):
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": ""}):
            self.assertEqual(teamster._claude_config_dir(), os.path.join(os.path.expanduser("~"), ".claude"))


class RemoteJsonTest(RemoteBase):
    def test_json_supplies_url_and_host_when_env_is_absent(self):
        self.write_remote()
        self.run_hook({"hook_event_name": "PostToolUse", "session_id": "rjsess000001", "tool_name": "Read"},
                      drop=("TEAMSTER_HOOK_SERVER_URL",))
        self.assertEqual(len(self.srv.posted), 1)
        self.assertEqual(self.srv.posted[0]["_host"], "winbox")

    def test_env_beats_json(self):
        self.write_remote(hub_url="http://127.0.0.1:9/event", host="fromjson")
        self.run_hook({"hook_event_name": "PostToolUse", "session_id": "rjsess000002", "tool_name": "Read"},
                      {"TEAMSTER_HOOK_SERVER_URL": self.srv.url, "TEAMSTER_HOST": "fromenv"})
        self.assertEqual(self.srv.posted[0]["_host"], "fromenv")

    def test_bad_or_missing_json_falls_through_silently(self):
        for content in (None, "{not json", "[1,2]", '{"hub_url": 7, "host": null}', "\xef\xbb\xbf"):
            with self.subTest(content=content):
                path = os.path.join(self.base, "etc", "teamster-remote.json")
                if os.path.exists(path):
                    os.unlink(path)
                if content is not None:
                    with open(path, "w", encoding="utf-8") as f:
                        f.write(content)
                with mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": self.base}):
                    self.assertEqual(teamster._remote_str(teamster._remote_config(), "hub_url"), "")
                r = self.run_hook({"hook_event_name": "PostToolUse", "session_id": "rjsess000003", "tool_name": "Read"},
                                  drop=("TEAMSTER_HOOK_SERVER_URL",))
                self.assertEqual(r.returncode, 0)

    def test_basedir_order_env_then_script_tree_then_home(self):
        with tempfile.TemporaryDirectory() as d:
            env_base, home = os.path.join(d, "envbase"), os.path.join(d, "home")
            os.makedirs(os.path.join(home, "teamster", "etc"))
            with open(os.path.join(home, "teamster", "etc", "teamster-remote.json"), "w") as f:
                json.dump({"host": "home"}, f)
            tree = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(teamster.__file__)), "..", ".."))
            noenv = {k: v for k, v in os.environ.items() if k != "TEAMSTER_BASEDIR"}
            with mock.patch("os.path.expanduser", side_effect=lambda p: p.replace("~", home)):
                with mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": env_base}):
                    self.assertEqual(teamster._basedir(), env_base)
                with mock.patch.dict(os.environ, noenv, clear=True):
                    self.assertEqual(teamster._basedir(), tree)
                    self.assertNotEqual(teamster._remote_config().get("host"), "home")
                    with mock.patch("os.path.isfile", return_value=False):
                        self.assertEqual(teamster._basedir(), os.path.join(home, "teamster"))
                        self.assertEqual(teamster._remote_config()["host"], "home")

    def test_basedir_layouts_and_decoy_parent(self):
        with tempfile.TemporaryDirectory() as d:
            base = os.path.join(d, "usr", "local", "teamster")
            for sub in ("lib/hook", "bin", "etc"):
                os.makedirs(os.path.join(base, sub))
            open(os.path.join(base, "lib", "hook", "teamster.py"), "w").close()
            os.makedirs(os.path.join(d, "usr", "local", "etc"))
            os.makedirs(os.path.join(d, "usr", "local", "lib"))
            noenv = {k: v for k, v in os.environ.items() if k != "TEAMSTER_BASEDIR"}
            for sub in ("lib/hook", "bin"):
                with self.subTest(sub), mock.patch.dict(os.environ, noenv, clear=True), \
                        mock.patch.object(teamster, "__file__", os.path.join(base, sub, "teamster")):
                    self.assertEqual(teamster._basedir(), base)
            with mock.patch.dict(os.environ, noenv, clear=True), \
                    mock.patch.object(teamster, "__file__", os.path.join(d, "usr", "local", "stray", "x", "teamster")):
                self.assertEqual(teamster._basedir(), os.path.join(os.path.expanduser("~"), "teamster"))

    def test_claude_config_dir_expands_tilde(self):
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": "~/cfgx"}):
            self.assertEqual(teamster._claude_config_dir(), os.path.expanduser("~/cfgx"))

    def test_bom_prefixed_json_is_read(self):
        path = os.path.join(self.base, "etc", "teamster-remote.json")
        with open(path, "wb") as f:
            f.write(b"\xef\xbb\xbf" + json.dumps({"hub_url": "http://h:1/event", "host": "b"}).encode())
        with mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": self.base}):
            self.assertEqual(teamster._remote_str(teamster._remote_config(), "host"), "b")

    def test_unknown_keys_are_ignored_and_whitespace_trimmed(self):
        self.write_remote(codex_otel_port=4329, future={"x": 1}, host="  box  ")
        with mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": self.base}):
            cfg = teamster._remote_config()
            self.assertEqual(teamster._remote_str(cfg, "host"), "box")
            self.assertEqual(cfg["codex_otel_port"], 4329)


if __name__ == "__main__":
    unittest.main()
