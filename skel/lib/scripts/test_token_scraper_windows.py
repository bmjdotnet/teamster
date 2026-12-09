"""CLAUDE_CONFIG_DIR, cross-platform lock and pythonw logging for token-scraper.

Windows paths run against a fake msvcrt module and a patched sys.platform;
real msvcrt.locking semantics are untested here.
"""
from __future__ import annotations

import importlib.util
import logging
import logging.handlers
import os
import shutil
import sys
import tempfile
import types
import unittest
from unittest import mock

_HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "token_scraper_win", os.path.join(_HERE, "token-scraper.py"))
ts = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(ts)


_PIN = {}


def setUpModule():
    _PIN["dir"] = tempfile.mkdtemp()
    _PIN["old"] = os.environ.get("TEAMSTER_BASEDIR")
    os.environ["TEAMSTER_BASEDIR"] = _PIN["dir"]


def tearDownModule():
    if _PIN["old"] is None:
        os.environ.pop("TEAMSTER_BASEDIR", None)
    else:
        os.environ["TEAMSTER_BASEDIR"] = _PIN["old"]
    shutil.rmtree(_PIN["dir"], ignore_errors=True)


class ClaudeDirTest(unittest.TestCase):
    def test_default_is_home_dot_claude(self):
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop("CLAUDE_CONFIG_DIR", None)
            self.assertEqual(
                ts._claude_dir(),
                os.path.join(os.path.expanduser("~"), ".claude"))

    def test_env_override(self):
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": "/x/cfg"}):
            self.assertEqual(ts._claude_dir(), "/x/cfg")

    def test_configured_model_reads_override(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d, True)
        with open(os.path.join(d, "settings.json"), "w") as f:
            f.write('{"model": "claude-x"}')
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": d}):
            self.assertEqual(ts._configured_model(), "claude-x")


class BasedirAndRemoteConfigTest(unittest.TestCase):
    def setUp(self):
        self.tree = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tree, True)
        os.makedirs(os.path.join(self.tree, "lib", "hook"))
        os.makedirs(os.path.join(self.tree, "lib", "scripts"))
        os.makedirs(os.path.join(self.tree, "etc"))
        open(os.path.join(self.tree, "lib", "hook", "teamster.py"), "w").close()
        self.fake_file = os.path.join(self.tree, "lib", "scripts", "token-scraper.py")
        env = {k: v for k, v in os.environ.items()
               if k not in ("TEAMSTER_BASEDIR", "TEAMSTER_HOOK_SERVER_URL",
                            "TEAMSTER_TELEMETRY_URL", "TEAMSTER_HOST")}
        p = mock.patch.dict(os.environ, env, clear=True)
        p.start()
        self.addCleanup(p.stop)
        p = mock.patch.dict(ts._basedir.__globals__, {"__file__": self.fake_file})
        p.start()
        self.addCleanup(p.stop)

    def _write_cfg(self, text):
        with open(os.path.join(self.tree, "etc", "teamster-remote.json"), "w") as f:
            f.write(text)

    def test_script_tree_step(self):
        self.assertEqual(ts._basedir(), os.path.abspath(self.tree))

    def test_env_beats_script_tree(self):
        with mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": "/elsewhere"}):
            self.assertEqual(ts._basedir(), "/elsewhere")

    def test_data_dir_follows_script_tree(self):
        self.assertEqual(ts._data_dir(), os.path.join(os.path.abspath(self.tree), "var"))

    def test_no_tree_falls_back_to_home(self):
        other = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, other, True)
        with mock.patch.dict(ts._basedir.__globals__,
                             {"__file__": os.path.join(other, "a", "b", "x.py")}):
            self.assertEqual(ts._basedir(),
                             os.path.join(os.path.expanduser("~"), "teamster"))

    def test_json_supplies_url_and_host(self):
        self._write_cfg('{"hub_url": "http://hub:9125/event", "host": "WinBox"}')
        self.assertEqual(ts._telemetry_url(), "http://hub:9125/telemetry")
        self.assertEqual(ts._remote_str(ts._remote_config(), "host"), "WinBox")

    def test_env_beats_json(self):
        self._write_cfg('{"hub_url": "http://hub:9125/event"}')
        with mock.patch.dict(os.environ,
                             {"TEAMSTER_HOOK_SERVER_URL": "http://env:1/event"}):
            self.assertEqual(ts._telemetry_url(), "http://env:1/telemetry")

    def test_bad_or_absent_json_falls_to_default(self):
        self.assertEqual(ts._telemetry_url(), "http://localhost:9125/telemetry")
        self._write_cfg("{not json")
        self.assertEqual(ts._telemetry_url(), "http://localhost:9125/telemetry")
        self._write_cfg("[1]")
        self.assertEqual(ts._remote_config(), {})

    def test_bom_tolerated(self):
        with open(os.path.join(self.tree, "etc", "teamster-remote.json"), "wb") as f:
            f.write(b'\xef\xbb\xbf{"host": "h"}')
        self.assertEqual(ts._remote_config(), {"host": "h"})


class SessionGlobTest(unittest.TestCase):
    def test_default_glob_honours_override(self):
        with mock.patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": "/x/cfg"}):
            self.assertEqual(ts._default_session_glob(),
                             os.path.join("/x/cfg", "projects", "*", "*.jsonl"))

    def test_unlock_calls_lk_unlck_on_windows(self):
        calls = []
        fake = types.SimpleNamespace(
            LK_UNLCK=0, locking=lambda fd, m, n: calls.append((m, n)))
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d, True)
        with mock.patch.object(sys, "platform", "win32"), \
                mock.patch.dict(sys.modules, {"msvcrt": fake}):
            with open(os.path.join(d, "l"), "a") as f:
                ts._unlock_file(f)
        self.assertEqual(calls, [(0, 1)])


class LockFileTest(unittest.TestCase):
    def setUp(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d, True)
        self.path = os.path.join(d, ".lock")

    def test_posix_second_holder_refused(self):
        a = open(self.path, "a")
        b = open(self.path, "a")
        self.addCleanup(a.close)
        self.addCleanup(b.close)
        self.assertTrue(ts._lock_file(a))
        self.assertFalse(ts._lock_file(b))

    def test_windows_uses_msvcrt(self):
        calls = []
        fake = types.SimpleNamespace(LK_NBLCK=2)

        def locking(fd, mode, n):
            calls.append((mode, n))
        fake.locking = locking
        with mock.patch.object(sys, "platform", "win32"), \
                mock.patch.dict(sys.modules, {"msvcrt": fake}):
            with open(self.path, "a") as f:
                self.assertTrue(ts._lock_file(f))
        self.assertEqual(calls, [(2, 1)])

    def test_windows_held_returns_false(self):
        def locking(fd, mode, n):
            raise OSError(13, "locked")
        fake = types.SimpleNamespace(LK_NBLCK=2, locking=locking)
        with mock.patch.object(sys, "platform", "win32"), \
                mock.patch.dict(sys.modules, {"msvcrt": fake}):
            with open(self.path, "a") as f:
                self.assertFalse(ts._lock_file(f))

    def test_no_primitive_returns_none(self):
        with mock.patch.object(sys, "platform", "win32"), \
                mock.patch.dict(sys.modules, {"msvcrt": None}):
            with open(self.path, "a") as f:
                self.assertIsNone(ts._lock_file(f))

    def test_bd_lock_unlocked_when_no_primitive(self):
        stub = types.SimpleNamespace(
            dry_run=False, _bd_state_dir=os.path.dirname(self.path))
        with mock.patch.object(ts, "_lock_file", return_value=None):
            f = ts.Scraper._bd_lock(stub)
        self.assertIsNotNone(f)
        f.close()

    def test_bd_lock_none_when_held(self):
        stub = types.SimpleNamespace(
            dry_run=False, _bd_state_dir=os.path.dirname(self.path))
        with mock.patch.object(ts, "_lock_file", return_value=False):
            self.assertIsNone(ts.Scraper._bd_lock(stub))


class SetupLoggingTest(unittest.TestCase):
    def setUp(self):
        self.root = logging.getLogger()
        self.saved = (self.root.handlers[:], self.root.level)
        self.root.handlers[:] = []
        self.base = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.base, True)

    def tearDown(self):
        for h in self.root.handlers:
            h.close()
        self.root.handlers[:], self.root.level = self.saved

    def test_stderr_none_logs_to_file(self):
        with mock.patch.object(sys, "stderr", None), \
                mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": self.base}):
            ts._setup_logging()
            logging.info("hello pythonw")
        for h in self.root.handlers:
            h.flush()
        with open(os.path.join(self.base, "var", "token-scraper.log")) as f:
            self.assertIn("hello pythonw", f.read())

    def test_pythonw_handler_rotates(self):
        with mock.patch.object(sys, "stderr", None), \
                mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": self.base}):
            ts._setup_logging()
        h = self.root.handlers[0]
        self.assertIsInstance(h, logging.handlers.RotatingFileHandler)
        self.assertEqual(h.maxBytes, 5 * 1024 * 1024)
        self.assertEqual(h.backupCount, 2)

    def test_stderr_none_unwritable_dir_does_not_crash(self):
        blocker = os.path.join(self.base, "file")
        open(blocker, "w").close()
        with mock.patch.object(sys, "stderr", None), \
                mock.patch.dict(os.environ, {"TEAMSTER_BASEDIR": blocker}):
            ts._setup_logging()
            logging.info("still fine")

    def test_stderr_present_uses_stream(self):
        ts._setup_logging()
        self.assertTrue(any(isinstance(h, logging.StreamHandler)
                            for h in self.root.handlers))


if __name__ == "__main__":
    unittest.main()
