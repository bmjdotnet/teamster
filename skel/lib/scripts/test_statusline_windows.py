#!/usr/bin/env python3
"""teamster-statusline.py on Windows: the detached post (no os.fork), the
non-POSIX chain split, and the teamster-remote.json hub resolution. The
Windows branches are exercised by patching sys.platform and subprocess; the
real DETACHED_PROCESS spawn is NOT exercised on Linux."""
import importlib.util
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
_PATH = os.path.join(HERE, "teamster-statusline.py")


def _load():
    spec = importlib.util.spec_from_file_location("statusline_under_test", _PATH)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


sl = _load()


class SplitChainTest(unittest.TestCase):
    def setUp(self):
        p = mock.patch("shutil.which", return_value=None)
        p.start()
        self.addCleanup(p.stop)

    def test_posix_is_plain_whitespace_split(self):
        with mock.patch.object(sys, "platform", "linux"):
            self.assertEqual(sl.split_chain('a "b c" d'), ["a", '"b', 'c"', "d"])

    def test_windows_keeps_quoted_program_path_whole(self):
        with mock.patch.object(sys, "platform", "win32"):
            self.assertEqual(sl.split_chain('"C:\\Program Files\\x\\y.exe" --flag one'),
                             ["C:\\Program Files\\x\\y.exe", "--flag", "one"])

    def test_windows_resolves_cmd_shims_through_which(self):
        with mock.patch.object(sys, "platform", "win32"), \
                mock.patch("shutil.which", side_effect=lambda n: "C:\\n\\npx.cmd" if n == "npx" else None):
            self.assertEqual(sl.split_chain("npx -y ccstatusline"), ["C:\\n\\npx.cmd", "-y", "ccstatusline"])
            self.assertEqual(sl.split_chain("nosuch a"), ["nosuch", "a"])

    def test_windows_backslashes_are_not_escapes(self):
        with mock.patch.object(sys, "platform", "win32"):
            self.assertEqual(sl.split_chain("C:\\tools\\node.exe C:\\s\\line.js"),
                             ["C:\\tools\\node.exe", "C:\\s\\line.js"])


class DetachTest(unittest.TestCase):
    def setUp(self):
        self.sink = sl.Sink("h", "http://x/context")
        self.sink.sid = "s1"

    def test_windows_spawns_detached_child_and_never_forks(self):
        popen = mock.MagicMock()
        # A plain Mock, checked afterwards: a fork that raised would be swallowed
        # by post_detached's own except-and-fall-back, so a raising stub cannot fail.
        with mock.patch.object(sys, "platform", "win32"), \
                mock.patch.object(sl.subprocess, "Popen", return_value=popen) as P, \
                mock.patch.object(sl.os, "fork", create=True) as fork, \
                mock.patch.object(sl, "post_all") as inline:
            sl.post_detached(self.sink, "http://x/context", ['{"a":1}'])
        self.assertFalse(fork.called, "post_detached forked on Windows")
        self.assertFalse(inline.called, "post_detached fell back to posting inline")
        args, kw = P.call_args
        self.assertEqual(args[0][1:], [os.path.abspath(sl.__file__), "--post-detached"])
        self.assertEqual(kw["creationflags"] & 0x8, 0x8)
        self.assertEqual(kw["creationflags"] & 0x200, 0x200)
        sent = json.loads(popen.stdin.write.call_args[0][0].decode("utf-8"))
        self.assertEqual(sent, {"host": "h", "url": "http://x/context", "sid": "s1", "bodies": ['{"a":1}']})
        popen.stdin.close.assert_called_once()

    def test_windows_spawn_failure_falls_back_to_inline_post(self):
        with tempfile.TemporaryDirectory() as d, \
                mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": d}), \
                mock.patch.object(sys, "platform", "win32"), \
                mock.patch.object(sl.subprocess, "Popen", side_effect=OSError("nope")), \
                mock.patch.object(sl, "post_all") as pa:
            sl.post_detached(self.sink, "http://x/context", ["b"])
        pa.assert_called_once()

    def test_child_mode_posts_the_bodies_from_stdin(self):
        job = {"host": "h", "url": "http://x/context", "sid": "s1", "bodies": ["b1", "b2"]}
        stdin = mock.MagicMock()
        stdin.buffer = io.BytesIO(json.dumps(job).encode("utf-8"))
        with mock.patch.object(sys, "stdin", stdin), mock.patch.object(sl, "post_all") as pa:
            sl.run_detached_child()
        sink, url, bodies = pa.call_args[0]
        self.assertEqual((sink.host, sink.sid, url, bodies), ("h", "s1", "http://x/context", ["b1", "b2"]))

    def test_child_mode_end_to_end_posts(self):
        import http.server
        import threading
        got = []

        class H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                got.append(self.rfile.read(int(self.headers["Content-Length"])))
                self.send_response(200)
                self.send_header("Content-Length", "0")
                self.end_headers()

        httpd = http.server.HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        self.addCleanup(httpd.server_close)
        self.addCleanup(httpd.shutdown)
        url = "http://127.0.0.1:%d/context" % httpd.server_port
        job = json.dumps({"host": "h", "url": url, "sid": "s", "bodies": ['{"k":"\u00e9"}']}).encode("utf-8")
        with tempfile.TemporaryDirectory() as d:
            r = subprocess.run([sys.executable, _PATH, "--post-detached"], input=job, capture_output=True,
                               env=dict(os.environ, TEAMSTER_BASEDIR=d), timeout=30)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(got[0].decode("utf-8")), {"k": "\u00e9"})


class HubResolutionTest(unittest.TestCase):
    def _run(self, payload, env):
        e = {k: v for k, v in os.environ.items() if not k.startswith("TEAMSTER_")}
        e.update(env)
        return subprocess.run([sys.executable, _PATH], input=json.dumps(payload).encode(), capture_output=True,
                              env=e, timeout=30)

    def test_remote_json_url_is_used_when_env_absent(self):
        import http.server
        import threading
        got = []

        class H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                got.append((self.path, json.loads(self.rfile.read(int(self.headers["Content-Length"])))))
                self.send_response(200)
                self.send_header("Content-Length", "0")
                self.end_headers()

        httpd = http.server.HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        self.addCleanup(httpd.server_close)
        self.addCleanup(httpd.shutdown)
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, "etc"))
            with open(os.path.join(d, "etc", "teamster-remote.json"), "w") as f:
                json.dump({"version": 1, "hub_url": "http://127.0.0.1:%d/event" % httpd.server_port, "host": "winbox"}, f)
            payload = {"session_id": "11111111-2222-3333-4444-555555555555",
                       "context_window": {"used_percentage": 12, "context_window_size": 200000,
                                          "current_usage": {"input_tokens": 1}}}
            r = self._run(payload, {"TEAMSTER_BASEDIR": d})
        self.assertEqual(r.returncode, 0, r.stderr)
        import time
        for _ in range(50):
            if got:
                break
            time.sleep(0.1)
        self.assertTrue(got, "no /context post reached the URL from teamster-remote.json")
        self.assertEqual(got[0][0], "/context")


if __name__ == "__main__":
    unittest.main()
