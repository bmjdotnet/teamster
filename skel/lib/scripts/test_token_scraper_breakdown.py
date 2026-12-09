#!/usr/bin/env python3
"""Tests for token-scraper.py's transcript context breakdown (the Python port of
internal/transcript/breakdown*.go).

  * Go/Python parity against src/internal/transcript/testdata/breakdown/parity.json
    (per-request chars/exact/missing_blobs/messages and envelope_last).
  * State persistence across oneshot runs, cut at hostile points (inside a
    streamed assistant message, inside a run of user rows).
  * The format gate, dedupe/heartbeat, and the /context POST body.

Run with: python3 -m pytest test_token_scraper_breakdown.py
"""
from __future__ import annotations

import gzip
import importlib.util
import json
import os
import sys
import shutil
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:  # python3 -I drops the script directory
    sys.path.insert(0, _HERE)
_spec = importlib.util.spec_from_file_location(
    "token_scraper", os.path.join(_HERE, "token-scraper.py"))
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

_CORPUS = os.path.normpath(os.path.join(
    _HERE, "..", "..", "..", "src", "internal", "transcript", "testdata", "breakdown"))


def _lines(path):
    opener = gzip.open if path.endswith(".gz") else open
    with opener(path, "rb") as f:
        return f.read().splitlines(keepends=True)


def reconstruct(lines):
    """One pass over complete lines -> ({id: last emitted sample}, [emissions], rec)."""
    rec = ts._BDReconstructor()
    by_id, order, off = {}, [], 0
    for ln in lines:
        s = rec.feed(ln, off)
        off += len(ln)
        if s is not None:
            by_id[s["id"]] = s
            order.append(s)
    return by_id, order, rec


def chars_dict(sample):
    return {ts._BD_CATS[i]: v for i, v in enumerate(sample["chars"]) if v}


def tokens_dict(sample):
    return {ts._BD_CATS[i]: v for i, v in enumerate(sample["tokens"]) if v}


class ParityTest(unittest.TestCase):
    """Skips loudly if the shared corpus is absent; the corpus is part of the
    repo, so an absent file means the checkout is broken, not that the port is
    fine."""

    def setUp(self):
        self.pj = os.path.join(_CORPUS, "parity.json")
        if not os.path.exists(self.pj):
            self.skipTest("PARITY CORPUS ABSENT (%s): Go/Python parity NOT verified" % self.pj)
        with open(self.pj) as f:
            self.parity = json.load(f)

    def test_corpus_not_empty(self):
        self.assertGreaterEqual(len(self.parity), 3)

    def test_per_request_and_envelope(self):
        for name, pf in self.parity.items():
            with self.subTest(fixture=name):
                by_id, order, _ = reconstruct(_lines(os.path.join(_CORPUS, name)))
                want_ids = {r["id"] for r in pf["requests"]}
                self.assertEqual(set(by_id), want_ids)
                for w in pf["requests"]:
                    g = by_id[w["id"]]
                    self.assertEqual(chars_dict(g), w["chars"], w["id"])
                    self.assertEqual(tokens_dict(g), w.get("tokens", {}), w["id"])
                    self.assertEqual(g["exact"], w["exact"], w["id"])
                    self.assertEqual(g["missing"], w["missing_blobs"], w["id"])
                    self.assertEqual(g["messages"], w["messages"], w["id"])
                cal = ts._BDCalibrator()
                for s in order:
                    cal.observe(s)
                env = ts._bd_breakdown(order[-1], cal, 200000, 0)
                self.assertEqual(env, pf["envelope_last"])
                # byte-for-byte through JSON, key order aside
                self.assertEqual(json.loads(json.dumps(env)), pf["envelope_last"])

    def test_every_fixture_trusted(self):
        for name in self.parity:
            by_id, _, rec = reconstruct(_lines(os.path.join(_CORPUS, name)))
            self.assertTrue(all(s["trusted"] for s in by_id.values()), name)
            self.assertTrue(rec.status["ok"], name)


class EnvelopeUnitTest(unittest.TestCase):
    def test_largest_remainder_sums_and_ties(self):
        out = ts._bd_largest_remainder([1.0, 1.0, 1.0], 100)
        self.assertEqual(sum(out), 100)
        self.assertEqual(out, [34, 33, 33])  # tie -> lower index
        self.assertEqual(ts._bd_largest_remainder([0, 0], 10), [0, 0])
        self.assertEqual(ts._bd_largest_remainder([5.0, 0.0, 5.0], 7), [4, 0, 3])

    def test_round2_half_away_from_zero(self):
        self.assertEqual(ts._bd_round2(2.675), 2.68)  # 267.49999.. * -> exact Go result
        self.assertEqual(ts._bd_round2(0.005), 0.01)
        self.assertEqual(ts._bd_round2(2.5), 2.5)

    def test_free_never_negative_and_mod_basis(self):
        s = {"trusted": True, "exact": 300000, "chars": [100000] + [0] * 12,
             "ts": "2026-01-01T00:00:00Z", "version": "2.1.330"}
        cal = ts._BDCalibrator()
        env = ts._bd_breakdown(s, cal, 200000, 0)
        self.assertEqual(env["categories"][-1], {"name": "free", "tokens": 0, "kind": "free"})
        env = ts._bd_breakdown(s, cal, 1000000, 250000)
        self.assertEqual(env["total_basis"], "mod")
        self.assertEqual(env["total_tokens"], 250000)
        used = sum(c["tokens"] for c in env["categories"] if c["kind"] == "used")
        self.assertEqual(used, 250000)

    def test_refuses_untrusted_and_diverged(self):
        s = {"trusted": False, "exact": 1000, "chars": [2700] + [0] * 12,
             "ts": "x", "version": "2.1.330"}
        self.assertIsNone(ts._bd_breakdown(s, ts._BDCalibrator(), 200000))
        cal = ts._BDCalibrator()
        cal.st["errs"] = [40.0] * 6
        self.assertTrue(cal.diverged())
        s["trusted"] = True
        self.assertIsNone(ts._bd_breakdown(s, cal, 200000))

    def test_window(self):
        # Mirrors TestContextWindowForModel (cmd/health-collector/
        # teammate_context_test.go): known classes are 1M. Unknown or empty
        # models take defaultContextWindow (main.go), also 1M.
        for model in ("claude-sonnet-5", "sonnet", "claude-opus-4-6",
                      "claude-haiku-4-5", "fable", "claude-sonnet-5-5",
                      "gpt-5.5", ""):
            self.assertEqual(ts._bd_window(model, 90000, False), 1000000, model)
        self.assertEqual(ts._bd_window("claude-fable-5[1m]", 90000, False), 1000000)
        self.assertEqual(ts._bd_window("claude-fable-5", 90000, True), 1000000)
        self.assertEqual(ts._bd_window("claude-fable-5", 250000, False), 1000000)
        self.assertEqual(ts._BD_MODEL_CLASS_WINDOWS,
                         {"opus": 1000000, "sonnet": 1000000, "haiku": 1000000, "fable": 1000000})
        self.assertEqual(ts._BD_DEFAULT_WINDOW, 1000000)

    def test_window_cases_read_from_go_test(self):
        """Parity: every case of the Go TestContextWindowForModel table, read
        from its source, resolves here to the same window (known class) or the
        default window (the Go side's ok=false path)."""
        import re
        go = os.path.normpath(os.path.join(
            _HERE, "..", "..", "..", "src", "cmd", "health-collector",
            "teammate_context_test.go"))
        if not os.path.exists(go):
            self.skipTest("GO TEST SOURCE ABSENT (%s): window parity NOT verified" % go)
        with open(go) as f:
            src = f.read()
        body = src[src.index("func TestContextWindowForModel"):]
        body = body[:body.index("\n}\n")]
        rows = re.findall(r'\{"([^"]*)",\s*([\d_]+),\s*(true|false)\}', body)
        self.assertGreaterEqual(len(rows), 5)
        for model, win, ok in rows:
            want = int(win.replace("_", "")) if ok == "true" else ts._BD_DEFAULT_WINDOW
            self.assertEqual(ts._bd_window(model, 1000, False), want, model)

    def test_timestamp_canonical(self):
        self.assertEqual(ts._bd_parse_ts("2026-11-10T13:37:25.151Z"), "2026-11-10T13:37:25.151Z")
        self.assertEqual(ts._bd_parse_ts("2026-11-10T13:37:25.100000000Z"), "2026-11-10T13:37:25.1Z")
        self.assertEqual(ts._bd_parse_ts("2026-11-10T13:37:25Z"), "2026-11-10T13:37:25Z")
        self.assertEqual(ts._bd_parse_ts("2026-11-10T15:37:25+02:00"), "2026-11-10T13:37:25Z")
        self.assertIsNone(ts._bd_parse_ts("yesterday"))

    def test_version_gate(self):
        ok = ts._bd_version_supported
        self.assertTrue(ok("2.1.300"))
        self.assertTrue(ok("2.1.999"))
        self.assertFalse(ok("2.1.299"))
        self.assertFalse(ok("2.2.300"))
        self.assertFalse(ok("3.1.300"))
        self.assertFalse(ok(None))
        self.assertFalse(ok("2.1"))


class SyntheticTranscript:
    """Builds a self-consistent transcript (rows as Claude Code writes them)."""

    def __init__(self, version="2.1.330", session="sess-1", model="claude-sonnet-5-5"):
        self.version, self.session, self.model = version, session, model
        self.rows = []
        self.chain = []     # message hashes of the previous request
        self.n = 0
        self.rows.append({"type": "api-request-shape", "shapeHash": "sh1", "shape": {
            "system": [{"type": "text", "text": "S" * 300}],
            "tools": [{"name": "Read", "description": "r" * 100},
                      {"name": "mcp__x__y", "description": "m" * 50}]}})

    def user(self, text):
        msg = {"role": "user", "content": text}
        self.rows.append({"type": "user", "sessionId": self.session, "message": msg})
        return ts._bd_hash(msg)

    def request(self, tail, keep, usage_total=3000, stamp=None):
        self.n += 1
        rid = "req-%d" % self.n
        row = {"type": "api-request", "id": rid, "version": self.version,
               "shapeHash": "sh1", "tail": tail, "keep": keep,
               "timestamp": stamp or "2026-11-22T10:00:%02d.5Z" % (self.n % 60),
               "params": {"model": self.model}, "querySource": "repl_main_thread"}
        if self.n > 1 and keep:
            row["base"] = "req-%d" % (self.n - 1)
        self.rows.append(row)
        self.chain = self.chain[:keep] + tail
        self.rows.append(self.assistant("m%d" % self.n, "answer %d" % self.n, usage_total))
        return rid

    def assistant(self, mid, text, usage_total):
        content = [{"type": "text", "text": text}]
        self.assistant_hash = ts._bd_hash({"role": "assistant", "content": content})
        return {"type": "assistant", "sessionId": self.session, "message": {
            "id": mid, "role": "assistant", "content": content, "model": self.model,
            "usage": {"input_tokens": 10, "cache_read_input_tokens": usage_total - 10,
                      "output_tokens": 5}}}

    def turn(self, text, usage_total=3000):
        """One user message + one request; the previous assistant reply is in the chain."""
        h = self.user(text)
        keep = len(self.chain)
        tail = ([self.assistant_hash] if self.n else []) + [h]
        self.request(tail, keep, usage_total)

    def write(self, path):
        with open(path, "w") as f:
            for r in self.rows:
                f.write(json.dumps(r) + "\n")


class _Capture:
    def __init__(self, status=200, ack=b'{"status":"ok"}'):
        self.posts, self.status, self.ack = [], status, ack
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                n = int(self.headers.get("Content-Length", 0))
                body = json.loads(self.rfile.read(n) or b"{}")
                outer.posts.append((self.path, body))
                self.send_response(outer.status if self.path == "/context" else 202)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(outer.ack)

        self.httpd = HTTPServer(("127.0.0.1", 0), H)
        self.port = self.httpd.server_port
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()

    @property
    def contexts(self):
        return [b for p, b in self.posts if p == "/context"]


class ImageTokenTest(unittest.TestCase):
    """Images and documents are TOKENS from dimensions, never characters."""

    @staticmethod
    def _png(w, h):
        import base64
        import struct
        hdr = b"\x89PNG\r\n\x1a\n" + struct.pack(">I", 13) + b"IHDR" + struct.pack(">II", w, h) + b"\x08\x06\x00\x00\x00"
        return base64.b64encode(hdr + b"\x00" * 64).decode()

    def _img(self, w, h):
        return {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": self._png(w, h)}}

    def test_docs_table(self):
        std, high = ts._BD_TIER_STD, ts._BD_TIER_HIGH
        self.assertEqual(ts._bd_image_tokens(200, 200, std), 64)
        self.assertEqual(ts._bd_image_tokens(1920, 1080, std), 1560)
        self.assertEqual(ts._bd_image_tokens(1920, 1080, high), 2691)
        self.assertEqual(ts._bd_image_tokens(3840, 2160, std), 1560)
        self.assertEqual(ts._bd_image_tokens(3840, 2160, high), 4784)

    def test_top_level_and_tool_result_images_are_tokens(self):
        out = [0] * ts._BD_NSLOT
        ts._bd_block_chars("user", self._img(1920, 1080), out)
        self.assertEqual((out[ts._S_IMG_STD], out[ts._S_IMG_HIGH]), (1560, 2691))
        self.assertEqual(sum(out[:ts._BD_NCAT]), 0)
        out = [0] * ts._BD_NSLOT
        tr = {"type": "tool_result", "tool_use_id": "t", "content": [
            {"type": "text", "text": "hello"}, self._img(200, 200)]}
        ts._bd_block_chars("user", tr, out)
        self.assertEqual(out[ts._S_IMG_STD], 64)
        kept = ts._bd_len([{"type": "text", "text": "hello"}])
        self.assertEqual(out[ts._C_RESULTS], kept)
        # non-list content keeps its length
        out = [0] * ts._BD_NSLOT
        ts._bd_block_chars("user", {"type": "tool_result", "content": "abc"}, out)
        self.assertEqual(out[ts._C_RESULTS], 3)

    def test_undecodable_and_url_sources_use_tier_maximum(self):
        for blk in ({"type": "image", "source": {"type": "base64", "data": "!!notbase64!!"}},
                    {"type": "image", "source": {"type": "url", "url": "http://x/y.png"}}):
            out = [0] * ts._BD_NSLOT
            ts._bd_block_chars("user", blk, out)
            self.assertEqual((out[ts._S_IMG_STD], out[ts._S_IMG_HIGH]), (1568, 4784))

    def test_base64_pdf_document_pages(self):
        import base64
        pdf = b"%PDF-1.4 /Type /Pages /Type /Page\n /Type/Page\n"
        blk = {"type": "document", "source": {"type": "base64", "data": base64.b64encode(pdf).decode()}}
        out = [0] * ts._BD_NSLOT
        ts._bd_block_chars("user", blk, out)
        self.assertEqual(out[ts._S_DOC], 2 * (1568 + 2250))
        out = [0] * ts._BD_NSLOT
        ts._bd_block_chars("user", {"type": "document", "source": {"type": "url", "url": "u"}}, out)
        self.assertEqual(out[ts._S_DOC], 0)
        self.assertGreater(out[ts._C_OTHER], 0)

    def test_high_res_model(self):
        hr = ts._bd_high_res_model
        self.assertTrue(hr("claude-opus-4-7"))
        self.assertTrue(hr("claude-opus-5-5"))
        self.assertTrue(hr("claude-fable-5-1"))
        self.assertFalse(hr(None))
        self.assertFalse(hr("some-other-model"))
        # Bedrock / Vertex ids (mirrors the Go high-res model test cases)
        for model, want in (
                ("anthropic.claude-opus-4-1-20250805-v1:0", False),
                ("us.anthropic.claude-3-5-sonnet-20241022-v2:0", False),
                ("global.anthropic.claude-opus-4-8-v1:0", True),
                ("anthropic.claude-opus-5-5", True),
                ("claude-opus-4-5@20251101", False),
                ("claude-opus-4-7@20260401", True),
                ("claude-sonnet-5@20260601", True),
                ("", False), ("something-else", False), ("claude-", False),
                ("claude-opus", False), ("anthropic.claude-latest", False)):
            self.assertEqual(hr(model), want, model)
        self.assertFalse(hr("claude-opus-4-6"))
        self.assertFalse(hr("claude-sonnet-4-5"))
        self.assertFalse(hr("claude-haiku-4-5-20251001"))

    def test_calibrator_fits_chars_share_only(self):
        cal = ts._BDCalibrator()
        chars = [0] * 13
        chars[ts._C_USER] = 2750
        direct = [0] * 13
        direct[ts._C_IMAGES] = 4000
        for i in range(6):
            cal.observe({"trusted": True, "id": "r%d" % i, "exact": 1000 + 4000,
                         "chars": chars, "tokens": direct})
        # chars/2.75 = 1000 tokens, images = 4000: scale ~1, errors ~0
        self.assertAlmostEqual(cal.scale(), 1.0, places=6)
        self.assertLess(cal.accuracy_pct(), 1e-6)
        s = {"trusted": True, "exact": 5000, "chars": chars, "tokens": direct,
             "ts": "2026-01-01T00:00:00Z", "version": "2.1.330"}
        env = ts._bd_breakdown(s, cal, 200000)
        cats = {c["name"]: c["tokens"] for c in env["categories"]}
        self.assertEqual(cats["images"], 4000)
        self.assertEqual(cats["user_input"], 1000)
        # chars_per_token stays chars-only
        self.assertEqual(env["chars_per_token"], 2.75)
        # exact - direct <= 0: sample counted, fit skipped
        cal2 = ts._BDCalibrator()
        cal2.observe({"trusted": True, "id": "a", "exact": 3000, "chars": chars, "tokens": direct})
        self.assertEqual(cal2.st["n"], 1)
        self.assertEqual(cal2.scale(), 1.0)


class GoParityEdgeTest(unittest.TestCase):
    def test_b64_stream_rules(self):
        # Go TestB64StreamRules (breakdown_test.go)
        import base64
        enc = lambda b: base64.b64encode(b).decode()
        for data, want in {
                enc(b"hello world!"): b"hello world!",
                "aGVsbG8=xyz": b"hello",       # '=' ends the stream
                "aGVsbA==": b"hell",
                "aGVs\nbG8*zzzz": b"hel",      # '*' stops; partial quantum dropped
                "aG Vs\r\nbG8=": b"hello",
                "": b"", "****": b"",
                "aGVsbG=x": b"hell", "aGV!sbG8=": b"",
        }.items():
            self.assertEqual(ts._bd_decode_prefix(data, 1 << 20), want, data)
        self.assertEqual(len(ts._bd_decode_prefix(enc(b"x" * 100), 10)), 10)
        chunks = [len(c) for c in ts._bd_b64_stream(enc(b"y" * 25), 1 << 20, 10)]
        self.assertEqual(chunks, [10, 10, 5])

    def _reference(self):
        path = os.path.join(_CORPUS, "gen_parity.py")
        if not os.path.exists(path):
            self.skipTest("REFERENCE gen_parity.py ABSENT: not verified against it")
        spec = importlib.util.spec_from_file_location("gen_parity_ref", path)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        return mod

    def test_b64_matches_reference_fuzz(self):
        import random
        ref = self._reference()
        rnd = random.Random(7)
        alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
        for _ in range(3000):
            n = rnd.randint(0, 40)
            s = "".join(rnd.choice(alphabet + "==  \n\r*!\u00e9") if rnd.random() < 0.3
                        else rnd.choice(alphabet) for _ in range(n))
            budget = rnd.randint(1, 40)
            chunk = rnd.randint(1, 12)
            self.assertEqual(ts._bd_decode_prefix(s, budget), ref.decode_prefix(s, budget), (s, budget))
            self.assertEqual(list(ts._bd_b64_stream(s, budget, chunk)),
                             list(ref.b64_stream(s, budget, chunk)), (s, budget, chunk))

    def test_pdf_pages(self):
        # Go TestPDFPages
        import base64
        enc = lambda s: base64.b64encode(s.encode()).decode()
        objs = "1 0 obj << /Type /Page /Parent 2 0 R >> endobj\n" * 3
        for name, (pdf, want) in {
                "objects": ("%PDF-1.4\n" + objs, 3),
                "objstm with count": ("%PDF-1.7\n2 0 obj << /Type /Pages /Kids [3 0 R] /Count 42 >> endobj\n4 0 obj << /Type /ObjStm /N 42 >> stream\nxx\nendstream", 42),
                "count beats objs": (objs + "<< /Type /Pages /Count 7 >>", 7),
                "absurd count": (objs + "/Count 999999", 3),
                "nothing": ("%PDF-1.7 compressed", 1),
                "pages not page": ("<< /Type /Pages >>", 1)}.items():
            self.assertEqual(ts._bd_pdf_pages(enc(pdf)), want, name)
        pad = " " * (ts._BD_PDF_CHUNK - 10)
        self.assertEqual(ts._bd_pdf_pages(enc(pad + "/Type /Page /X" + " " * 100)), 1)
        pad2 = " " * (ts._BD_PDF_CHUNK - 30)
        self.assertEqual(ts._bd_pdf_pages(enc(
            pad2 + "/Type /Page /X /Type /Page /Y" + " " * 100 + "/Type /Page /Z ")), 3)

    def test_image_dims_rejects_zero_and_huge(self):
        import struct
        def png(w, h):
            return (b"\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR" + struct.pack(">II", w, h)
                    + b"\x08\x02\x00\x00\x00")
        self.assertIsNone(ts._bd_image_dims(png(0, 10)))
        self.assertIsNone(ts._bd_image_dims(png(10, 0)))
        self.assertIsNone(ts._bd_image_dims(png(2 ** 31 + 5, 10)))
        self.assertIsNone(ts._bd_image_dims(png(2 ** 20 + 1, 10)))
        self.assertEqual(ts._bd_image_dims(png(2 ** 20, 10)), (2 ** 20, 10))
        self.assertIsNone(ts._bd_image_dims(b"GIF89a\x00\x00\xf0\x00\x00"))

    def test_js_number(self):
        # Go TestJSNumber
        for x, want in ((1e-7, "1e-7"), (0.00001, "0.00001"), (0.0001, "0.0001"),
                        (1e16, "10000000000000000"), (1e21, "1e+21"), (1.5e300, "1.5e+300"),
                        (123.456, "123.456"), (100, "100"), (1.0, "1"), (-2.5, "-2.5"),
                        (-0.0, "0"), (5e-324, "5e-324"), (0.000001234, "0.000001234"),
                        (10 ** 22, "1e+22")):
            self.assertEqual(ts._bd_js_num(x), want, x)

    def test_js_format_hash_resolves(self):
        """A message holding 1e-7 / 0.00001 resolves an omitted blob whose hash
        Claude Code computed with JS number formatting (Go TestJSFormatHashResolves)."""
        import hashlib as hl
        def jshash(s):
            return hl.sha256(s.encode()).hexdigest()
        user = {"type": "user", "sessionId": "S", "message": {"role": "user", "content": [
            {"type": "tool_result", "tool_use_id": "t1", "content": "x"},
            {"type": "text", "text": "v", "n": 0.00001}]}}
        js_user = ('{"content":[{"content":"x","tool_use_id":"t1","type":"tool_result"},'
                   '{"n":0.00001,"text":"v","type":"text"}],"role":"user"}')
        asst = {"type": "assistant", "sessionId": "S", "message": {
            "id": "m1", "role": "assistant", "content": [
                {"type": "tool_use", "id": "t1", "name": "Read", "input": {"x": 1e-7}}]}}
        js_asst = ('{"content":[{"id":"t1","input":{"x":1e-7},"name":"Read","type":"tool_use"}],'
                   '"role":"assistant"}')
        rows = [
            {"type": "api-request-shape", "shapeHash": "s1", "shape": {"system": [], "tools": []}},
            asst, user,
            {"type": "api-request", "id": "q1", "version": "2.1.330", "shapeHash": "s1",
             "tail": [jshash(js_asst), jshash(js_user)], "keep": 0,
             "timestamp": "2026-11-22T10:00:00Z", "params": {"model": "claude-sonnet-5-5"}},
            {"type": "assistant", "sessionId": "S", "message": {
                "id": "m2", "role": "assistant", "content": [{"type": "text", "text": "ok"}],
                "usage": {"input_tokens": 100}}},
        ]
        rec = ts._BDReconstructor()
        got = None
        for r in rows:
            s = rec.feed((json.dumps(r) + "\n").encode(), 0)
            got = s or got
        self.assertIsNotNone(got)
        self.assertEqual((got["missing"], got["messages"]), (0, 2))

    def test_lone_surrogate_hashes_as_replacement_char(self):
        self.assertEqual(ts._bd_hash({"a": "x\ud800y"}), ts._bd_hash({"a": "x\ufffdy"}))
        # a valid pair is untouched
        self.assertNotEqual(ts._bd_hash({"a": "\U0001f600"}), ts._bd_hash({"a": "\ufffd"}))

    def test_ascii_digits_only(self):
        arabic = "\u0662"  # an Arabic-Indic digit: \d matches it, Go's leadingInt does not
        self.assertFalse(ts._bd_version_supported("2.1." + arabic * 3))
        self.assertTrue(ts._bd_high_res_model("claude-opus-" + arabic) is False)
        self.assertIsNone(ts._bd_parse_ts("202" + arabic + "-11-10T13:37:25Z"))


class StateVersionTest(unittest.TestCase):
    def test_old_state_version_rebuilds(self):
        self.assertGreaterEqual(ts._BD_STATE_VERSION, 2)
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        path = os.path.join(tmp, "t.jsonl")
        t = SyntheticTranscript()
        t.turn("hello")
        t.write(path)
        sd = os.path.join(tmp, "state")
        fs = ts._BDFileState()
        rec = fs.rec
        with open(path, "rb") as f:
            off = 0
            for ln in f:
                rec.feed(ln, off)
                off += len(ln)
        fs.fed_off = off
        fs.head_len = min(off, 1024)
        fs.head = ts._bd_head_fingerprint(path, fs.head_len)
        ts._bd_save_state(sd, path, fs)
        self.assertIsNotNone(ts._bd_load_state(sd, path, path))
        sp = ts._bd_state_path(sd, path)
        with open(sp) as f:
            d = json.load(f)
        d["v"] = 1  # a state written before image tokens existed
        with open(sp, "w") as f:
            json.dump(d, f)
        self.assertIsNone(ts._bd_load_state(sd, path, path))


class PersistenceTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tmp, True)

    def _incremental(self, full_path, cuts):
        """Feed the transcript in several runs, saving/loading state between
        them, truncating the visible file at each cut. Returns {id: sample}."""
        with open(full_path, "rb") as f:
            data = f.read()
        state_dir = os.path.join(self.tmp, "state")
        live = os.path.join(self.tmp, "live.jsonl")
        by_id = {}
        for cut in list(cuts) + [len(data)]:
            with open(live, "wb") as f:
                f.write(data[:cut])
            fs = ts._bd_load_state(state_dir, live, live)
            if fs is None:
                fs = ts._BDFileState()
            self.assertLessEqual(fs.fed_off, cut)
            self._feed(fs, live)
            fs.head_len = min(fs.fed_off, 1024)
            fs.head = ts._bd_head_fingerprint(live, fs.head_len)
            ts._bd_save_state(state_dir, live, fs)
            if fs.rec.latest:
                by_id[fs.rec.latest["id"]] = fs.rec.latest
        return by_id, fs

    def _feed(self, fs, path):
        # Same loop as Scraper._bd_feed, collecting every emission.
        self.emitted = getattr(self, "emitted", {})
        rec = fs.rec
        with open(path, "rb") as f:
            f.seek(fs.fed_off)
            pos = fs.fed_off
            while True:
                raw = f.readline()
                if not raw or not raw.endswith(b"\n"):
                    break
                s = rec.feed(raw, pos)
                if s is not None:
                    fs.cal.observe(s)
                    self.emitted[s["id"]] = s
                pos += len(raw)
            fs.fed_off = pos

    def _cut_points(self, lines):
        """Offsets just after rows that leave a merge/run open, plus a spread."""
        cuts, off, prev_id, prev_user = [], 0, None, False
        for i, ln in enumerate(lines):
            off += len(ln)
            try:
                r = json.loads(ln)
            except ValueError:
                continue
            t = r.get("type")
            mid = (r.get("message") or {}).get("id") if t == "assistant" else None
            if t == "assistant" and mid is not None and mid == prev_id:
                cuts.append(off)           # after the 2nd+ row of a streamed message
            elif t == "assistant" and mid is not None:
                cuts.append(off)           # after the 1st row (merge still open)
            elif t == "user" and prev_user:
                cuts.append(off)           # inside a run of user rows
            prev_id = mid if t == "assistant" else None
            prev_user = t == "user"
        cuts = [c for c in cuts if c > 1100]
        step = max(1, len(cuts) // 25)
        return cuts[::step][:25]

    def test_state_roundtrip_matches_single_pass(self):
        files = [f for f in ("compacted.jsonl.gz", "subagent.jsonl.gz", "lead.jsonl.gz")
                 if os.path.exists(os.path.join(_CORPUS, f))]
        if not files:
            self.skipTest("PARITY CORPUS ABSENT: persistence round-trip not verified")
        for name in files:
            with self.subTest(fixture=name):
                lines = _lines(os.path.join(_CORPUS, name))
                full = os.path.join(self.tmp, name.replace(".gz", ""))
                with open(full, "wb") as f:
                    f.writelines(lines)
                want, _, _ = reconstruct(lines)
                cuts = self._cut_points(lines)
                self.assertGreater(len(cuts), 0)
                self.emitted = {}
                _, fs = self._incremental(full, cuts)
                self.assertEqual(set(self.emitted), set(want))
                for rid, w in want.items():
                    g = self.emitted[rid]
                    self.assertEqual(g["chars"], w["chars"], rid)
                    self.assertEqual(g["exact"], w["exact"], rid)
                    self.assertEqual(g["missing"], w["missing"], rid)
                    self.assertEqual(g["trusted"], w["trusted"], rid)

    def test_corrupt_version_and_rewritten_state_rebuild(self):
        t = SyntheticTranscript()
        t.turn("hello")
        t.turn("more")
        path = os.path.join(self.tmp, "t.jsonl")
        t.write(path)
        sd = os.path.join(self.tmp, "state")
        fs = ts._BDFileState()
        self.emitted = {}
        self._feed(fs, path)
        fs.head_len = min(fs.fed_off, 1024)
        fs.head = ts._bd_head_fingerprint(path, fs.head_len)
        ts._bd_save_state(sd, path, fs)
        self.assertIsNotNone(ts._bd_load_state(sd, path, path))
        sp = ts._bd_state_path(sd, path)
        with open(sp) as f:
            d = json.load(f)
        # version mismatch
        d2 = dict(d, v=999)
        with open(sp, "w") as f:
            json.dump(d2, f)
        self.assertIsNone(ts._bd_load_state(sd, path, path))
        # corrupt JSON
        with open(sp, "w") as f:
            f.write("{not json")
        self.assertIsNone(ts._bd_load_state(sd, path, path))
        # restore, then rewrite the transcript under the same name
        with open(sp, "w") as f:
            json.dump(d, f)
        self.assertIsNotNone(ts._bd_load_state(sd, path, path))
        t2 = SyntheticTranscript(session="other")
        t2.turn("completely different opening")
        t2.write(path)
        self.assertIsNone(ts._bd_load_state(sd, path, path))
        # truncated below the saved offset
        with open(sp, "w") as f:
            json.dump(d, f)
        with open(path, "w") as f:
            f.write("")
        self.assertIsNone(ts._bd_load_state(sd, path, path))

    def test_eviction_by_transcript_mtime_and_gone(self):
        sd = os.path.join(self.tmp, "state")
        os.makedirs(sd)
        live, old, gone = (os.path.join(self.tmp, n) for n in ("live", "old", "gone"))
        for p in (live, old):
            open(p, "w").close()
        now = time.time()
        index = {}
        for k, age in ((live, 10), (old, ts._BD_STATE_TTL + 60), (gone, 10)):
            with open(ts._bd_state_path(sd, k), "w") as f:
                f.write("{}")
            index[k] = {"sz": 0, "mt": int((now - age) * 1e9), "pa": 0, "q": True}
        orphan = os.path.join(sd, "orphan.json")
        with open(orphan, "w") as f:
            f.write("{}")
        past = now - ts._BD_STATE_TTL - 60
        os.utime(orphan, (past, past))
        self.assertTrue(ts._bd_evict_stale(sd, index, now))
        self.assertEqual(set(index), {live})
        self.assertTrue(os.path.exists(ts._bd_state_path(sd, live)))
        self.assertFalse(os.path.exists(ts._bd_state_path(sd, old)))
        self.assertFalse(os.path.exists(ts._bd_state_path(sd, gone)))
        self.assertFalse(os.path.exists(orphan))

    def test_prune_caps_message_table_and_keeps_live_chain(self):
        rec = ts._BDReconstructor()
        n = ts._BD_MAX_MESSAGES + 500
        for i in range(n):
            rec.msg_index["%064x" % i] = i
            rec.msg_chars.append([i] + [0] * (ts._BD_NSLOT - 1))
        rec.prev_chain = [3, 7, n - 1]
        rec.prev_msg = [1] * ts._BD_NSLOT
        st = rec.to_state()
        self.assertLessEqual(len(st["keys"]), ts._BD_KEEP_RECENT + 3)
        back = ts._BDReconstructor.from_state(
            dict(st, prev=dict(st["prev"])))
        got = [back.msg_chars[ix][0] for ix in back.prev_chain]
        self.assertEqual(got, [3, 7, n - 1])


class PostTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.cap = _Capture()
        self.addCleanup(self.cap.close)
        self.proj = os.path.join(self.tmp, "projects", "p")
        os.makedirs(self.proj)
        self.data = os.path.join(self.tmp, "var")
        os.makedirs(self.data)
        prev = os.environ.get("TEAMSTER_BASEDIR")
        os.environ["TEAMSTER_BASEDIR"] = self.tmp
        self.addCleanup(os.environ.__setitem__, "TEAMSTER_BASEDIR", prev) if prev \
            else self.addCleanup(os.environ.pop, "TEAMSTER_BASEDIR", None)

    def scraper(self, **kw):
        s = ts.Scraper(
            telemetry_url="http://127.0.0.1:%d/telemetry" % self.cap.port,
            host="mac1", username="u",
            session_glob=os.path.join(self.tmp, "projects", "*", "*.jsonl"),
            cursor_path=os.path.join(self.data, "cursors.json"),
            dry_run=False, data_dir=self.data)
        for k, v in kw.items():
            setattr(s, k, v)
        return s

    def subagent_transcript(self, **kw):
        # subagent files are found by walking from their main session file
        main = os.path.join(self.proj, "sess-1.jsonl")
        if not os.path.exists(main):
            open(main, "w").close()
        sub = os.path.join(self.proj, "sess-1", "subagents")
        os.makedirs(sub, exist_ok=True)
        path = os.path.join(sub, "agent-abc123.jsonl")
        t = SyntheticTranscript(**kw)
        for _ in range(4):
            t.turn("question " * 20)
        t.write(path)
        with open(os.path.join(sub, "agent-abc123.meta.json"), "w") as f:
            json.dump({"agentType": "Explore"}, f)
        return path, t

    def main_transcript(self, **kw):
        path = os.path.join(self.proj, "sess-1.jsonl")
        t = SyntheticTranscript(**kw)
        for _ in range(3):
            t.turn("lead question " * 20)
        t.write(path)
        return path

    def age_post(self, path, secs):
        """Pretend the last /context post was `secs` ago (state + index)."""
        sd = os.path.join(self.data, "scraper-breakdown")
        sp = ts._bd_state_path(sd, path)
        with open(sp) as f:
            d = json.load(f)
        d["posted_at"] = time.time() - secs
        with open(sp, "w") as f:
            json.dump(d, f)
        ip = ts._bd_index_path(sd)
        with open(ip) as f:
            idx = json.load(f)
        idx[path]["pa"] = d["posted_at"]
        with open(ip, "w") as f:
            json.dump(idx, f)

    def poll(self, s):
        s.poll()

    def test_subagent_post_body(self):
        self.subagent_transcript()
        self.main_transcript()
        s = self.scraper()
        s.poll()
        posts = self.cap.contexts
        self.assertEqual(len(posts), 2)  # lead (agent_name "") and subagent
        posts = [p for p in posts if p["agent_id"]]
        b = posts[0]
        self.assertEqual(b["source"], "transcript")
        self.assertEqual(b["agent_id"], "abc123")
        self.assertEqual(b["agent_name"], "@Explore")
        self.assertEqual(b["session_id"], "sess-1")
        self.assertEqual(b["host"], "mac1")
        self.assertEqual(b["context_window_size"], 1000000)
        self.assertEqual(b["total_input_tokens"], 3000)
        self.assertAlmostEqual(b["used_percentage"], 0.3)
        self.assertEqual(b["model"], "claude-sonnet-5-5")
        env = b["context_breakdown"]
        self.assertEqual(env["source"], "transcript")
        self.assertEqual(env["method"], "transcript-v1")
        self.assertEqual(env["total_tokens"], 3000)
        used = sum(c["tokens"] for c in env["categories"] if c["kind"] == "used")
        self.assertEqual(used, 3000)
        self.assertEqual(env["categories"][-1]["name"], "free")
        self.assertLess(len(json.dumps(env)), 1536)
        # telemetry rows still flow (the pass never replaces /telemetry)
        self.assertTrue(any(p == "/telemetry" for p, _ in self.cap.posts))

    def test_lead_posted_by_default_and_opt_out(self):
        self.main_transcript()
        s = self.scraper(_bd_post_lead=False)
        s.poll()
        self.assertEqual(self.cap.contexts, [])
        os.environ.pop("TEAMSTER_CONTEXT_BREAKDOWN_LEAD", None)
        s2 = self.scraper()
        self.assertTrue(s2._bd_post_lead)
        s2.poll()
        posts = self.cap.contexts
        self.assertEqual(len(posts), 1)
        self.assertEqual(posts[0]["agent_name"], "")
        self.assertEqual(posts[0]["agent_id"], "")
        os.environ["TEAMSTER_CONTEXT_BREAKDOWN_LEAD"] = "off"
        try:
            self.assertFalse(self.scraper()._bd_post_lead)
        finally:
            os.environ.pop("TEAMSTER_CONTEXT_BREAKDOWN_LEAD", None)

    def test_dedupe_heartbeat_and_new_request(self):
        path, t = self.subagent_transcript()
        s = self.scraper()
        s.poll()
        self.assertEqual(len(self.cap.contexts), 1)
        # nothing changed and the heartbeat interval has not elapsed
        s.poll()
        self.assertEqual(len(self.cap.contexts), 1)
        # heartbeat: pretend the last post is older than the interval
        self.age_post(path, ts._BD_HEARTBEAT_SECS + 5)
        s.poll()
        self.assertEqual(len(self.cap.contexts), 2)
        # a new request posts at once
        t.turn("one more question", usage_total=3500)
        t.write(path)
        s.poll()
        self.assertEqual(len(self.cap.contexts), 3)
        self.assertEqual(self.cap.contexts[-1]["total_input_tokens"], 3500)

    def test_inactive_file_no_heartbeat(self):
        path, _ = self.subagent_transcript()
        s = self.scraper()
        s.poll()
        self.age_post(path, 3600)
        old = time.time() - 3600
        os.utime(path, (old, old))
        s.poll()
        self.assertEqual(len(self.cap.contexts), 1)

    def test_gate_unsupported_version_posts_nothing(self):
        self.subagent_transcript(version="2.0.9")
        s = self.scraper()
        s.poll()
        self.assertEqual(self.cap.contexts, [])

    def test_diverged_calibrator_posts_nothing(self):
        path, _ = self.subagent_transcript()
        fs = ts._BDFileState()
        fs.cal.st["errs"] = [50.0] * 6
        s = self.scraper()
        s._bd_feed(fs, path, os.path.getsize(path), time.monotonic() + 30)
        fs.cal.st["errs"] = [50.0] * 6
        s._bd_maybe_post(fs, "@Explore", "abc123", False, True, time.time())
        self.assertEqual(self.cap.contexts, [])

    def test_kill_switches(self):
        self.subagent_transcript()
        s = self.scraper(_bd_enabled=False)
        s.poll()
        self.assertEqual(self.cap.contexts, [])
        s = self.scraper()
        open(os.path.join(self.data, ".no-sweep"), "w").close()
        s.poll()
        self.assertEqual(self.cap.contexts, [])

    def test_dry_run_posts_and_saves_nothing(self):
        self.subagent_transcript()
        s = self.scraper(dry_run=True)
        s.poll()
        self.assertEqual(self.cap.contexts, [])
        self.assertFalse(os.path.exists(os.path.join(self.data, "scraper-breakdown")))

    def test_skipped_ack_retries_next_poll(self):
        self.subagent_transcript()
        self.cap.ack = b'{"status":"skipped","reason":"agent not resolved"}'
        s = self.scraper()
        s.poll()
        self.assertEqual(len(self.cap.contexts), 1)
        self.cap.ack = b'{"status":"ok"}'
        s.poll()
        self.assertEqual(len(self.cap.contexts), 2)
        s.poll()
        self.assertEqual(len(self.cap.contexts), 2)

    def test_dead_hub_trips_breaker_and_never_raises(self):
        self.subagent_transcript()
        sub2 = os.path.join(self.proj, "sess-1", "subagents", "agent-def456.jsonl")
        t = SyntheticTranscript()
        t.turn("x")
        t.write(sub2)
        s = self.scraper()
        s._context_url = "http://127.0.0.1:1/context"
        s.poll()
        self.assertTrue(s._bd_post_failed)

    def test_budget_resumes_across_polls(self):
        path, _ = self.subagent_transcript()
        s = self.scraper()
        # a tiny parse budget feeds nothing useful but must not corrupt state
        old = ts._BD_POLL_BUDGET_SECS
        ts._BD_POLL_BUDGET_SECS = 0.0
        try:
            s.poll()
        finally:
            ts._BD_POLL_BUDGET_SECS = old
        self.assertEqual(self.cap.contexts, [])
        s.poll()
        self.assertEqual(len(self.cap.contexts), 1)

    def test_quiet_transcript_costs_no_load_or_save(self):
        path, _ = self.subagent_transcript()
        s = self.scraper()
        s.poll()
        self.assertEqual(len(self.cap.contexts), 1)
        # age the file past "active" so no heartbeat is due, then settle
        old = time.time() - 3600
        os.utime(path, (old, old))
        s.poll()
        sd = os.path.join(self.data, "scraper-breakdown")
        sp = ts._bd_state_path(sd, path)
        before = os.stat(sp).st_mtime_ns
        calls = {"load": 0, "save": 0}
        real_load, real_save = ts._bd_load_state, ts._bd_save_state
        ts._bd_load_state = lambda *a, **k: (calls.__setitem__("load", calls["load"] + 1), real_load(*a, **k))[1]
        ts._bd_save_state = lambda *a, **k: (calls.__setitem__("save", calls["save"] + 1), real_save(*a, **k))[1]
        try:
            s.poll()
            s.poll()
        finally:
            ts._bd_load_state, ts._bd_save_state = real_load, real_save
        # the main (empty) lead file is quiet too; the subagent must not be touched
        self.assertEqual(calls, {"load": 0, "save": 0})
        self.assertEqual(os.stat(sp).st_mtime_ns, before)
        self.assertEqual(len(self.cap.contexts), 1)

    def test_failed_post_is_not_quiet(self):
        path, _ = self.subagent_transcript()
        old = time.time() - 3600
        os.utime(path, (old, old))
        self.cap.ack = b'{"status":"skipped"}'
        s = self.scraper()
        s.poll()
        s.poll()
        self.assertEqual(len(self.cap.contexts), 2)  # retried, not skipped as quiet

    def test_overlapping_pass_skips(self):
        import fcntl
        self.subagent_transcript()
        sd = os.path.join(self.data, "scraper-breakdown")
        os.makedirs(sd)
        with open(os.path.join(sd, ".lock"), "a") as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.scraper().poll()
        self.assertEqual(self.cap.contexts, [])
        self.scraper().poll()
        self.assertEqual(len(self.cap.contexts), 1)

    def test_atomic_write_unique_tmp(self):
        d = os.path.join(self.tmp, "w")
        p = os.path.join(d, "x.json")
        ts._bd_atomic_write(p, "one")
        ts._bd_atomic_write(p, "two")
        with open(p) as f:
            self.assertEqual(f.read(), "two")
        self.assertEqual(os.listdir(d), ["x.json"])

    def test_deleted_original_with_cache_copy_posts_nothing(self):
        path, _ = self.subagent_transcript()
        main = self.main_transcript()
        s = self.scraper()
        s.poll()
        n = len(self.cap.contexts)
        self.assertGreaterEqual(n, 1)
        # the original goes away; the scraper's cache copy remains
        os.remove(main)
        shutil.rmtree(os.path.join(self.proj, "sess-1"))
        self.assertTrue(os.path.isdir(os.path.join(self.data, "transcript-cache")))
        s.poll()
        s.poll()
        self.assertEqual(len(self.cap.contexts), n)
        sd = os.path.join(self.data, "scraper-breakdown")
        self.assertFalse(os.path.exists(ts._bd_state_path(sd, path)))
        self.assertEqual(
            s._bd_file(main, main, "", "", time.monotonic() + 30, time.time(), {}), False)

    def test_old_untouched_transcript_is_not_rebuilt(self):
        path, _ = self.subagent_transcript()
        old = time.time() - ts._BD_STATE_TTL - 3600
        os.utime(path, (old, old))
        s = self.scraper()
        s.poll()
        self.assertEqual(self.cap.contexts, [])
        self.assertFalse(os.path.exists(ts._bd_state_path(
            os.path.join(self.data, "scraper-breakdown"), path)))


if __name__ == "__main__":
    unittest.main()
