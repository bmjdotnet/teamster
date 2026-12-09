#!/usr/bin/env python3
"""Unit tests for token-scraper.py's "[1m]" long-context suffix handling
(wu-1m-suffix).

Claude Code's API response (transcript message.model) never echoes back a
"[1m]" long-context-beta annotation — it only lives in
~/.claude/settings.json's "model" field. These tests prove the Go scraper's
fix (cmd/token-scraper/main.go, longcontext_test.go) is ported faithfully here
for remote/client-mode installs.

Run with: python3 test_token_scraper.py
"""
from __future__ import annotations

import json
import os
import shutil
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

import importlib.util

_HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "token_scraper", os.path.join(_HERE, "token-scraper.py"))
token_scraper = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(token_scraper)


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


class _CaptureServer:
    """Stands in for hookd's /telemetry endpoint, recording every row POSTed."""

    def __init__(self):
        self.rows = []
        self.paths = []
        handler = self._make_handler()
        self.httpd = HTTPServer(("127.0.0.1", 0), handler)
        self.port = self.httpd.server_port
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def _make_handler(self):
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass  # silence

            def do_POST(self):
                length = int(self.headers.get("Content-Length", 0))
                raw = self.rfile.read(length) if length else b""
                row = json.loads(raw) if raw else {}
                outer.paths.append(self.path)
                if self.path.endswith("/telemetry"):
                    outer.rows.append(row)
                self.send_response(202)
                self.end_headers()

        return Handler

    def stop(self):
        self.httpd.shutdown()
        self.httpd.server_close()
        self.thread.join(timeout=2)


def _asst_line(uuid, msg_id, req_id, model, in_tok, out_tok):
    return {
        "type": "assistant",
        "uuid": uuid,
        "requestId": req_id,
        "sessionId": "sess-1",
        "timestamp": "2026-06-09T19:03:27.386Z",
        "message": {
            "id": msg_id,
            "model": model,
            "stop_reason": "tool_use",
            "content": [{"type": "text"}],
            "usage": {
                "input_tokens": in_tok,
                "output_tokens": out_tok,
                "cache_read_input_tokens": 0,
                "cache_creation_input_tokens": 0,
                "service_tier": "standard",
            },
        },
    }


class _ScraperCase(unittest.TestCase):
    def setUp(self):
        self.cap = _CaptureServer()
        self.tmp = tempfile.mkdtemp()
        self.home = tempfile.mkdtemp()
        self._orig_home = os.environ.get("HOME")
        os.environ["HOME"] = self.home
        self._orig_userprofile = os.environ.get("USERPROFILE")
        os.environ["USERPROFILE"] = self.home
        # Per-process caches in the module must not leak across tests.
        token_scraper._agentname_cache.clear()
        token_scraper._directive_cache.clear()

    def tearDown(self):
        self.cap.stop()
        shutil.rmtree(self.tmp, ignore_errors=True)
        shutil.rmtree(self.home, ignore_errors=True)
        if self._orig_home is None:
            os.environ.pop("HOME", None)
        else:
            os.environ["HOME"] = self._orig_home
        if self._orig_userprofile is None:
            os.environ.pop("USERPROFILE", None)
        else:
            os.environ["USERPROFILE"] = self._orig_userprofile

    def _write_settings_model(self, model: str) -> None:
        d = os.path.join(self.home, ".claude")
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, "settings.json"), "w") as f:
            json.dump({"model": model}, f)

    def _write_transcript(self, name: str, lines: list[dict]) -> str:
        path = os.path.join(self.tmp, name)
        with open(path, "w") as f:
            for line in lines:
                f.write(json.dumps(line) + "\n")
        return path

    def _scraper(self) -> token_scraper.Scraper:
        return token_scraper.Scraper(
            telemetry_url=f"http://127.0.0.1:{self.cap.port}/telemetry",
            host="testhost",
            username="claude",
            session_glob="",
            cursor_path=os.path.join(self.tmp, "cursors.json"),
            dry_run=False,
            data_dir=self.tmp,
        )


class LongContextSuffixTest(_ScraperCase):
    def test_suffix_applied_to_main_session(self):
        self._write_settings_model("claude-fable-5[1m]")
        path = self._write_transcript("sess-1.jsonl", [
            _asst_line("u1", "msg_A", "req_A", "claude-fable-5", 100, 10),
        ])
        s = self._scraper()
        s._process_file(path, path, "")
        self.assertEqual(len(self.cap.rows), 1)
        self.assertEqual(self.cap.rows[0]["model"], "claude-fable-5[1m]")

    def test_suffix_not_applied_to_subagent(self):
        self._write_settings_model("claude-fable-5[1m]")
        path = self._write_transcript("sess-1.jsonl", [
            _asst_line("u1", "msg_A", "req_A", "claude-fable-5", 100, 10),
        ])
        s = self._scraper()
        s._process_file(path, path, "@teammate")
        self.assertEqual(len(self.cap.rows), 1)
        self.assertEqual(self.cap.rows[0]["model"], "claude-fable-5")

    def test_suffix_requires_base_match(self):
        self._write_settings_model("claude-fable-5[1m]")
        path = self._write_transcript("sess-1.jsonl", [
            _asst_line("u1", "msg_A", "req_A", "claude-opus-4-8", 100, 10),
        ])
        s = self._scraper()
        s._process_file(path, path, "")
        self.assertEqual(len(self.cap.rows), 1)
        self.assertEqual(self.cap.rows[0]["model"], "claude-opus-4-8")

    def test_no_suffix_without_long_context_config(self):
        self._write_settings_model("claude-opus-4-8")
        path = self._write_transcript("sess-1.jsonl", [
            _asst_line("u1", "msg_A", "req_A", "claude-opus-4-8", 100, 10),
        ])
        s = self._scraper()
        s._process_file(path, path, "")
        self.assertEqual(len(self.cap.rows), 1)
        self.assertEqual(self.cap.rows[0]["model"], "claude-opus-4-8")


class SidecarAgentHintTest(_ScraperCase):
    """Mirrors Go TestSidecarAgentHint (cmd/token-scraper/main_test.go)."""

    def _sub(self, name, meta):
        if meta is not None:
            with open(os.path.join(self.tmp, name + ".meta.json"), "w") as f:
                f.write(meta)
        return os.path.join(self.tmp, name + ".jsonl")

    def test_cases(self):
        cases = [
            ("agent-aaa", '{"agentType":"anchor"}', "@anchor"),
            ("agent-bbb", '{"agentType":"PizzaOven","other":1}', "@PizzaOven"),
            ("agent-ccc", '{"agentType":""}', ""),
            ("agent-ddd", "{not json", ""),
            ("agent-eee", None, ""),
        ]
        s = self._scraper()
        for name, meta, want in cases:
            with self.subTest(name=name):
                self.assertEqual(s._sidecar_agent_hint(self._sub(name, meta)), want)


class SubagentAgentIDTest(_ScraperCase):
    """Mirrors Go TestProcessSubagentsSendsAgentID: hookd resolves a subagent
    row's agent_name from the roster by agent_id (e.g. "@Explore-5"), so the
    row must carry the id from agent-<id>.jsonl; the sidecar agentType is only
    the fallback hint. Main-session rows carry no agent_id."""

    def test_subagent_row_carries_agent_id(self):
        main = self._write_transcript("sess-1.jsonl", [])
        sub_dir = os.path.join(self.tmp, "sess-1", "subagents")
        os.makedirs(sub_dir)
        with open(os.path.join(sub_dir, "agent-abc123.jsonl"), "w") as f:
            f.write(json.dumps(_asst_line("u1", "msg_A", "req_A",
                                          "claude-opus-4-8", 100, 10)) + "\n")
        with open(os.path.join(sub_dir, "agent-abc123.meta.json"), "w") as f:
            f.write('{"agentType":"Explore"}')

        self._scraper()._process_subagents(main)

        self.assertEqual(len(self.cap.rows), 1)
        self.assertEqual(self.cap.rows[0]["agent_id"], "abc123")
        self.assertEqual(self.cap.rows[0]["agent_name"], "@Explore")

    def test_main_row_has_empty_agent_id(self):
        path = self._write_transcript("sess-1.jsonl", [
            _asst_line("u1", "msg_A", "req_A", "claude-opus-4-8", 100, 10),
        ])
        self._scraper()._process_file(path, path, "")
        self.assertEqual(self.cap.rows[0]["agent_id"], "")


def _set_focus_line(uuid, msg_id):
    line = _asst_line(uuid, msg_id, "req_" + uuid, "claude-opus-4-8", 100, 10)
    line["message"]["content"] = [{
        "type": "tool_use", "id": "toolu_" + uuid,
        "name": "mcp__wms__wms_setFocus",
        "input": {"entityType": "workunit", "entityID": "wu-1", "focus": "x"},
    }]
    return line


class ScrapedFocusTest(_ScraperCase):
    """hookd opens focus intervals from the identity it injects into each WMS
    call (be7830a, 29bb78c); the Go scraper ships none. A scraped
    wms_setFocus would be a duplicate keyed by a sidecar hint, so the remote
    scraper must not POST it to /focus-timeline."""

    def _poll(self, lines, sub_lines=None):
        path = self._write_transcript("sess-1.jsonl", lines)
        if sub_lines is not None:
            sub_dir = os.path.join(self.tmp, "sess-1", "subagents")
            os.makedirs(sub_dir)
            with open(os.path.join(sub_dir, "agent-abc.jsonl"), "w") as f:
                for line in sub_lines:
                    f.write(json.dumps(line) + "\n")
            with open(os.path.join(sub_dir, "agent-abc.meta.json"), "w") as f:
                f.write('{"agentType":"general-purpose"}')
        s = self._scraper()
        s.session_glob = path
        s.poll()

    def test_set_focus_not_posted(self):
        self._poll([_set_focus_line("u1", "msg_A")],
                   sub_lines=[_set_focus_line("u2", "msg_B")])
        self.assertEqual(len(self.cap.rows), 2)
        self.assertNotIn("/focus-timeline", self.cap.paths)

    def test_brief_directive_still_posted(self):
        brief = {
            "type": "user", "sessionId": "sess-1",
            "timestamp": "2026-06-09T19:00:00.000Z",
            "message": {"role": "user", "content":
                        'First: wms_setFocus(entityType="workunit", '
                        'entityID="wu-9", focus="do it")'},
        }
        self._poll([brief])
        self.assertIn("/focus-timeline", self.cap.paths)


class PublishedRates20261205(unittest.TestCase):
    """Rates from the official Anthropic pricing page, fetched 2026-12-05."""

    def test_rates_per_mtok(self):
        cases = {
            "claude-sonnet-5-5": (2, 10, 0.10, 2.5),
            "claude-haiku-5-5": (0.10, 0.50, 0.01, 0.125),
            "claude-fable-5-2": (8, 40, 0.20, 10),
            "claude-fable-5-1": (10, 50, 0.25, 12.5),
        }
        for model, rates in cases.items():
            for i, want in enumerate(rates):
                args = [0, 0, 0, 0]
                args[i] = 1_000_000
                self.assertAlmostEqual(
                    want, token_scraper.compute_cost(model, *args), msg=(model, i))

    def test_dated_fable5_not_claimed_by_fable52(self):
        # Prefix matches end at a name-segment boundary: a dated claude-fable-5
        # snapshot prices as fable-5 ($1.00 cache read), not fable-5-2 ($0.20).
        cost = lambda m: token_scraper.compute_cost(m, 0, 0, 1_000_000, 0)
        self.assertAlmostEqual(1.00, cost("claude-fable-5-20260801"))
        self.assertAlmostEqual(0.20, cost("claude-fable-5-2"))
        self.assertAlmostEqual(0.20, cost("claude-fable-5-2-20261201"))
        self.assertAlmostEqual(0.25, cost("claude-fable-5-1-20261001"))


class ResolveRatePrefixBoundary(unittest.TestCase):
    """The hub-card path (primary on remotes) applies the same name-segment
    boundary as the embedded table."""

    CARD = [
        {"id": 1, "runtime": "claude_code", "match_kind": "prefix", "model_key": "claude-fable-5",
         "variant": "base", "valid_from": "1970-01-01T00:00:00Z", "valid_to": None},
        {"id": 2, "runtime": "claude_code", "match_kind": "prefix", "model_key": "claude-fable-5-2",
         "variant": "base", "valid_from": "1970-01-01T00:00:00Z", "valid_to": None},
    ]

    def test_boundary(self):
        rid = lambda m: (token_scraper._resolve_rate(self.CARD, m) or {}).get("id")
        self.assertEqual(1, rid("claude-fable-5-20260801"))
        self.assertEqual(2, rid("claude-fable-5-2"))
        self.assertEqual(2, rid("claude-fable-5-2-20261201"))
        self.assertEqual(1, rid("claude-fable-5"))


if __name__ == "__main__":
    unittest.main()
