#!/usr/bin/env python3
"""Tests for codex-rollout-context.py: the rollout-tailing context gauge."""
from __future__ import annotations

import importlib.util
import json
import logging
import logging.handlers
import os
import shutil
import sys
import tempfile
import threading
import time
import types
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest import mock

_HERE = os.path.dirname(os.path.abspath(__file__))


def _load(name, filename):
    spec = importlib.util.spec_from_file_location(name, os.path.join(_HERE, filename))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


rc = _load("codex_rollout_context", "codex-rollout-context.py")
sub = _load("codex_context_subscriber_for_rc", "codex-context-subscriber.py")

TID = "01a0f901-15a4-7b03-83eb-93658038dbb9"
PARENT = "01a0f901-0000-7b03-83eb-000000000000"


def meta_line(tid=TID, session_id=None, parent=None, nickname=None, role=None, pad=0,
              source=None):
    payload = {"id": tid, "cwd": "/w", "originator": "codex-tui", "cli_version": "0.174.0"}
    if session_id:
        payload["session_id"] = session_id
    if parent:
        payload["parent_thread_id"] = parent
        payload["agent_nickname"] = nickname
        payload["agent_role"] = role
    if source:
        payload["thread_source"] = source
    if pad:
        payload["base_instructions"] = {"text": "x" * pad}
    return json.dumps({"timestamp": "2026-12-05T00:00:00Z", "type": "session_meta",
                       "payload": payload})


def turn_line(model="gpt-6-sol", turn="turn-1"):
    return json.dumps({"type": "turn_context", "payload": {"model": model, "turn_id": turn}})


def usage(total, inp=None):
    return {"input_tokens": inp if inp is not None else total - 10,
            "cached_input_tokens": 4, "cache_write_input_tokens": 0,
            "output_tokens": 10, "reasoning_output_tokens": 3, "total_tokens": total}


def count_line(last_total, window=258400, cum=None):
    info = {"total_token_usage": usage(cum or last_total * 3),
            "last_token_usage": usage(last_total)}
    if window is not None:
        info["model_context_window"] = window
    return json.dumps({"type": "event_msg", "payload": {"type": "token_count", "info": info}})


def record_line(total):
    return json.dumps({"type": "token_usage_record", "payload": {"usage": usage(total)}})


def _camel(u):
    return {"totalTokens": u["total_tokens"], "inputTokens": u["input_tokens"],
            "cachedInputTokens": u["cached_input_tokens"], "outputTokens": u["output_tokens"],
            "reasoningOutputTokens": u["reasoning_output_tokens"]}


def _params(tid, last_total, window=258400, turn="turn-1"):
    """thread/tokenUsage/updated params built from the fixture numbers alone."""
    return {"threadId": tid, "turnId": turn,
            "tokenUsage": {"total": _camel(usage(last_total * 3)),
                           "last": _camel(usage(last_total)),
                           "modelContextWindow": window}}


class _Hub:
    def __init__(self, fail=False):
        outer = self
        self.context, self.session = [], []
        self.fail = fail

        class H(BaseHTTPRequestHandler):
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                if outer.fail:
                    self.send_response(500)
                    self.end_headers()
                    return
                (outer.context if self.path == "/context" else outer.session).append(body)
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"{}")

            def log_message(self, *a):
                pass

        self.srv = HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.srv.server_address[1]

    def close(self):
        self.srv.shutdown()
        self.srv.server_close()


class _Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="rc-test-")
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.hub = _Hub()
        self.addCleanup(self.hub.close)
        self.root = os.path.join(self.tmp, "sessions")
        self.day = os.path.join(self.root, "2026", "12", "05")
        os.makedirs(self.day)
        self.path = os.path.join(self.day, "rollout-2026-12-05T00-00-00-%s.jsonl" % TID)
        patcher = mock.patch.object(rc, "_POLL_S", 0.01)
        patcher.start()
        self.addCleanup(patcher.stop)

    def write(self, *lines, path=None, mode="w"):
        with open(path or self.path, mode, encoding="utf-8", newline="\n") as f:
            for line in lines:
                f.write(line + "\n")

    def tailer(self, **kw):
        t = rc.Tailer(roots=[self.root], context_url=self.hub.base + "/context",
                      session_url=self.hub.base + "/session", host="h1", username="u1", **kw)
        return t

    def cycle(self, t):
        t._last_discover = float("-inf")
        t.run_once()


class BodyParityTest(_Base):
    """The tailer must send exactly what codex-context-subscriber would."""

    def _subscriber_for(self, thread):
        s = sub.Subscriber(sock_path="/none", context_url="http://h:1/context",
                           host="h1", username="u1")
        s._learn_thread(thread, model="gpt-6-sol")
        return s

    def test_lead_bodies_match_subscriber(self):
        self.write(meta_line(), turn_line(), count_line(51680))
        t = self.tailer()
        self.cycle(t)
        self.assertEqual(1, len(self.hub.context))
        self.assertEqual(1, len(self.hub.session))
        s = self._subscriber_for({"id": TID, "cwd": "/w", "originator": "codex-tui",
                                  "cliVersion": "0.174.0"})
        self.assertEqual(s.build_payload(_params(TID, 51680)), self.hub.context[0])
        self.assertEqual(s.build_session(TID), self.hub.session[0])
        self.assertEqual(20.0, self.hub.context[0]["used_percentage"])

    def test_subagent_bodies_match_subscriber(self):
        self.write(meta_line(tid=TID, session_id=PARENT, parent=PARENT,
                             nickname="Avi cenna", role="reviewer"),
                   turn_line(), count_line(1000))
        self.cycle(self.tailer())
        s = self._subscriber_for({"id": TID, "sessionId": PARENT, "parentThreadId": PARENT,
                                  "agentNickname": "Avi cenna", "agentRole": "reviewer",
                                  "cwd": "/w", "originator": "codex-tui",
                                  "cliVersion": "0.174.0"})
        body = self.hub.context[0]
        self.assertEqual("@Avi-cenna", body["agent_name"])
        self.assertEqual(PARENT, body["session_id"])
        self.assertEqual(s.build_payload(_params(TID, 1000)), body)
        self.assertEqual(s.build_session(TID), self.hub.session[0])
        self.assertEqual("subagent", self.hub.session[0]["relationship"])

    def test_context_source_and_runtime_travel_together(self):
        self.write(meta_line(), count_line(10))
        self.cycle(self.tailer())
        b = self.hub.context[0]
        self.assertEqual(("codex", "codex_appserver"), (b["runtime"], b["context_source"]))

    def test_pct_clamped_when_last_exceeds_window(self):
        self.write(meta_line(), count_line(300000, window=258400))
        self.cycle(self.tailer())
        self.assertEqual(100.0, self.hub.context[0]["used_percentage"])


class GuardianTest(_Base):
    def test_guardian_rollout_posts_nothing(self):
        self.write(meta_line(tid=TID, session_id=PARENT, parent=PARENT, source="guardian_review"),
                   turn_line(model="codex-auto-review"), count_line(5000))
        t = self.tailer()
        self.cycle(t)
        self.assertEqual([], self.hub.context)
        self.assertEqual([], self.hub.session)

    def test_predicate_is_exact_and_independent_of_parent(self):
        for src, guardian in (("guardian_review", True), ("Guardian_Review", False),
                              (" guardian_review", False), ("subagent", False), (None, False)):
            ro = rc._Rollout("x")
            ro.apply(json.loads(meta_line(tid=TID, session_id=PARENT, parent=PARENT, source=src)))
            self.assertEqual(guardian, ro.guardian, src)
        ro = rc._Rollout("x")
        ro.apply(json.loads(meta_line(tid=TID, source="guardian_review")))
        self.assertTrue(ro.guardian)

    def test_non_guardian_subagent_still_posts(self):
        self.write(meta_line(tid=TID, session_id=PARENT, parent=PARENT, nickname="Bohr",
                             source="subagent"), turn_line(), count_line(1000))
        self.cycle(self.tailer())
        self.assertEqual(["@Bohr"], [b["agent_name"] for b in self.hub.context])

    def test_nameless_subagent_uses_the_random_id_tail(self):
        self.assertEqual("@4e5f6a7b", rc._subagent_name(None, None, "01a2455c-4d37-7e8f-9a1b-2c3d4e5f6a7b"))
        self.assertEqual("@abc", rc._subagent_name(None, None, "abc"))
        self.assertEqual("@Avi-cenna", rc._subagent_name(" Avi  cenna ", None, "x"))


class TailingTest(_Base):
    def test_sends_only_on_change_and_coalesces_to_latest(self):
        self.write(meta_line(), count_line(100), count_line(200), count_line(300))
        t = self.tailer()
        self.cycle(t)
        self.assertEqual([300], [b["total_input_tokens"] for b in self.hub.context])
        self.cycle(t)
        self.assertEqual(1, len(self.hub.context))
        self.write(count_line(400), mode="a")
        self.cycle(t)
        self.assertEqual([300, 400], [b["total_input_tokens"] for b in self.hub.context])

    def test_same_reading_again_is_not_resent(self):
        self.write(meta_line(), count_line(500))
        t = self.tailer()
        self.cycle(t)
        self.write(count_line(500), mode="a")
        self.cycle(t)
        self.assertEqual(1, len(self.hub.context))

    def test_token_usage_record_is_ignored(self):
        self.write(meta_line(), count_line(100), record_line(999999))
        self.cycle(self.tailer())
        self.assertEqual([100], [b["total_input_tokens"] for b in self.hub.context])

    def test_count_without_window_skipped_with_one_warning(self):
        self.write(meta_line(), count_line(100, window=None))
        t = self.tailer()
        with self.assertLogs(level="WARNING") as cm:
            self.cycle(t)
            self.write(count_line(200, window=None), mode="a")
            self.cycle(t)
        self.assertEqual([], self.hub.context)
        self.assertEqual(1, sum("no model_context_window" in m for m in cm.output))

    def test_partial_trailing_line_waits_for_newline(self):
        self.write(meta_line(), count_line(100))
        t = self.tailer()
        self.cycle(t)
        half = count_line(200)
        with open(self.path, "a", newline="\n") as f:
            f.write(half[:30])
        self.cycle(t)
        self.assertEqual(1, len(self.hub.context))
        with open(self.path, "a", newline="\n") as f:
            f.write(half[30:] + "\n")
        self.cycle(t)
        self.assertEqual([100, 200], [b["total_input_tokens"] for b in self.hub.context])

    def test_crlf_lines_are_read(self):
        with open(self.path, "w", newline="") as f:
            f.write(meta_line() + "\r\n" + count_line(100) + "\r\n")
        self.cycle(self.tailer())
        self.assertEqual([100], [b["total_input_tokens"] for b in self.hub.context])

    def test_truncated_file_is_reread_from_the_start(self):
        self.write(meta_line(), count_line(100), count_line(150))
        t = self.tailer()
        self.cycle(t)
        self.write(meta_line(), count_line(7))
        self.cycle(t)
        self.assertEqual([150, 7], [b["total_input_tokens"] for b in self.hub.context])

    def test_model_tracked_and_codex_auto_review_ignored(self):
        self.write(meta_line(), turn_line("gpt-6-sol"), turn_line("codex-auto-review"),
                   count_line(10))
        self.cycle(self.tailer())
        self.assertEqual("gpt-6-sol", self.hub.context[0]["model"])
        self.assertEqual("gpt-6-sol", self.hub.session[0]["model"])

    def test_model_change_reposts_session(self):
        self.write(meta_line(), turn_line("gpt-6-sol"), count_line(10))
        t = self.tailer()
        self.cycle(t)
        self.write(turn_line("gpt-6-astra"), count_line(20), mode="a")
        self.cycle(t)
        self.assertEqual(["gpt-6-sol", "gpt-6-astra"], [b["model"] for b in self.hub.session])

    def test_session_heartbeat_only_while_growing(self):
        self.write(meta_line(), count_line(10))
        t = self.tailer()
        with mock.patch.object(rc, "_SESSION_HEARTBEAT_S", 0.0):
            self.cycle(t)
            self.cycle(t)
            self.assertEqual(1, len(self.hub.session))
            self.write(count_line(20), mode="a")
            self.cycle(t)
        self.assertEqual(2, len(self.hub.session))

    def test_file_without_identity_line_is_skipped(self):
        self.write(count_line(10))
        self.cycle(self.tailer())
        self.assertEqual([], self.hub.context)


class BoundedReadTest(_Base):
    def test_new_large_file_is_read_from_meta_plus_tail_only(self):
        pad = 3 * 1024 * 1024
        lines = [meta_line(pad=0), count_line(111)]
        lines += [json.dumps({"type": "response_item", "payload": {"x": "y" * 900}})
                  for _ in range(pad // 900)]
        lines += [turn_line("gpt-6-sol"), count_line(222)]
        self.write(*lines)
        size = os.path.getsize(self.path)
        self.assertGreater(size, 2 * rc._TAIL_BYTES)

        read = []
        real_open = open

        class Counting:
            def __init__(self, f):
                self.f = f

            def read(self, n=-1):
                d = self.f.read(n)
                read.append(len(d))
                return d

            def readline(self, n=-1):
                d = self.f.readline(n)
                read.append(len(d))
                return d

            def __getattr__(self, name):
                return getattr(self.f, name)

            def __enter__(self):
                return self

            def __exit__(self, *a):
                self.f.close()

        def counting_open(path, *a, **kw):
            f = real_open(path, *a, **kw)
            return Counting(f) if str(path) == self.path else f

        with mock.patch.object(rc, "open", counting_open, create=True):
            t = self.tailer()
            self.cycle(t)
        self.assertLess(sum(read), rc._TAIL_BYTES + 4096)
        self.assertEqual([222], [b["total_input_tokens"] for b in self.hub.context])
        before = len(read)
        with mock.patch.object(rc, "open", counting_open, create=True):
            self.cycle(t)
        self.assertEqual(before, len(read))

    def test_incremental_polls_read_only_appended_bytes(self):
        self.write(meta_line(), count_line(10))
        t = self.tailer()
        self.cycle(t)
        ro = next(iter(t.files.values()))
        off = ro.offset
        self.write(count_line(20), mode="a")
        self.cycle(t)
        self.assertEqual(off + len(count_line(20)) + 1, ro.offset)

    def test_per_poll_read_is_capped(self):
        self.write(meta_line(), count_line(10))
        t = self.tailer()
        self.cycle(t)
        lines = [json.dumps({"type": "response_item", "payload": {"x": "z" * 1000}})
                 for _ in range(300)] + [count_line(77)]
        self.write(*lines, mode="a")
        with mock.patch.object(rc, "_MAX_READ_PER_POLL", 50 * 1024):
            ro = next(iter(t.files.values()))
            before = ro.offset
            t.poll_file(ro, time.monotonic())
            self.assertLessEqual(ro.offset - before, 50 * 1024)
            self.assertEqual(10, ro.last["totalTokens"])
        for _ in range(20):
            self.cycle(t)
        self.assertEqual(77, self.hub.context[-1]["total_input_tokens"])


class ReviewFixTest(_Base):
    def test_line_longer_than_read_cap_is_skipped_not_stalled(self):
        self.write(meta_line(), count_line(10))
        t = self.tailer()
        self.cycle(t)
        with open(self.path, "a", newline="\n") as f:
            f.write(json.dumps({"type": "response_item", "payload": {"img": "A" * 200000}}) + "\n")
            f.write(count_line(500) + "\n")
        with mock.patch.object(rc, "_MAX_READ_PER_POLL", 64 * 1024):
            for _ in range(10):
                self.cycle(t)
        self.assertEqual(500, self.hub.context[-1]["total_input_tokens"])
        ro = next(iter(t.files.values()))
        self.assertEqual(os.path.getsize(self.path), ro.offset)
        self.assertFalse(ro.skipping)

    def test_unchanged_file_is_not_opened(self):
        self.write(meta_line(), count_line(10))
        t = self.tailer()
        self.cycle(t)
        opens = []
        real_open = open

        def counting(path, *a, **kw):
            if str(path) == self.path:
                opens.append(path)
            return real_open(path, *a, **kw)
        with mock.patch.object(rc, "open", counting, create=True):
            for _ in range(3):
                self.cycle(t)
        self.assertEqual([], opens)

    def test_replaced_file_same_or_larger_size_is_reread(self):
        self.write(meta_line(), count_line(10))
        t = self.tailer()
        self.cycle(t)
        ro = next(iter(t.files.values()))
        ro.ident = (ro.ident[0], ro.ident[1] + 1)
        self.write(meta_line(), count_line(20))
        self.cycle(t)
        self.assertEqual([10, 20], [b["total_input_tokens"] for b in self.hub.context])

    def test_discovery_finds_nested_rollouts_via_scandir(self):
        deep = os.path.join(self.root, "a", "b", "c", "d")
        os.makedirs(deep)
        p2 = os.path.join(deep, "rollout-deep.jsonl")
        self.write(meta_line(), path=p2)
        self.write(meta_line())
        t = self.tailer()
        t.discover()
        self.assertEqual(sorted([self.path, p2]), sorted(t.files))


class DiscoveryTest(_Base):
    def test_only_recent_rollout_jsonl_files_are_tracked(self):
        recent = self.path
        old = os.path.join(self.day, "rollout-old.jsonl")
        self.write(meta_line(), count_line(1))
        self.write(meta_line(tid="old"), count_line(1), path=old)
        past = time.time() - rc._RECENT_S - 600
        os.utime(old, (past, past))
        for name in ("rollout-2026-01-01T00-00-00-x.jsonl.zst",
                     "rollout-compress-abc.tmp", "notes.jsonl", "rollout-x.json"):
            with open(os.path.join(self.day, name), "wb") as f:
                f.write(b"junk")
        t = self.tailer()
        t.discover()
        self.assertEqual([recent], sorted(t.files))

    def test_files_that_go_idle_or_vanish_are_dropped(self):
        self.write(meta_line(), count_line(1))
        t = self.tailer()
        t.discover()
        self.assertEqual(1, len(t.files))
        os.remove(self.path)
        t.discover()
        self.assertEqual({}, t.files)

    def test_discovery_runs_on_its_own_interval(self):
        t = self.tailer()
        t.run_once()
        self.write(meta_line(), count_line(5))
        t.run_once()
        self.assertEqual([], self.hub.context)
        with mock.patch.object(rc, "_DISCOVER_S", 0.0):
            t.run_once()
        self.assertEqual([5], [b["total_input_tokens"] for b in self.hub.context])


class PostFailureTest(_Base):
    def test_failed_post_is_retried_after_backoff_and_not_marked_sent(self):
        self.hub.fail = True
        self.write(meta_line(), count_line(100))
        t = self.tailer()
        self.cycle(t)
        self.assertEqual([], self.hub.context)
        self.assertGreater(t._post_blocked_until, time.monotonic())
        self.cycle(t)
        self.assertEqual(1, t._fail_streak)
        self.hub.fail = False
        t._post_blocked_until = 0.0
        self.cycle(t)
        self.assertEqual([100], [b["total_input_tokens"] for b in self.hub.context])

    def test_dead_hub_never_raises(self):
        t = rc.Tailer(roots=[self.root], context_url="http://127.0.0.1:9/context",
                      session_url="http://127.0.0.1:9/session", host="h", username="u")
        self.write(meta_line(), count_line(100))
        self.cycle(t)
        self.assertEqual(0, t.posted)

    def test_dry_run_prints_and_never_posts(self):
        out = []
        self.write(meta_line(), count_line(100))
        t = self.tailer(dry_run=True, printer=out.append)
        self.cycle(t)
        self.assertEqual(2, len(out))
        self.assertEqual([], self.hub.context)


class ConfigTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="rc-cfg-")
        self.addCleanup(shutil.rmtree, self.tmp, True)
        os.makedirs(os.path.join(self.tmp, "etc"))

    def _env(self, **kw):
        env = {"TEAMSTER_BASEDIR": self.tmp}
        env.update(kw)
        return mock.patch.dict(os.environ, env)

    def _cfg(self, obj):
        with open(os.path.join(self.tmp, "etc", "teamster-remote.json"), "w") as f:
            f.write(obj if isinstance(obj, str) else json.dumps(obj))

    def test_env_beats_json_beats_default(self):
        self._cfg({"hub_url": "http://hub-json:9125/event", "host": "json-host"})
        with self._env(), mock.patch.dict(os.environ):
            os.environ.pop("TEAMSTER_HOOK_SERVER_URL", None)
            os.environ.pop("TEAMSTER_HOST", None)
            self.assertEqual("http://hub-json:9125", rc._hub_base_url())
            self.assertEqual("json-host", rc._host())
        with self._env(TEAMSTER_HOOK_SERVER_URL="http://hub-env:1/event", TEAMSTER_HOST="env-host"):
            self.assertEqual("http://hub-env:1", rc._hub_base_url())
            self.assertEqual("env-host", rc._host())

    def test_absent_or_bad_json_falls_to_default(self):
        for content in (None, "{not json", "[1,2]", json.dumps({"hub_url": 5})):
            if content is not None:
                self._cfg(content)
            with self._env(), mock.patch.dict(os.environ):
                os.environ.pop("TEAMSTER_HOOK_SERVER_URL", None)
                self.assertEqual("http://localhost:9125", rc._hub_base_url())

    def test_bom_is_tolerated(self):
        with open(os.path.join(self.tmp, "etc", "teamster-remote.json"), "wb") as f:
            f.write(b"\xef\xbb\xbf" + json.dumps({"host": "bom-host"}).encode())
        with self._env(), mock.patch.dict(os.environ):
            os.environ.pop("TEAMSTER_HOST", None)
            self.assertEqual("bom-host", rc._host())

    def test_basedir_script_tree_step_requires_teamster_py(self):
        tree = os.path.join(self.tmp, "tree")
        os.makedirs(os.path.join(tree, "lib", "scripts"))
        os.makedirs(os.path.join(tree, "lib", "hook"))
        shutil.copy(os.path.join(_HERE, "codex-rollout-context.py"),
                    os.path.join(tree, "lib", "scripts", "codex-rollout-context.py"))
        probe = _load("rc_in_tree", os.path.join(tree, "lib", "scripts", "codex-rollout-context.py"))
        with mock.patch.dict(os.environ):
            os.environ.pop("TEAMSTER_BASEDIR", None)
            self.assertEqual("", probe._script_tree())
            open(os.path.join(tree, "lib", "hook", "teamster.py"), "w").close()
            self.assertEqual(os.path.realpath(tree), os.path.realpath(probe._script_tree()))
            self.assertEqual(os.path.realpath(tree), os.path.realpath(probe._basedir()))
            os.environ["TEAMSTER_BASEDIR"] = "/explicit"
            self.assertEqual("/explicit", probe._basedir())

    def test_codex_home_and_session_url(self):
        with mock.patch.dict(os.environ, {"CODEX_HOME": "/x/.codex"}):
            self.assertEqual("/x/.codex", rc._codex_home())
        self.assertEqual("http://h:1/session", rc._session_url("http://h:1/context"))


class LockAndLogTest(_Base):
    def _env(self):
        return mock.patch.dict(os.environ, {
            "TEAMSTER_BASEDIR": self.tmp, "CODEX_HOME": os.path.join(self.tmp, "codex"),
            "TEAMSTER_HOOK_SERVER_URL": self.hub.base + "/event"})

    def test_second_holder_refused_and_released_on_close(self):
        path = os.path.join(self.tmp, "var", "x.lock")
        a = rc._acquire_single_instance(path)
        self.assertIsNotNone(a)
        self.assertIsNone(rc._acquire_single_instance(path))
        a.close()
        b = rc._acquire_single_instance(path)
        self.assertIsNotNone(b)
        b.close()

    def test_windows_branch_uses_msvcrt(self):
        calls = []

        def locking(fd, mode, n):
            calls.append((mode, n))
            raise OSError(13, "locked")
        fake = types.SimpleNamespace(LK_NBLCK=2, locking=locking)
        with mock.patch.object(rc.sys, "platform", "win32"), \
                mock.patch.dict(sys.modules, {"msvcrt": fake}):
            self.assertIsNone(rc._acquire_single_instance(os.path.join(self.tmp, "w.lock")))
        self.assertEqual([(2, 1)], calls)

    def test_no_primitive_fails_open(self):
        with mock.patch.object(rc, "_lock_file", return_value=None):
            f = rc._acquire_single_instance(os.path.join(self.tmp, "o.lock"))
        self.assertIsNotNone(f)
        f.close()

    def test_refused_daemon_exits_zero_without_logging_to_file_under_pythonw(self):
        held = rc._acquire_single_instance(
            os.path.join(self.tmp, "var", "codex-rollout-context.lock"))
        self.addCleanup(held.close)
        root = logging.getLogger()
        before = list(root.handlers)
        with self._env(), mock.patch.object(sys, "stderr", None), \
                mock.patch.object(rc.Tailer, "run", side_effect=AssertionError("ran")):
            self.assertEqual(0, rc.main([]))
        self.assertEqual(before, list(root.handlers))
        self.assertFalse(os.path.exists(os.path.join(self.tmp, "var", "codex-rollout-context.log")))

    def test_rotation_only_with_lock(self):
        seen = []
        with self._env(), mock.patch.object(sys, "stderr", None), \
                mock.patch.object(rc, "_attach_file_log", lambda p, rotate: seen.append(rotate)), \
                mock.patch.object(rc.Tailer, "run", lambda self: 0):
            rc.main([])
            rc.main(["--dry-run"])
            rc.main(["--once"])
        self.assertEqual([True, False, False], seen)

    def test_rotating_handler_params(self):
        log = os.path.join(self.tmp, "var", "r.log")
        root = logging.getLogger()
        before = list(root.handlers)
        level = root.level
        try:
            rc._attach_file_log(log, rotate=True)
            h = [x for x in root.handlers if x not in before][0]
            self.assertIsInstance(h, logging.handlers.RotatingFileHandler)
            self.assertEqual((5 * 1024 * 1024, 2), (h.maxBytes, h.backupCount))
        finally:
            for h in [x for x in root.handlers if x not in before]:
                root.removeHandler(h)
                h.close()
            root.setLevel(level)

    def test_once_posts_and_exits(self):
        self.write(meta_line(), count_line(100))
        with self._env(), mock.patch.object(rc, "_codex_home", return_value=self.tmp):
            self.assertEqual(0, rc.main(["--once"]))
        self.assertEqual([100], [b["total_input_tokens"] for b in self.hub.context])

    def test_run_loop_stops_on_event(self):
        t = self.tailer()
        threading.Timer(0.2, t.stop.set).start()
        self.assertEqual(0, t.run())

    def test_crash_in_run_loop_exits_one(self):
        with self._env(), mock.patch.object(rc, "_codex_home", return_value=self.tmp), \
                mock.patch.object(rc.Tailer, "run_once", side_effect=RuntimeError("x")):
            with self.assertLogs(level="ERROR"):
                self.assertEqual(1, rc.main([]))

    def test_poison_file_is_skipped_logged_once_and_others_continue(self):
        other = os.path.join(self.day, "rollout-other.jsonl")
        self.write(meta_line(), count_line(10))
        self.write(meta_line(tid="other-thread"), count_line(20), path=other)
        t = self.tailer()
        real = t.poll_file

        def poll(ro, now):
            if ro.path == self.path:
                raise RuntimeError("poison")
            return real(ro, now)
        t.poll_file = poll
        with self.assertLogs(level="ERROR") as cm:
            self.cycle(t)
            self.cycle(t)
        self.assertEqual(1, sum("skipping file after error" in m for m in cm.output))
        self.assertEqual([20], [b["total_input_tokens"] for b in self.hub.context])

    def test_loop_level_failure_still_exits_one(self):
        with self._env(), mock.patch.object(rc, "_codex_home", return_value=self.tmp), \
                mock.patch.object(rc.Tailer, "discover", side_effect=RuntimeError("x")):
            with self.assertLogs(level="ERROR"):
                self.assertEqual(1, rc.main([]))

    def test_clean_exits_are_zero(self):
        held = rc._acquire_single_instance(
            os.path.join(self.tmp, "var", "codex-rollout-context.lock"))
        self.addCleanup(held.close)
        with self._env():
            self.assertEqual(0, rc.main([]))
        t = self.tailer()
        threading.Timer(0.1, t.stop.set).start()
        self.assertEqual(0, t.run())


if __name__ == "__main__":
    unittest.main()
