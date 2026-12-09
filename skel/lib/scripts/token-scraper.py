#!/usr/bin/env python3
"""token-scraper: reads Claude Code session JSONL files and POSTs per-message
token usage rows to hookd's /telemetry endpoint, and ships a focus-less
teammate's brief directive to /focus-timeline.

Default mode: single poll — process new bytes, save cursors, exit. Designed
for cron or systemd timer use.

--daemon mode: continuous poll loop with SIGINT/SIGTERM handling.

Pure-stdlib Python 3.8+. No third-party dependencies.
"""
from __future__ import annotations

import argparse
import base64
import decimal
import glob
import hashlib
import json
import logging
import logging.handlers
import math
import os
import pathlib
import re
import shutil
import signal
import socket
import struct
import sys
import tempfile
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone

# ---------------------------------------------------------------------------
# Version
# ---------------------------------------------------------------------------

_LOG_MAX_BYTES = 1_000_000  # rotate at ~1 MB


def _script_tree() -> str:
    here = os.path.dirname(os.path.abspath(__file__))
    for cand in (os.path.join(here, "..", ".."), os.path.join(here, "..")):
        if os.path.isfile(os.path.join(cand, "lib", "hook", "teamster.py")):
            return os.path.abspath(cand)
    return ""


def _basedir() -> str:
    """The client tree: TEAMSTER_BASEDIR, else the tree this script is installed
    in (lib/scripts/ or bin/), else ~/teamster."""
    return (os.environ.get("TEAMSTER_BASEDIR") or _script_tree()
            or os.path.join(os.path.expanduser("~"), "teamster"))


def _remote_config() -> dict:
    """<basedir>/etc/teamster-remote.json, written at remote install. Any problem
    (absent, unreadable, bad JSON, not an object) yields {}."""
    try:
        with open(os.path.join(_basedir(), "etc", "teamster-remote.json"), "rb") as f:
            cfg = json.loads(f.read(65536).decode("utf-8-sig"))
        return cfg if isinstance(cfg, dict) else {}
    except (OSError, ValueError):
        return {}


def _remote_str(cfg: dict, key: str) -> str:
    v = cfg.get(key)
    return v.strip() if isinstance(v, str) else ""


def _read_version() -> str:
    """Read <basedir>/VERSION; fall back to 'dev'."""
    candidates = [
        os.path.join(_basedir(), "VERSION"),
        os.path.join(os.path.dirname(os.path.abspath(__file__)),
                     "..", "..", "..", "VERSION"),
    ]
    for path in candidates:
        try:
            with open(path) as f:
                v = f.read().strip()
                if v:
                    return v
        except OSError:
            continue
    return "dev"


__version__ = _read_version()

# ---------------------------------------------------------------------------
# Pricing table
# SYNC ANCHOR: keep in sync with internal/pricing/pricing.go
# ---------------------------------------------------------------------------

# ModelPricing: (input, output, cache_read, cache_write) — USD per token.
_KNOWN: dict[str, tuple[float, float, float, float]] = {
    "claude-opus-4-5":  (0.000005,  0.000025,  0.0000005,  0.00000625),
    "claude-opus-4-6":  (0.000005,  0.000025,  0.0000005,  0.00000625),
    "claude-opus-4-7":  (0.000005,  0.000025,  0.0000005,  0.00000625),
    # opus-4-8 explicit entry: all opus 4.5+ are $5/$25 per Mtok; only
    # opus 4.0/4.1 were $15/$75.  Derived from COMPLETED anchor session a856fa7e.
    "claude-opus-4-8":   (0.000005,  0.000025,  0.0000005,  0.00000625),
    "claude-opus-5":     (0.000005,  0.000025,  0.0000005,  0.00000625),
    # opus-5-5 is a cheaper tier; longest-prefix keeps it apart from opus-5.
    "claude-opus-5-5":   (0.000004,  0.00002,   0.0000002,  0.000005),
    "claude-sonnet-4-5": (0.000003,  0.000015,  0.0000003,  0.00000375),
    "claude-sonnet-4-6": (0.000003,  0.000015,  0.0000003,  0.00000375),
    "claude-sonnet-5":   (0.000002,  0.00001,   0.0000002,  0.0000025),
    # sonnet-5-5 cache hits are 0.05x input ($0.10/Mtok), not sonnet-5's $0.20.
    "claude-sonnet-5-5": (0.000002,  0.00001,   0.0000001,  0.0000025),
    # haiku-5-5: prompts <=100K tokens tier; the >100K tier is not representable.
    "claude-haiku-5-5":  (0.0000001, 0.0000005, 0.00000001, 0.000000125),
    "claude-haiku-4-5":  (0.000001,  0.000005,  0.0000001,  0.00000125),
    # fable-5: 2x opus-4-8 tier (operator-confirmed).
    # Derived from COMPLETED anchor session a856fa7e (-1.5% vs OTel $154.69).
    "claude-fable-5":    (0.00001,   0.00005,   0.000001,   0.0000125),
    # fable-5-1: identical to fable-5 except cache reads ($0.25/Mtok).
    "claude-fable-5-1":  (0.00001,   0.00005,   0.00000025, 0.0000125),
    # fable-5-2: $8/$40, cache hit $0.20, 5m write $10.
    "claude-fable-5-2":  (0.000008,  0.00004,   0.0000002,  0.00001),
}

# Same-class fallback rates (most-recent known rate per class).
_CLASS_RATES: dict[str, tuple[float, float, float, float]] = {
    "opus":   (0.000005,  0.000025,  0.0000005,  0.00000625),
    "sonnet": (0.000002,  0.00001,   0.0000002,  0.0000025),
    "haiku":  (0.000001,  0.000005,  0.0000001,  0.00000125),
    "fable":  (0.00001,   0.00005,   0.000001,   0.0000125),
}


def _prefix_match(model: str, key: str) -> bool:
    """True when key is a prefix of model ending at a name-segment boundary
    (end of name, or '-', '@', ':', '['). Mirrors store.PrefixMatch in Go."""
    if not model.startswith(key):
        return False
    return len(model) == len(key) or model[len(key)] in "-@:["


def _price_for(model: str) -> tuple[float, float, float, float] | None:
    """Resolve pricing for a model string.

    Lookup order:
    1. Exact match in _KNOWN.
    2. Longest key in _KNOWN that is a prefix of model (handles dated suffixes
       like claude-sonnet-4-5-20250929).
    3. Same-class fallback via _CLASS_RATES (logs a warning — estimate only).
    Returns None when no pricing can be determined.
    """
    if model in _KNOWN:
        return _KNOWN[model]

    best_key = ""
    best_rates = None
    for key, rates in _KNOWN.items():
        if _prefix_match(model, key) and len(key) > len(best_key):
            best_key = key
            best_rates = rates
    if best_rates is not None:
        return best_rates

    for cls, rates in _CLASS_RATES.items():
        if cls in model:
            logging.warning(
                "priced model via same-class fallback (estimate, not authoritative) "
                "model=%s class=%s", model, cls)
            return rates

    return None


def compute_cost(model: str, input_tokens: int, output_tokens: int,
                 cache_read_tokens: int, cache_write_tokens: int) -> float:
    """Return total USD cost for the given token counts. Returns 0 for unknown models."""
    rates = _price_for(model)
    if rates is None:
        return 0.0
    inp, out, cr, cw = rates
    return (input_tokens * inp + output_tokens * out
            + cache_read_tokens * cr + cache_write_tokens * cw)


# Wire marker for "priced from the embedded table"; hookd swaps it for the
# runtime's sentinel rate id.
EMBEDDED_FALLBACK_RATE_ID = -1


def _fetch_rates(rates_url: str, runtime: str = "claude_code",
                 timeout: float = 5) -> list | None:
    """Fetch rate cards from hookd GET /rates. Returns rate dicts, or None on failure."""
    url = rates_url
    if runtime:
        url += "?runtime=" + runtime
    try:
        with urllib.request.urlopen(urllib.request.Request(url),
                                    timeout=timeout) as resp:
            data = json.loads(resp.read(4 * 1024 * 1024))
        rates = data.get("rates")
        if not isinstance(rates, list):
            raise ValueError("no rates array in response")
        return rates
    except Exception as exc:
        logging.warning("failed to fetch /rates: %s; using embedded table", exc)
        return None


def _parse_rate_ts(v) -> datetime | None:
    """Parse an RFC3339 timestamp from /rates; None when absent or unparseable."""
    if not v:
        return None
    try:
        v = re.sub(r"\.(\d+)", lambda m: "." + m.group(1)[:6].ljust(6, "0"), str(v))
        if v.endswith("Z"):
            v = v[:-1] + "+00:00"
        dt = datetime.fromisoformat(v)
        return dt if dt.tzinfo else dt.replace(tzinfo=timezone.utc)
    except ValueError:
        return None


def _effective_rates(rates: list, runtime: str, at: datetime) -> list:
    """Rows of runtime in effect at `at`; per (kind, key, variant) the latest valid_from wins."""
    latest: dict = {}
    for r in rates:
        if r.get("runtime") != runtime:
            continue
        start = _parse_rate_ts(r.get("valid_from"))
        if start is None or start > at:
            continue
        if r.get("valid_to") is not None:
            end = _parse_rate_ts(r["valid_to"])
            if end is None or end <= at:
                continue
        k = (r.get("match_kind"), r.get("model_key"), r.get("variant"))
        cur = latest.get(k)
        if cur is None or (start, r.get("id") or 0) > cur[0]:
            latest[k] = ((start, r.get("id") or 0), r)
    return [v[1] for v in latest.values()]


def _resolve_rate(rates: list | None, model: str,
                  runtime: str = "claude_code") -> dict | None:
    """Best rate in effect now: exact, then longest prefix, then class.

    A "[1m]" model tries variant "1m" first, then base with the suffix stripped.
    """
    if not rates:
        return None
    live = _effective_rates(rates, runtime, datetime.now(timezone.utc))
    base = model
    variants = ["base"]
    if model.endswith("[1m]"):
        base = model[:-len("[1m]")]
        variants = ["1m", "base"]
    for variant in variants:
        best = None
        best_rank = None
        for r in live:
            if r.get("variant") != variant:
                continue
            kind = r.get("match_kind")
            key = r.get("model_key") or ""
            if kind == "exact" and key == base:
                prio = 0
            elif kind == "prefix" and key and _prefix_match(base, key):
                prio = 1
            elif kind == "class" and key and key in base:
                prio = 2
            else:
                continue
            rank = (prio, -len(key))
            if best_rank is None or rank < best_rank:
                best, best_rank = r, rank
        if best is not None:
            return best
    return None


def _cost_from_rate(rate: dict, input_tokens: int, output_tokens: int,
                    cache_read: int, cache_write_5m: int,
                    cache_write_1h: int) -> float:
    """USD cost from a /rates row (decimal-string per-MTok values)."""
    return (input_tokens * float(rate["input_per_mtok"])
            + output_tokens * float(rate["output_per_mtok"])
            + cache_read * float(rate["cache_read_per_mtok"])
            + cache_write_5m * float(rate["cache_write_5m_per_mtok"])
            + cache_write_1h * float(rate["cache_write_1h_per_mtok"])) / 1_000_000.0


# ---------------------------------------------------------------------------
# Error logging (mirrors teamster.py pattern)
# ---------------------------------------------------------------------------

def _log_error(msg: str, **extra) -> None:
    """Append a JSON line to <basedir>/var/scraper-errors.log. Never raises."""
    try:
        log_dir = os.path.join(_basedir(), "var")
        os.makedirs(log_dir, exist_ok=True)
        log_path = os.path.join(log_dir, "scraper-errors.log")
        try:
            if os.path.getsize(log_path) > _LOG_MAX_BYTES:
                os.replace(log_path, log_path + ".old")
        except OSError:
            pass
        entry = {
            "ts": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "msg": msg,
        }
        entry.update(extra)
        with open(log_path, "a") as f:
            f.write(json.dumps(entry) + "\n")
    except Exception:
        pass  # logging must never crash the scraper


# ---------------------------------------------------------------------------
# agentName resolution from transcript (macOS top-level teammate sessions)
# ---------------------------------------------------------------------------

# On macOS, teammate sessions are top-level JSONL files with no .meta.json
# sidecar, so _agent_name_for() returns "". Scan the transcript itself for the
# first top-level "agentName" record and use it as the agent identity.
# Bounded to _AGENTNAME_SCAN_LIMIT bytes; agentName appears near the top.
_AGENTNAME_SCAN_LIMIT = 256 * 1024  # 256 KB — matches teamster.py constant

# Per-process memo: file path -> "@agentName" or "" (lead sessions).
# The scraper is long-running in daemon mode; this avoids re-scanning on
# every poll interval for sessions whose agentName is already known.
_agentname_cache: dict[str, str] = {}


def _agent_name_from_transcript(path: str) -> str:
    """Scan the head of a session transcript for a top-level agentName field.

    On macOS, dispatched teammates run as top-level sessions whose transcript
    contains an early record like {"agentName":"PizzaDude",...}. Lead sessions
    have no agentName. Returns "@<agentName>" or "" (not found / any error).

    Results are memoised in _agentname_cache keyed by file path so repeated
    poll() calls skip re-reading known-identified files. Empty results are NOT
    cached — if agentName hasn't been written yet (race between scraper poll
    and transcript write), the next poll will retry. Never raises.
    """
    if path in _agentname_cache:
        return _agentname_cache[path]
    result = ""
    try:
        bytes_read = 0
        with open(path, "rb") as f:
            for raw_line in f:
                bytes_read += len(raw_line)
                if bytes_read > _AGENTNAME_SCAN_LIMIT:
                    break
                if b"agentName" not in raw_line:
                    continue
                try:
                    rec = json.loads(raw_line)
                    name = rec.get("agentName", "")
                    if name and isinstance(name, str):
                        result = "@" + name
                        break
                except (json.JSONDecodeError, TypeError, AttributeError):
                    continue
    except Exception:
        pass  # unreadable transcript → leave agent_name empty
    # Only cache non-empty results. If agentName hasn't been written yet
    # (race: scraper polls the transcript before the first agentName record
    # appears), a miss here lets the next poll retry rather than permanently
    # misattributing this teammate's cost to the lead session.
    if result:
        _agentname_cache[path] = result
    return result


# ---------------------------------------------------------------------------
# Long-context ("[1m]") config
# ---------------------------------------------------------------------------

# Claude Code's API response (transcript message.model) never echoes back the
# "[1m]" long-context-beta annotation — it's a client-side label that only
# lives in ~/.claude/settings.json's "model" field (e.g. "claude-fable-5[1m]").
# Mirrors the Go scraper's identical constant and health-collector's copy
# (cmd/health-collector/main.go's longContextSuffix), which reads it back out
# of token_ledger.model.
_LONG_CONTEXT_SUFFIX = "[1m]"


def _claude_dir() -> str:
    """Claude Code's config dir: $CLAUDE_CONFIG_DIR if set, else ~/.claude."""
    d = os.environ.get("CLAUDE_CONFIG_DIR", "")
    if d:
        return os.path.expanduser(d)
    return os.path.join(os.path.expanduser("~"), ".claude")


def _configured_model() -> str:
    """Read the CLI's configured model from <claude config dir>/settings.json.

    Mirrors Go's configuredModel() (cmd/token-scraper/main.go). Returns "" on
    any error (missing file, malformed JSON, no "model" key) — the caller then
    applies no suffix.
    """
    try:
        path = os.path.join(_claude_dir(), "settings.json")
        with open(path) as f:
            data = json.load(f)
        model = data.get("model", "")
        return model if isinstance(model, str) else ""
    except Exception:
        return ""


# ---------------------------------------------------------------------------
# Dedup / usage helpers
# ---------------------------------------------------------------------------

def _dedup_key(line: dict) -> str:
    """Return the dedup key for a session transcript line.

    Matches Go dedupKey(): uses message.id + "|" + requestId when message.id
    is present; falls back to the top-level uuid so older lines are each their
    own group.
    """
    msg_id = (line.get("message") or {}).get("id", "")
    if not msg_id:
        return line.get("uuid", "")
    return msg_id + "|" + line.get("requestId", "")


def _usage_from_line(line: dict) -> dict:
    """Extract a usage dict from a parsed assistant transcript line."""
    msg = line.get("message") or {}
    usage = msg.get("usage") or {}
    cache_creation = usage.get("cache_creation") or {}
    content = msg.get("content") or []

    n_text = n_tool_use = n_thinking = 0
    for block in content:
        t = block.get("type", "")
        if t == "text":
            n_text += 1
        elif t == "tool_use":
            n_tool_use += 1
        elif t == "thinking":
            n_thinking += 1

    input_tokens = int(usage.get("input_tokens") or 0)
    output_tokens = int(usage.get("output_tokens") or 0)
    cache_read = int(usage.get("cache_read_input_tokens") or 0)
    cache_write = int(usage.get("cache_creation_input_tokens") or 0)
    cache_write_1h = int(cache_creation.get("ephemeral_1h_input_tokens") or 0)
    cache_write_5m = int(cache_creation.get("ephemeral_5m_input_tokens") or 0)

    return {
        "message_id":        _dedup_key(line),
        "session_id":        line.get("sessionId", ""),
        "timestamp":         line.get("timestamp", ""),
        "model":             msg.get("model", ""),
        "input_tokens":      input_tokens,
        "output_tokens":     output_tokens,
        "cache_read_tokens": cache_read,
        "cache_write_tokens": cache_write,
        "cache_write_1h":    cache_write_1h,
        "cache_write_5m":    cache_write_5m,
        "n_text":            n_text,
        "n_tool_use":        n_tool_use,
        "n_thinking":        n_thinking,
        "total_input":       input_tokens + cache_read + cache_write,
        "stop_reason":       msg.get("stop_reason", ""),
        "service_tier":      usage.get("service_tier", ""),
        "speed":             usage.get("speed", ""),
    }


def _merge_usage(dst: dict, src: dict) -> None:
    """Fold src into dst keeping per-field MAX; recompute total_input.

    Matches Go mergeUsage() exactly. Early streamed snapshots carry partial
    output_tokens or fewer content blocks; the final line has the true totals.
    """
    for field in ("input_tokens", "output_tokens", "cache_read_tokens",
                  "cache_write_tokens", "cache_write_1h", "cache_write_5m"):
        if src[field] > dst[field]:
            dst[field] = src[field]
    for field in ("n_text", "n_tool_use", "n_thinking"):
        if src[field] > dst[field]:
            dst[field] = src[field]
    # Recompute rather than max independently (matches Go).
    dst["total_input"] = (dst["input_tokens"]
                          + dst["cache_read_tokens"]
                          + dst["cache_write_tokens"])
    if not dst["stop_reason"]:
        dst["stop_reason"] = src["stop_reason"]


# ---------------------------------------------------------------------------
# Transcript context breakdown (port of internal/transcript/breakdown*.go)
# ---------------------------------------------------------------------------
#
# Since Claude Code 2.1.300 every transcript carries the exact API request
# (api-request / -shape / -blob rows). From them the request is rebuilt and its
# characters counted per category; a per-agent calibrator turns the counts into
# tokens, anchored to the request's exact usage. The result is POSTed to hookd's
# /context as source "transcript" for agents whose transcript only this host
# can read. The Go implementation (internal/transcript) is the reference: the
# algorithm, gate, calibrator and envelope here match it exactly, and
# testdata/breakdown/parity.json pins the two together (see
# test_token_scraper_breakdown.py).
#
# State is counts-only (never message text) and survives between oneshot runs
# in one small versioned file per transcript under <data_dir>/scraper-breakdown/.

_BD_CATS = ("system_prompt", "builtin_tools", "mcp_tools", "memory_reminders",
            "injected_system", "user_input", "assistant_text", "thinking",
            "tool_calls", "tool_results", "tool_additions", "images", "other")
(_C_SYSTEM, _C_BUILTIN, _C_MCP, _C_REMINDER, _C_INJECTED, _C_USER, _C_ATEXT,
 _C_THINK, _C_CALLS, _C_RESULTS, _C_ADD, _C_IMAGES, _C_OTHER) = range(13)
_BD_NCAT = len(_BD_CATS)
# Per-message accumulator: the 13 category char counts, then the direct TOKEN
# totals that bypass the chars/token fit: images under the standard and the
# high-resolution tier (the request picks one by model) and PDF documents.
_S_IMG_STD, _S_IMG_HIGH, _S_DOC = _BD_NCAT, _BD_NCAT + 1, _BD_NCAT + 2
_BD_NSLOT = _BD_NCAT + 3
_BD_FIRST_MESSAGE_CAT = _C_REMINDER

_BD_PRIOR = (2.7, 2.7, 2.7, 2.7, 2.7, 2.75, 2.6, 7.0, 2.0, 2.3, 2.7, 2.7, 2.7)
_BD_FORGET = 0.97
_BD_ACCURACY_WINDOW = 20
_BD_ACCURACY_MIN = 3
_BD_DIVERGE_MIN = 5
_BD_DIVERGE_PCT = 15.0

_BD_STATE_VERSION = 3  # 3: PDF /Count, base64 rules, image dim bounds, JS-format hash keys
_BD_MAX_OPEN_MERGES = 256
_BD_PERSIST_OPEN_MERGES = 8
_BD_MAX_MESSAGES = 20000        # prune the message table beyond this
_BD_KEEP_RECENT = 1024          # ... keeping the live chain + this many newest
_BD_MAX_STATE_BYTES = 8 << 20   # larger than this after pruning: drop, rebuild
_BD_STATE_TTL = 24 * 3600       # evict state of transcripts untouched this long
_BD_HEARTBEAT_SECS = 30
_BD_ACTIVE_SECS = 120           # file mtime this recent = "active" (heartbeat)
_BD_POLL_BUDGET_SECS = 20.0     # parse budget per poll; rest resumes next poll
_BD_HTTP_TIMEOUT = 2

_BD_HEX = frozenset("0123456789abcdef")
_RFC3339_RE = re.compile(
    r"^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})"
    r"(?:\.([0-9]{1,9}))?(Z|[+-][0-9]{2}:[0-9]{2})$")


def _bd_len(x) -> int:
    """Python len() of a string, else of its compact JSON (the prototype's L)."""
    if isinstance(x, str):
        return len(x)
    return len(json.dumps(x, ensure_ascii=False, separators=(",", ":")))


def _bd_js_num(x) -> str:
    """JavaScript Number.prototype.toString (JSON.stringify) of x. Mirror of Go
    jsNumber / gen_parity.py js_num."""
    x = float(x)
    if math.isinf(x) or math.isnan(x):
        return "null"
    if x == 0:
        return "0"
    sign = "-" if x < 0 else ""
    d = decimal.Decimal(repr(abs(x))).normalize().as_tuple()
    digits = "".join(map(str, d.digits))
    k, n = len(digits), len(d.digits) + d.exponent
    if k <= n <= 21:
        return sign + digits + "0" * (n - k)
    if 0 < n <= 21:
        return sign + digits[:n] + "." + digits[n:]
    if -6 < n <= 0:
        return sign + "0." + "0" * (-n) + digits
    m = digits[0] + ("." + digits[1:] if k > 1 else "")
    return sign + m + "e" + ("-" if n - 1 < 0 else "+") + str(abs(n - 1))


def _bd_canon_js(v) -> str:
    """Canonical JSON with numbers rendered as JavaScript does (Claude Code
    hashes messages in JS)."""
    if isinstance(v, bool) or v is None or isinstance(v, str):
        return json.dumps(v, ensure_ascii=False)
    if isinstance(v, (int, float)):
        return _bd_js_num(v)
    if isinstance(v, list):
        return "[" + ",".join(_bd_canon_js(x) for x in v) + "]"
    return "{" + ",".join(json.dumps(k, ensure_ascii=False) + ":" + _bd_canon_js(v[k])
                          for k in sorted(v)) + "}"


def _bd_js_differs(v) -> bool:
    """True when some number renders differently in JS than in Python."""
    if isinstance(v, bool) or v is None or isinstance(v, str):
        return False
    if isinstance(v, (int, float)):
        return _bd_js_num(v) != json.dumps(v)
    if isinstance(v, list):
        return any(_bd_js_differs(x) for x in v)
    return any(_bd_js_differs(x) for x in v.values())


_BD_LONE_SURROGATE = re.compile("[\ud800-\udfff]")


def _bd_enc(s: str) -> bytes:
    """UTF-8 bytes of s as Go hashes them: a lone surrogate (json.loads of an
    unpaired \\udXXX escape) becomes U+FFFD, as in Go's decoder."""
    return _BD_LONE_SURROGATE.sub("\ufffd", s).encode("utf-8")


def _bd_hash(obj) -> str:
    return hashlib.sha256(_bd_enc(json.dumps(
        obj, sort_keys=True, separators=(",", ":"),
        ensure_ascii=False))).hexdigest()


def _bd_canon(obj) -> str:
    return json.dumps(obj, sort_keys=True, separators=(",", ":"),
                      ensure_ascii=False)


def _bd_is_int(v) -> bool:
    return isinstance(v, int) and not isinstance(v, bool)


# --- images / documents: token estimates from dimensions / page count -------
# Mirror of internal/transcript/breakdown_image.go and gen_parity.py (the
# reference): Anthropic's documented visual-token formula and resize rule
# (platform.claude.com/docs/en/build-with-claude/vision), never characters.
_BD_PATCH = 28
_BD_TIER_STD = (1568, 1568)     # (max edge, max tokens)
_BD_TIER_HIGH = (2576, 4784)
_BD_PDF_TOKENS_PER_PAGE = 1568 + 2250
_BD_IMAGE_HEADER_BUDGET = 256 << 10
_BD_PDF_DECODE_BUDGET = 32 << 20
_BD_PDF_PAGE = re.compile(rb"/Type\s*/Page[^s]")
_BD_PDF_COUNT = re.compile(rb"/Count\s+(\d+)")
_BD_PDF_CHUNK, _BD_PDF_CARRY, _BD_PDF_MAX_COUNT = 1 << 20, 64, 10000


def _bd_patches(n: int) -> int:
    return (n + _BD_PATCH - 1) // _BD_PATCH


def _bd_resized_size(w, h, max_edge, max_tokens):
    def fits(w, h):
        return (_bd_patches(w) * _BD_PATCH <= max_edge
                and _bd_patches(h) * _BD_PATCH <= max_edge
                and _bd_patches(w) * _bd_patches(h) <= max_tokens)
    if w <= 0 or h <= 0 or fits(w, h):
        return w, h
    if h > w:
        rh, rw = _bd_resized_size(h, w, max_edge, max_tokens)
        return rw, rh
    aspect = w / h
    lo, hi = 1, w
    while lo + 1 < hi:
        mid = (lo + hi) // 2
        if fits(mid, max(round(mid / aspect), 1)):
            lo = mid
        else:
            hi = mid
    return lo, max(round(lo / aspect), 1)


def _bd_image_tokens(w, h, tier) -> int:
    rw, rh = _bd_resized_size(w, h, *tier)
    return _bd_patches(rw) * _bd_patches(rh)


_BD_B64_RUN = re.compile(r"[A-Za-z0-9+/\n\r ]*")
_BD_B64_SKIP = str.maketrans("", "", "\n\r ")


def _bd_b64_bytes(data: str, budget: int) -> bytes:
    """Decoded bytes of standard base64 under the shared rules (Go b64Stream /
    gen_parity.py b64_stream): '\\n', '\\r' and ' ' are skipped; complete 4-char
    quanta of A-Za-z0-9+/ are decoded; '=' finishes the current quantum (2
    chars -> 1 byte, 3 -> 2, 0 or 1 -> nothing) and stops; any other character
    stops; output stops at `budget` bytes (a partial quantum is truncated).
    Same result as the reference's per-character loop, at C speed."""
    end = _BD_B64_RUN.match(data).end()
    seg = data[:end].translate(_BD_B64_SKIP)
    full = len(seg) - len(seg) % 4
    max_chars = (budget + 2) // 3 * 4
    if full >= max_chars:
        return base64.b64decode(seg[:max_chars])[:budget]
    out = base64.b64decode(seg[:full]) if full else b""
    r = len(seg) - full
    if r in (2, 3) and end < len(data) and data[end] == "=":
        out += base64.b64decode(seg[full:] + "=" * (4 - r))
    return out[:budget]


def _bd_b64_stream(data: str, budget: int, chunk: int):
    """Yield the decoded bytes in chunks of at most `chunk` bytes."""
    out = _bd_b64_bytes(data, budget)
    for i in range(0, len(out), chunk):
        yield out[i:i + chunk]


def _bd_decode_prefix(data: str, budget: int) -> bytes:
    return b"".join(_bd_b64_stream(data, budget, budget))


def _bd_raw_image_dims(b: bytes):
    if len(b) >= 24 and b[:8] == b"\x89PNG\r\n\x1a\n" and b[12:16] == b"IHDR":
        return struct.unpack(">II", b[16:24])
    if len(b) >= 10 and b[:6] in (b"GIF87a", b"GIF89a"):
        return struct.unpack("<HH", b[6:10])
    if len(b) >= 30 and b[:4] == b"RIFF" and b[8:12] == b"WEBP":
        c = b[12:16]
        if c == b"VP8 " and b[23:26] == b"\x9d\x01\x2a":
            return (struct.unpack("<H", b[26:28])[0] & 0x3FFF,
                    struct.unpack("<H", b[28:30])[0] & 0x3FFF)
        if c == b"VP8L" and b[20] == 0x2F:
            return (1 + (b[21] | (b[22] & 0x3F) << 8),
                    1 + ((b[22] >> 6) | b[23] << 2 | (b[24] & 0x0F) << 10))
        if c == b"VP8X":
            return (1 + (b[24] | b[25] << 8 | b[26] << 16),
                    1 + (b[27] | b[28] << 8 | b[29] << 16))
        return None
    if len(b) >= 4 and b[0] == 0xFF and b[1] == 0xD8:
        i = 2
        while i + 3 < len(b):
            if b[i] != 0xFF:
                i += 1
                continue
            m = b[i + 1]
            if m == 0xFF:
                i += 1
                continue
            if m in (0x01, 0xD8) or 0xD0 <= m <= 0xD7:
                i += 2
                continue
            if m in (0xD9, 0xDA):
                return None
            seg = struct.unpack(">H", b[i + 2:i + 4])[0]
            if 0xC0 <= m <= 0xCF and m not in (0xC4, 0xC8, 0xCC):
                if i + 9 > len(b):
                    return None
                h, w = struct.unpack(">HH", b[i + 5:i + 9])
                return (w, h) if w > 0 and h > 0 else None
            i += 2 + seg
    return None


_BD_MAX_IMAGE_DIM = 1 << 20


def _bd_image_dims(b: bytes):
    """(w, h) or None; a zero or > 1<<20 dimension counts as unreadable."""
    d = _bd_raw_image_dims(b)
    if (not d or d[0] <= 0 or d[1] <= 0
            or d[0] > _BD_MAX_IMAGE_DIM or d[1] > _BD_MAX_IMAGE_DIM):
        return None
    return d


def _bd_add_image(b, out: list) -> None:
    src = b.get("source") or {}
    dims = None
    if isinstance(src, dict) and src.get("type") == "base64" and isinstance(src.get("data"), str):
        dims = _bd_image_dims(_bd_decode_prefix(src["data"], _BD_IMAGE_HEADER_BUDGET))
    if not dims:
        out[_S_IMG_STD] += _BD_TIER_STD[1]
        out[_S_IMG_HIGH] += _BD_TIER_HIGH[1]
        return
    out[_S_IMG_STD] += _bd_image_tokens(dims[0], dims[1], _BD_TIER_STD)
    out[_S_IMG_HIGH] += _bd_image_tokens(dims[0], dims[1], _BD_TIER_HIGH)


def _bd_add_document(b, out: list) -> bool:
    """Count a base64 PDF document as pages x tokens; False (caller counts it
    as characters) for any other source."""
    src = b.get("source") or {}
    if not (isinstance(src, dict) and src.get("type") == "base64"
            and isinstance(src.get("data"), str)):
        return False
    out[_S_DOC] += _bd_pdf_pages(src["data"]) * _BD_PDF_TOKENS_PER_PAGE
    return True


def _bd_pdf_pages(data: str) -> int:
    """max(uncompressed page objects, largest /Count in 1..10000), at least 1;
    scanned in 1 MiB decoded chunks with a 64-byte carry (a match counts only
    if it ends past the carry). Mirror of Go pdfPages."""
    objs, count, carry = 0, 0, b""
    for chunk in _bd_b64_stream(data, _BD_PDF_DECODE_BUDGET, _BD_PDF_CHUNK):
        buf = carry + chunk
        objs += sum(1 for m in _BD_PDF_PAGE.finditer(buf) if m.end() > len(carry))
        for m in _BD_PDF_COUNT.finditer(buf):
            n = int(m.group(1))
            if count < n <= _BD_PDF_MAX_COUNT:
                count = n
        carry = buf[-_BD_PDF_CARRY:]
    return max(objs, count, 1)


def _bd_tool_result_chars(c, out: list) -> int:
    """A tool_result's characters exclude its image/document blocks (counted as
    tokens into `out`); non-list content keeps its plain length."""
    if not isinstance(c, list):
        return _bd_len(c)
    kept = []
    for e in c:
        t = e.get("type") if isinstance(e, dict) else None
        if t == "image":
            _bd_add_image(e, out)
        elif t == "document" and _bd_add_document(e, out):
            pass
        else:
            kept.append(e)
    return _bd_len(kept)


def _bd_high_res_model(model) -> bool:
    """Claude 4.7 and later are high-resolution. The version is parsed after the
    first "claude-" anywhere in the id (Bedrock "anthropic.claude-...", Vertex
    "claude-...@date" with "@..." stripped); unparseable means standard."""
    if not isinstance(model, str) or "claude-" not in model:
        return False
    rest = model[model.index("claude-") + len("claude-"):].split("@", 1)[0]
    major, minor = -1, 0
    for part in rest.split("-"):
        m = re.match(r"[0-9]+", part)
        if not m or len(part) >= 8:
            if major >= 0:
                break
            continue
        if major < 0:
            major = int(m.group())
            continue
        minor = int(m.group())
        break
    if major < 0:
        return False
    return major > 4 or (major == 4 and minor >= 7)


def _bd_block_chars(role: str, b, out: list) -> None:
    if not isinstance(b, dict):
        out[_C_OTHER] += _bd_len(b)
        return
    t = b.get("type")
    if t == "text":
        txt = b.get("text", "")
        n = _bd_len(txt)
        if role == "system":
            out[_C_INJECTED] += n
        elif (role == "user" and isinstance(txt, str)
              and txt.lstrip().startswith("<system-reminder>")):
            out[_C_REMINDER] += n
        elif role == "user":
            out[_C_USER] += n
        else:
            out[_C_ATEXT] += n
    elif t == "thinking":
        out[_C_THINK] += _bd_len(b.get("thinking", "")) + _bd_len(b.get("signature", ""))
    elif t == "redacted_thinking":
        out[_C_THINK] += _bd_len(b.get("data", ""))
    elif t == "tool_use":
        out[_C_CALLS] += _bd_len(b.get("input", {})) + _bd_len(b.get("name", "")) + 40
    elif t == "tool_result":
        out[_C_RESULTS] += _bd_tool_result_chars(b.get("content", ""), out)
    elif t == "tool_addition":
        out[_C_ADD] += _bd_len(b)
    elif t == "image":
        _bd_add_image(b, out)
    elif t == "document" and _bd_add_document(b, out):
        pass
    else:
        out[_C_OTHER] += _bd_len(b)


def _bd_message_chars(role: str, content, out: list) -> None:
    if isinstance(content, str):
        content = [{"type": "text", "text": content}]
    if not isinstance(content, list):
        return
    for b in content:
        _bd_block_chars(role, b, out)


def _bd_blocks_of(content):
    """Content as a list of blocks (a string is one text block); None if neither."""
    if isinstance(content, str):
        return [{"type": "text", "text": content}]
    if isinstance(content, list):
        return content
    return None


def _bd_version_supported(v) -> bool:
    if not isinstance(v, str):
        return False
    p = v.split(".", 2)
    if len(p) != 3 or p[0] != "2" or p[1] != "1":
        return False
    m = re.match(r"[0-9]+", p[2])
    return bool(m) and int(m.group(0)) >= 300


def _bd_parse_ts(ts):
    """RFC3339 -> canonical UTC RFC3339Nano string (Go's Format), or None."""
    if not isinstance(ts, str):
        return None
    m = _RFC3339_RE.match(ts)
    if not m:
        return None
    y, mo, d, h, mi, s, frac, tz = m.groups()
    try:
        if tz == "Z":
            off = timezone.utc
        else:
            sign = 1 if tz[0] == "+" else -1
            off = timezone(sign * timedelta(hours=int(tz[1:3]), minutes=int(tz[4:6])))
        dt = datetime(int(y), int(mo), int(d), int(h), int(mi), int(s),
                      tzinfo=off).astimezone(timezone.utc)
    except (ValueError, OverflowError):
        return None
    out = dt.strftime("%Y-%m-%dT%H:%M:%S")
    frac = (frac or "").ljust(9, "0").rstrip("0")
    return out + ("." + frac if frac else "") + "Z"


class _BDReconstructor:
    """Incremental request reconstruction for one transcript: counts only.

    feed(raw_line, offset) consumes one complete JSONL line and returns a
    sample dict when that line delivered (or changed) the exact usage of the
    current request. Mirrors transcript.Reconstructor.
    """

    def __init__(self):
        self.msg_index: dict = {}       # sha256 hex -> slot in msg_chars
        self.msg_chars: list = []       # slot -> [13 ints]
        self.shapes: dict = {}          # shapeHash -> [system, builtin, mcp]
        self.open: dict = {}            # message id -> merge state (dict)
        self.seq = 0
        self.user_run = None            # hashlib object or None
        self.user_run_js = None         # same, JS number format; None until a number differs
        self.user_run_rows = 0
        self.user_run_blocks = 0
        self.user_run_chars = [0] * _BD_NSLOT
        self.user_run_off = -1
        self.prev_id = ""
        self.prev_chain: list = []
        self.prev_msg = [0] * _BD_NSLOT
        self.prev_missing = 0
        self.prev_taint = ""
        self.cur = None                 # {"s": sample, "has_shape": bool}
        self.latest = None
        self.status = {"ok": True, "reason": "", "version": "",
                       "requests": 0, "rejected": 0}
        self.session_id = ""

    # -- gate ---------------------------------------------------------------

    def _reject(self, reason: str) -> None:
        self.status["rejected"] += 1
        self.status["ok"] = False
        self.status["reason"] = reason

    # -- rows ---------------------------------------------------------------

    def feed(self, raw: bytes, off: int = 0):
        try:
            row = json.loads(raw)
        except Exception:
            return None
        if not isinstance(row, dict):
            return None
        t = row.get("type")
        if t == "api-request-shape":
            self._feed_shape(row)
        elif t == "api-request-blob":
            self._feed_blob(row)
        elif t == "api-request":
            self._feed_request(row)
        elif t == "user":
            self._note_session(row)
            self._feed_user(row, off)
        elif t == "assistant":
            self._note_session(row)
            return self._feed_assistant(row, off)
        return None

    def _note_session(self, row) -> None:
        if not self.session_id:
            sid = row.get("sessionId")
            if isinstance(sid, str):
                self.session_id = sid

    def _feed_shape(self, row) -> None:
        h = row.get("shapeHash")
        shape = row.get("shape")
        sysv = shape.get("system") if isinstance(shape, dict) else None
        tools = shape.get("tools") if isinstance(shape, dict) else None
        if (not isinstance(h, str) or not isinstance(sysv, (list, str))
                or not isinstance(tools, list)):
            self._reject("malformed api-request-shape")
            return
        mcp = 0
        for t in tools:
            name = t.get("name", "") if isinstance(t, dict) else ""
            if isinstance(name, str) and name.startswith("mcp__"):
                mcp += _bd_len(t)
        self.shapes[h] = [_bd_len(sysv), _bd_len(tools) - mcp, mcp]

    def _reset_user_run(self) -> None:
        self.user_run = None
        self.user_run_js = None
        self.user_run_off = -1

    def _register(self, obj, ch: list) -> None:
        """Index a message under its Python canonical hash and, when a number
        renders differently in JS (Claude Code hashes in JS), also under the
        JS form."""
        self._insert(_bd_hash(obj), ch)
        if _bd_js_differs(obj):
            self._insert(hashlib.sha256(_bd_enc(_bd_canon_js(obj))).hexdigest(), ch)

    def _insert(self, key: str, ch: list) -> None:
        if key in self.msg_index:
            return
        self.msg_index[key] = len(self.msg_chars)
        self.msg_chars.append(list(ch))

    @staticmethod
    def _norm_hash(h):
        if not isinstance(h, str) or len(h) != 64:
            return None
        h = h.lower()
        return h if _BD_HEX.issuperset(h) else None

    def _feed_blob(self, row) -> None:
        key = self._norm_hash(row.get("hash"))
        msg = row.get("message")
        role = msg.get("role") if isinstance(msg, dict) else None
        content = msg.get("content") if isinstance(msg, dict) else None
        if key is None or not isinstance(role, str) or content is None:
            self._reject("malformed api-request-blob")
            return
        ch = [0] * _BD_NSLOT
        _bd_message_chars(role, content, ch)
        self._insert(key, ch)

    def _feed_user(self, row, off: int) -> None:
        m = row.get("message")
        if not isinstance(m, dict) or "content" not in m:
            return
        c = m["content"]
        ch = [0] * _BD_NSLOT
        _bd_message_chars("user", c, ch)
        self._register({"role": "user", "content": c}, ch)
        if isinstance(c, str):
            self._register({"role": "user", "content": [
                {"type": "text", "text": c}]}, ch)
        self._extend_user_run(c, ch, off)

    def _extend_user_run(self, c, ch, off: int) -> None:
        """Index the merged form of consecutive user rows: Claude Code sends
        parallel tool results (one transcript row each) as ONE user message and
        omits its blob."""
        blocks = _bd_blocks_of(c)
        if blocks is None:
            self._reset_user_run()
            return
        if self.user_run is None:
            self.user_run = hashlib.sha256()
            self.user_run.update(b'{"content":[')
            self.user_run_rows = self.user_run_blocks = 0
            self.user_run_chars = [0] * _BD_NSLOT
            self.user_run_off = off
        for b in blocks:
            sep = "," if self.user_run_blocks > 0 else ""
            if self.user_run_js is None and _bd_js_differs(b):
                # up to here the JS form equals the Python one
                self.user_run_js = self.user_run.copy()
            if self.user_run_js is not None:
                self.user_run_js.update(_bd_enc(sep + _bd_canon_js(b)))
            self.user_run.update(_bd_enc(sep + _bd_canon(b)))
            self.user_run_blocks += 1
        self.user_run_rows += 1
        for i in range(_BD_NSLOT):
            self.user_run_chars[i] += ch[i]
        if self.user_run_rows >= 2:
            suffix = b'],"role":"user"}'
            h = self.user_run.copy()
            h.update(suffix)
            self._insert(h.hexdigest(), self.user_run_chars)
            if self.user_run_js is not None:
                j = self.user_run_js.copy()
                j.update(suffix)
                self._insert(j.hexdigest(), self.user_run_chars)

    def _feed_assistant(self, row, off: int, replay: bool = False):
        self._reset_user_run()
        m = row.get("message")
        if not isinstance(m, dict):
            return None
        mid = m.get("id")
        if isinstance(mid, str) and m.get("content") is not None:
            self._merge_assistant(mid, m["content"], off)
        if replay or self.cur is None:
            return None
        u = m.get("usage")
        if not isinstance(u, dict):
            u = {}

        def n(k):
            v = u.get(k)
            return v if _bd_is_int(v) else 0

        exact = n("input_tokens") + n("cache_read_input_tokens") + n("cache_creation_input_tokens")
        if exact == 0:
            return None
        s = self.cur["s"]
        if not self.cur["has_shape"] or exact == s["exact"]:
            s["exact"] = exact
            return None
        s["exact"] = exact
        self.latest = dict(s, chars=list(s["chars"]))
        return self.latest

    def _merge_assistant(self, mid: str, content, off: int) -> None:
        blocks = _bd_blocks_of(content)
        if blocks is None:
            return
        om = self.open.get(mid)
        if om is None:
            if len(self.open) >= _BD_MAX_OPEN_MERGES:
                oldest = min(self.open, key=lambda k: self.open[k]["seq"])
                del self.open[oldest]
            h = hashlib.sha256()
            h.update(b'{"content":[')
            om = {"h": h, "js": None, "n": 0, "chars": [0] * _BD_NSLOT,
                  "last": None, "last_js": None, "owned": False, "slot": -1,
                  "seq": 0, "off": off}
            self.open[mid] = om
        self.seq += 1
        om["seq"] = self.seq
        for b in blocks:
            sep = "," if om["n"] > 0 else ""
            if om["js"] is None and _bd_js_differs(b):
                om["js"] = om["h"].copy()  # equal to the Python form up to here
            if om["js"] is not None:
                om["js"].update(_bd_enc(sep + _bd_canon_js(b)))
            om["h"].update(_bd_enc(sep + _bd_canon(b)))
            om["n"] += 1
            _bd_block_chars("assistant", b, om["chars"])
        suffix = b'],"role":"assistant"}'
        fin = om["h"].copy()
        fin.update(suffix)
        key = fin.hexdigest()
        jkey = None
        if om["js"] is not None:
            jf = om["js"].copy()
            jf.update(suffix)
            jkey = jf.hexdigest()
        if om["owned"]:
            # Only the fully merged message is indexed: retract the shorter
            # prefix(es) this merge registered earlier.
            if key != om["last"]:
                self.msg_index.pop(om["last"], None)
            if om["last_js"] and om["last_js"] != jkey:
                self.msg_index.pop(om["last_js"], None)
        om["last"], om["last_js"] = key, jkey
        if key in self.msg_index:
            om["owned"] = False
            return
        om["owned"] = True
        if om["slot"] >= 0:
            self.msg_chars[om["slot"]] = list(om["chars"])
            self.msg_index[key] = om["slot"]
        else:
            om["slot"] = len(self.msg_chars)
            self.msg_index[key] = om["slot"]
            self.msg_chars.append(list(om["chars"]))
        if jkey:
            self.msg_index.setdefault(jkey, om["slot"])

    def _feed_request(self, row) -> None:
        st = self.status
        st["requests"] += 1
        rid = row.get("id")
        ver = row.get("version")
        sh = row.get("shapeHash")
        tail = row.get("tail")
        keep = row.get("keep", 0)
        tail_ok = isinstance(tail, list) and all(isinstance(x, str) for x in tail)
        if (not isinstance(rid, str) or not isinstance(sh, str) or not tail_ok
                or not _bd_is_int(keep) or keep < 0):
            self._reject("malformed api-request")
            self.prev_id, self.prev_chain = "", []
            self.prev_msg, self.prev_missing = [0] * _BD_NSLOT, 0
            self.cur = None
            return
        st["version"] = ver if isinstance(ver, str) else ""

        taint = ""
        if not _bd_version_supported(ver):
            taint = 'unsupported version "%s"' % ver
            self._reject(taint)
        stamp = _bd_parse_ts(row.get("timestamp"))
        if stamp is None:
            taint = "malformed api-request timestamp"
            self._reject(taint)

        base = row.get("base")
        has_base = isinstance(base, str)
        fresh = (not has_base) or keep == 0
        base_chain: list = []
        base_msg = [0] * _BD_NSLOT
        base_missing = 0
        if has_base and base == self.prev_id and self.prev_id != "":
            base_chain, base_msg, base_missing = (
                self.prev_chain, self.prev_msg, self.prev_missing)
            if taint == "" and not fresh:
                taint = self.prev_taint
        elif has_base and keep > 0:
            if taint == "":
                taint = "api-request base not found"
        if keep > len(base_chain):
            if taint == "" and has_base and keep > len(base_chain) + base_missing:
                taint = "api-request keep exceeds base chain"
            keep = len(base_chain)

        if keep == len(base_chain):
            msg = list(base_msg)
        else:
            msg = [0] * _BD_NSLOT
            for ix in base_chain[:keep]:
                c = self.msg_chars[ix]
                for i in range(_BD_NSLOT):
                    msg[i] += c[i]
        chain = base_chain[:keep]
        missing = 0
        for h in tail:
            key = self._norm_hash(h)
            ix = self.msg_index.get(key) if key else None
            if ix is None:
                missing += 1
                continue
            chain.append(ix)
            c = self.msg_chars[ix]
            for i in range(_BD_NSLOT):
                msg[i] += c[i]
        chain_missing = missing + (0 if fresh else base_missing)

        sc = self.shapes.get(sh)
        if sc is None and taint == "":
            taint = "unknown shapeHash"
        chain_taint = "" if taint == "unknown shapeHash" else taint
        self.prev_id, self.prev_chain, self.prev_msg = rid, chain, msg
        self.prev_missing, self.prev_taint = chain_missing, chain_taint

        params = row.get("params")
        model = params.get("model") if isinstance(params, dict) else ""
        qs = row.get("querySource")
        chars = list(msg[:_BD_NCAT])
        tokens = [0] * _BD_NCAT
        tokens[_C_IMAGES] = msg[_S_IMG_HIGH if _bd_high_res_model(model) else _S_IMG_STD]
        tokens[_C_OTHER] = msg[_S_DOC]
        if sc is not None:
            chars[_C_SYSTEM] += sc[0]
            chars[_C_BUILTIN] += sc[1]
            chars[_C_MCP] += sc[2]
        if taint == "" and chain_missing * 20 > len(chain):
            taint = "unresolved message blobs: %d of %d" % (
                chain_missing, len(chain) + chain_missing)
        if taint == "" and st["reason"] and fresh:
            st["ok"], st["reason"] = True, ""
        self.cur = {"has_shape": sc is not None, "s": {
            "id": rid, "ts": stamp or "", "version": ver if isinstance(ver, str) else "",
            "qs": qs if isinstance(qs, str) else "",
            "model": model if isinstance(model, str) else "",
            "chars": chars, "tokens": tokens, "exact": 0, "messages": len(chain),
            "missing": missing, "chain_missing": chain_missing, "fresh": fresh,
            "trusted": taint == "", "untrusted": taint}}

    # -- persistence --------------------------------------------------------

    def to_state(self) -> dict:
        """Counts-only snapshot. Open assistant merges and the open user run
        hold an un-serialisable hash state, so only their first row's byte
        offset is stored; the next run replays those rows (see replay)."""
        ranked = sorted(self.open.items(), key=lambda kv: kv[1]["seq"],
                        reverse=True)[:_BD_PERSIST_OPEN_MERGES]
        persisted_open = {mid: om["off"] for mid, om in ranked}
        # Their partial keys are retracted on replay; drop them from the index
        # so replay re-adds exactly what the merge held (the orphan slot is
        # collected by the prune below when nothing references it).
        drop = set()
        for _, om in ranked:
            if om["owned"]:
                drop.update(k for k in (om["last"], om["last_js"]) if k)
        index = {k: v for k, v in self.msg_index.items() if k not in drop}
        chars, chain, prev_chain_remap = self._prune(index)
        return {
            "keys": list(index.keys()),
            "slots": [prev_chain_remap[v] for v in index.values()],
            "chars": chars,
            "shapes": self.shapes,
            "prev": {"id": self.prev_id, "chain": chain, "msg": self.prev_msg,
                     "missing": self.prev_missing, "taint": self.prev_taint},
            "cur": self.cur, "latest": self.latest, "status": self.status,
            "open": persisted_open, "urun_off": self.user_run_off,
            "session_id": self.session_id,
        }

    def _prune(self, index: dict):
        """Compact the slot table to the referenced slots; beyond the cap keep
        only the live chain plus the newest messages."""
        keep = set(index.values())
        if len(index) > _BD_MAX_MESSAGES:
            live = set(self.prev_chain)
            newest = sorted(index.values())[-_BD_KEEP_RECENT:]
            keep = live | set(newest)
            for k in [k for k, v in index.items() if v not in keep]:
                del index[k]
        keep |= set(self.prev_chain)
        order = sorted(keep)
        remap = {old: new for new, old in enumerate(order)}
        chars = [self.msg_chars[o] for o in order]
        chain = [remap[x] for x in self.prev_chain]
        return chars, chain, remap

    @classmethod
    def from_state(cls, d: dict) -> "_BDReconstructor":
        r = cls()
        r.msg_chars = [list(c) for c in d["chars"]]
        if any(len(c) != _BD_NSLOT for c in r.msg_chars):
            raise ValueError("bad chars row")
        r.msg_index = dict(zip(d["keys"], d["slots"]))
        r.shapes = {k: list(v) for k, v in d["shapes"].items()}
        p = d["prev"]
        r.prev_id, r.prev_chain = p["id"], list(p["chain"])
        r.prev_msg, r.prev_missing, r.prev_taint = list(p["msg"]), p["missing"], p["taint"]
        r.cur, r.latest, r.status = d["cur"], d["latest"], d["status"]
        r.session_id = d.get("session_id", "")
        return r

    def replay_from(self, d: dict) -> int:
        """Byte offset the next run must replay from (-1: nothing to replay)."""
        offs = list(d["open"].values())
        if d["urun_off"] >= 0:
            offs.append(d["urun_off"])
        return min(offs) if offs else -1

    def replay(self, d: dict, raw: bytes, off: int) -> None:
        """Rebuild open-merge / user-run hash state from one already-consumed
        row. Only user rows and the persisted open assistant ids matter; nothing
        else (requests, usage, samples) is touched."""
        try:
            row = json.loads(raw)
        except Exception:
            return
        if not isinstance(row, dict):
            return
        t = row.get("type")
        if t == "user":
            self._feed_user(row, off)
        elif t == "assistant":
            m = row.get("message")
            if isinstance(m, dict) and m.get("id") in d["open"]:
                self._feed_assistant(row, off, replay=True)
            else:
                self._reset_user_run()


class _BDCalibrator:
    """One scale factor over fixed per-category priors, fitted by weighted
    least squares on relative error with exponential forgetting
    (transcript.Calibrator)."""

    def __init__(self):
        self.st = {"num": 0.0, "den": 0.0, "n": 0, "errs": []}
        self.last_id = ""
        self.snap = {"num": 0.0, "den": 0.0, "n": 0, "errs": []}

    @staticmethod
    def _clone(s):
        return {"num": s["num"], "den": s["den"], "n": s["n"], "errs": list(s["errs"])}

    @staticmethod
    def prior_tokens(chars) -> float:
        t = 0.0
        for i, v in enumerate(chars):
            t += float(v) / _BD_PRIOR[i]
        return t

    def scale(self) -> float:
        if self.st["den"] <= 0:
            return 1.0
        return self.st["num"] / self.st["den"]

    def observe(self, s: dict) -> None:
        if not s["trusted"] or s["exact"] <= 0:
            return
        if s["id"] != "" and s["id"] == self.last_id:
            self.st = self._clone(self.snap)
        else:
            self.snap = self._clone(self.st)
            self.last_id = s["id"]
        p = self.prior_tokens(s["chars"])
        if p <= 0:
            return
        exact = float(s["exact"])
        # Direct token estimates (images, documents) are part of the exact
        # total but not of the chars/token fit: fit only the character share.
        direct = float(sum(s.get("tokens") or ()))
        if self.st["n"] > 0:
            e = 100 * abs(self.scale() * p + direct - exact) / exact
            self.st["errs"].append(e)
            if len(self.st["errs"]) > _BD_ACCURACY_WINDOW:
                self.st["errs"] = self.st["errs"][-_BD_ACCURACY_WINDOW:]
        if exact - direct <= 0:
            self.st["n"] += 1
            return
        r = p / (exact - direct)
        self.st["num"] = _BD_FORGET * self.st["num"] + r
        self.st["den"] = _BD_FORGET * self.st["den"] + r * r
        self.st["n"] += 1

    def estimate(self, chars):
        k = self.scale()
        per = [k * float(v) / _BD_PRIOR[i] for i, v in enumerate(chars)]
        total = 0.0
        for x in per:
            total += x
        return per, total

    def estimate_sample(self, s: dict):
        """estimate() of the sample's chars plus its direct token estimates."""
        per, total = self.estimate(s["chars"])
        for i, v in enumerate(s.get("tokens") or ()):
            per[i] += float(v)
            total += float(v)
        return per, total

    def chars_per_token(self, chars) -> float:
        _, t = self.estimate(chars)
        if t <= 0:
            return 0.0
        return float(sum(chars)) / t

    def accuracy_pct(self):
        errs = self.st["errs"]
        if len(errs) < _BD_ACCURACY_MIN:
            return None
        t = 0.0
        for e in errs:
            t += e
        return t / len(errs)

    def diverged(self) -> bool:
        if len(self.st["errs"]) < _BD_DIVERGE_MIN:
            return False
        return self.accuracy_pct() > _BD_DIVERGE_PCT

    def to_state(self) -> dict:
        return {"st": self.st, "last_id": self.last_id, "snap": self.snap}

    @classmethod
    def from_state(cls, d: dict) -> "_BDCalibrator":
        c = cls()
        c.st, c.last_id, c.snap = d["st"], d["last_id"], d["snap"]
        return c


def _bd_round2(x: float) -> float:
    """math.Round(x*100)/100 (half away from zero; x is never negative)."""
    y = x * 100
    f = math.floor(y)
    if y - f >= 0.5:
        f += 1
    return f / 100


def _bd_largest_remainder(w, total: int) -> list:
    """Hamilton apportionment; ties go to the lower index."""
    out = [0] * len(w)
    s = 0.0
    for v in w:
        s += v
    if s <= 0 or total <= 0:
        return out
    rems = []
    given = 0
    for i, v in enumerate(w):
        q = v / s * float(total)
        f = math.floor(q)
        out[i] = int(f)
        given += out[i]
        if v > 0:
            rems.append((i, q - f))
    rems.sort(key=lambda r: -r[1])  # stable: ties keep ascending index
    k = 0
    while given < total and rems:
        out[rems[k][0]] += 1
        given += 1
        k = (k + 1) % len(rems)
    return out


def _bd_breakdown(s: dict, cal, window: int, scale_to: int = 0):
    """CONTRACT §1 envelope for sample s, or None when the gate/calibrator
    refuses (untrusted, diverged, or no total). transcript.Breakdown."""
    if not s["trusted"] or cal.diverged():
        return None
    total, basis = s["exact"], "usage"
    if scale_to > 0:
        total, basis = scale_to, "mod"
    if total <= 0 or sum(s["chars"]) + sum(s.get("tokens") or ()) <= 0:
        return None
    per, _ = cal.estimate_sample(s)
    alloc = _bd_largest_remainder(per, total)
    env = {
        "source": "transcript", "method": "transcript-v1",
        "measured_at": s["ts"], "window": window,
        "total_tokens": total, "total_basis": basis,
        "chars_per_token": _bd_round2(cal.chars_per_token(s["chars"])),
        "cc_version": s["version"],
    }
    acc = cal.accuracy_pct()
    if acc is not None:
        env["accuracy_pct"] = _bd_round2(acc)
    cats = [{"name": _BD_CATS[i], "tokens": n, "kind": "used"}
            for i, n in enumerate(alloc) if n > 0]
    if window > 0:
        cats.append({"name": "free", "tokens": max(window - total, 0), "kind": "free"})
    env["categories"] = cats
    return env


# SYNC ANCHOR: keep in sync with cmd/health-collector (modelClassContextWindows
# and contextWindowForModel in teammate_context.go, defaultContextWindow in
# main.go). Every known model class carries the account's 1M long-context
# window and the unknown-model default is 1M too, so the hub collector and this
# reporter agree for the same model; the old "[1m]"/200k heuristic is gone.
_BD_MODEL_CLASS_WINDOWS = {"opus": 1_000_000, "sonnet": 1_000_000,
                           "haiku": 1_000_000, "fable": 1_000_000}
_BD_DEFAULT_WINDOW = 1_000_000


def _bd_window(model: str, exact: int, long_context: bool) -> int:
    """Context window of the agent, resolved as the hub collector does: a
    "[1m]" model (or the lead's configured long-context model) is 1M; else the
    model's class window (substring match); else the default."""
    if long_context or "[1m]" in model:
        return 1_000_000
    for cls, w in _BD_MODEL_CLASS_WINDOWS.items():
        if cls in model:
            return w
    return _BD_DEFAULT_WINDOW


class _BDFileState:
    """Per-transcript breakdown state: reconstructor + calibrator + cursor."""

    def __init__(self):
        self.rec = _BDReconstructor()
        self.cal = _BDCalibrator()
        self.fed_off = 0
        self.size = 0
        self.head = ""
        self.head_len = 0
        self.posted_id = ""
        self.posted_exact = 0
        self.posted_at = 0.0
        self.touched = 0.0


def _bd_state_path(state_dir: str, key: str) -> str:
    return os.path.join(state_dir, hashlib.sha1(key.encode("utf-8", "surrogatepass")).hexdigest()[:20] + ".json")


def _bd_head_fingerprint(path: str, n: int) -> str:
    """sha1 of the file's first n bytes: detects a transcript rewritten under
    the same name (the saved state would then describe a different file)."""
    try:
        with open(path, "rb") as f:
            return hashlib.sha1(f.read(n)).hexdigest()
    except OSError:
        return ""


def _bd_load_state(state_dir: str, key: str, path: str):
    """Load the saved state for transcript `key`, replaying open merges. Any
    problem (missing, corrupt, version mismatch, file rewritten) -> None, and
    the caller rebuilds from offset 0."""
    sp = _bd_state_path(state_dir, key)
    try:
        with open(sp) as f:
            d = json.load(f)
        if (d.get("v") != _BD_STATE_VERSION or d.get("key") != key):
            return None
        fs = _BDFileState()
        fs.rec = _BDReconstructor.from_state(d["rec"])
        fs.cal = _BDCalibrator.from_state(d["cal"])
        fs.fed_off, fs.size, fs.head = d["fed_off"], d["size"], d["head"]
        fs.head_len = d["head_len"]
        fs.posted_id, fs.posted_exact = d["posted_id"], d["posted_exact"]
        fs.posted_at, fs.touched = d["posted_at"], d["touched"]
        if (os.path.getsize(path) < fs.fed_off
                or _bd_head_fingerprint(path, fs.head_len) != fs.head):
            return None
        start = fs.rec.replay_from(d["rec"])
        if start >= 0:
            with open(path, "rb") as f:
                f.seek(start)
                pos = start
                while pos < fs.fed_off:
                    raw = f.readline()
                    if not raw:
                        break
                    fs.rec.replay(d["rec"], raw, pos)
                    pos += len(raw)
        return fs
    except FileNotFoundError:
        return None
    except Exception as exc:
        _log_error("breakdown state unusable, rebuilding", key=key, error=str(exc))
        return None


def _bd_save_state(state_dir: str, key: str, fs: "_BDFileState") -> None:
    sp = _bd_state_path(state_dir, key)
    try:
        d = {"v": _BD_STATE_VERSION, "key": key, "fed_off": fs.fed_off,
             "size": fs.size, "head": fs.head, "head_len": fs.head_len,
             "posted_id": fs.posted_id,
             "posted_exact": fs.posted_exact, "posted_at": fs.posted_at,
             "touched": fs.touched, "rec": fs.rec.to_state(),
             "cal": fs.cal.to_state()}
        blob = json.dumps(d, separators=(",", ":"))
        if len(blob) > _BD_MAX_STATE_BYTES:
            _log_error("breakdown state too large, dropped", key=key, bytes=len(blob))
            try:
                os.remove(sp)
            except OSError:
                pass
            return
        _bd_atomic_write(sp, blob)
    except Exception as exc:
        _log_error("breakdown state save failed", key=key, error=str(exc))


def _bd_atomic_write(path: str, blob: str) -> None:
    """Write via a unique temp file in the same directory, then rename, so two
    overlapping runs can never interleave bytes in one shared .tmp name."""
    d = os.path.dirname(path)
    os.makedirs(d, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=d, prefix=".tmp-", suffix=".part")
    try:
        with os.fdopen(fd, "w") as f:
            f.write(blob)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.remove(tmp)
        except OSError:
            pass
        raise


def _bd_index_path(state_dir: str) -> str:
    return os.path.join(state_dir, "index.json")


def _bd_load_index(state_dir: str) -> dict:
    """key -> {"sz", "mt" (st_mtime_ns), "pa" (posted_at), "q" (quiet)}. A
    tiny file that lets a quiet transcript be skipped without loading its
    (large) state. Missing/corrupt -> empty, which only costs a load."""
    try:
        with open(_bd_index_path(state_dir)) as f:
            d = json.load(f)
        return d if isinstance(d, dict) else {}
    except Exception:
        return {}


def _bd_save_index(state_dir: str, index: dict) -> None:
    try:
        _bd_atomic_write(_bd_index_path(state_dir), json.dumps(index, separators=(",", ":")))
    except Exception as exc:
        _log_error("breakdown index save failed", error=str(exc))


def _bd_evict_stale(state_dir: str, index: dict, now: float) -> bool:
    """Drop the state of transcripts that are gone or whose own mtime is older
    than the TTL (a state file's mtime says nothing about its transcript), and
    orphan state files nothing indexes that are themselves older than the TTL.
    Mutates index; returns True if it changed."""
    changed = False
    for key in list(index):
        ent = index[key]
        gone = not os.path.exists(key)
        old = now - ent.get("mt", 0) / 1e9 > _BD_STATE_TTL
        if gone or old:
            try:
                os.remove(_bd_state_path(state_dir, key))
            except OSError:
                pass
            del index[key]
            changed = True
    live = {os.path.basename(_bd_state_path(state_dir, k)) for k in index}
    try:
        names = os.listdir(state_dir)
    except OSError:
        return changed
    for n in names:
        if n == "index.json" or n in live:
            continue
        p = os.path.join(state_dir, n)
        try:
            if now - os.path.getmtime(p) > _BD_STATE_TTL:
                os.remove(p)
        except OSError:
            pass
    return changed


# ---------------------------------------------------------------------------
# Brief-directive extraction (focus-less teammate fallback)
# ---------------------------------------------------------------------------
#
# A teammate dispatched by a lead receives a `teammate-message` brief whose
# FIRST instruction is the Teamster-mandated dispatch directive (see
# skel/lib/plugin/skills/bootstrap/SKILL.md §"Write the technical brief"):
#
#     wms_setFocus(entityType="workunit", entityID="<id>", focus="<short what>")
#
# A teammate that does its work but NEVER actually calls wms_setFocus produces a
# focus-less session whose cost would otherwise stay unallocated forever (the
# hub can't read the Mac's transcript). The brief, however, deterministically
# names the entity the teammate WAS told to focus on — a protocol-grounded link,
# not a heuristic guess. We parse that directive from the teammate's own
# transcript head and ship it to the hub as the session's INTENDED focus.
#
# The hub writes it only when the session+agent has no focus interval at all:
# a real wms_setFocus or claim always wins, because hookd opens that interval
# live from the call's injected identity (identity_source='brief_directive'
# never overrides one). The directive's timestamp is the session's
# first-message ts, so the intended focus covers the whole session.

# The directive may appear with single or double quotes, or unquoted, and the
# two fields may be in either order. We match each field independently within
# the brief rather than assuming a fixed call shape, so reformatting the brief
# (line wraps, extra args) does not break extraction.
_DIRECTIVE_ENTITY_TYPE_RE = None
_DIRECTIVE_ENTITY_ID_RE = None
_DIRECTIVE_FOCUS_RE = None


def _directive_res():
    """Lazily compile the brief-directive regexes (py3.6-safe; no module-scope
    typed globals)."""
    global _DIRECTIVE_ENTITY_TYPE_RE, _DIRECTIVE_ENTITY_ID_RE, _DIRECTIVE_FOCUS_RE
    if _DIRECTIVE_ENTITY_TYPE_RE is None:
        import re
        _DIRECTIVE_ENTITY_TYPE_RE = re.compile(
            r"entityType\s*[=:]\s*[\"']?([A-Za-z]+)")
        _DIRECTIVE_ENTITY_ID_RE = re.compile(
            r"entityID\s*[=:]\s*[\"']?([A-Za-z0-9._-]+)")
        _DIRECTIVE_FOCUS_RE = re.compile(
            r"focus\s*[=:]\s*[\"']([^\"']{1,200})[\"']")
    return _DIRECTIVE_ENTITY_TYPE_RE, _DIRECTIVE_ENTITY_ID_RE, _DIRECTIVE_FOCUS_RE


# Per-process memo: file path -> directive event dict, or "" when the head has
# been scanned and holds no usable directive. Mirrors _agentname_cache so the
# daemon does not re-scan known files every poll. A None (absent) entry means
# "not yet scanned"; a "" entry means "scanned, no directive" (cached so we
# stop re-reading briefless sessions).
_directive_cache: dict = {}


def _line_text(line: dict) -> str:
    """Flatten a user/assistant message's content into a single string.

    Content may be a plain string or a list of blocks; we concatenate the text
    of any string blocks. Never raises.
    """
    msg = line.get("message") or {}
    content = msg.get("content")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        parts = []
        for block in content:
            if isinstance(block, dict):
                t = block.get("text")
                if isinstance(t, str):
                    parts.append(t)
            elif isinstance(block, str):
                parts.append(block)
        return "".join(parts)
    return ""


def _extract_brief_directive(path: str, agent_name: str, host: str,
                             username: str) -> dict:
    """Scan a transcript head for a focus-less teammate's brief directive.

    Returns a single 'focus_timeline' event dict carrying the entity the brief
    told the teammate to focus on (with type='brief_directive'), or "" when the
    head holds no parseable directive. The event's timestamp is the session's
    first record timestamp so the intended focus covers the whole session.

    Bounded to _AGENTNAME_SCAN_LIMIT bytes (the brief is the first user message).
    Memoised per path. Never raises.
    """
    cached = _directive_cache.get(path)
    if cached is not None:
        return cached or ""

    result = ""
    try:
        et_re, eid_re, focus_re = _directive_res()
        session_id = ""
        first_ts = ""
        bytes_read = 0
        with open(path, "rb") as f:
            for raw_line in f:
                bytes_read += len(raw_line)
                if bytes_read > _AGENTNAME_SCAN_LIMIT:
                    break
                try:
                    line = json.loads(raw_line)
                except (json.JSONDecodeError, ValueError):
                    continue
                if not isinstance(line, dict):
                    continue
                if not session_id:
                    session_id = line.get("sessionId", "")
                if not first_ts:
                    ts = line.get("timestamp", "")
                    if ts:
                        first_ts = ts
                # The directive lives in the first teammate-message user record.
                if line.get("type") != "user":
                    continue
                text = _line_text(line)
                if "teammate-message" not in text and "setFocus" not in text:
                    continue
                et_m = et_re.search(text)
                eid_m = eid_re.search(text)
                if not et_m or not eid_m:
                    continue
                focus_m = focus_re.search(text)
                line_agent = agent_name
                if not line_agent:
                    at = line.get("agentType", "")
                    if at:
                        line_agent = "@" + at
                result = {
                    "type": "focus_timeline",
                    "directive": True,
                    "session_id": session_id or line.get("sessionId", ""),
                    "host": host,
                    "username": username,
                    "agent_name": line_agent,
                    "entity_type": et_m.group(1),
                    "entity_id": eid_m.group(1),
                    "focus": focus_m.group(1) if focus_m else "",
                    "timestamp": first_ts or line.get("timestamp", ""),
                }
                break
    except Exception:
        result = ""  # unreadable transcript → no directive

    # Cache both hits and clean misses so the daemon stops re-scanning. An
    # exception path leaves result="" but we still cache it: a transcript that
    # raises once will keep raising, and re-scanning it every poll is wasteful.
    _directive_cache[path] = result
    return result


# ---------------------------------------------------------------------------
# Scraper
# ---------------------------------------------------------------------------

class Scraper:
    def __init__(self, *, telemetry_url: str, host: str, username: str,
                 session_glob: str, cursor_path: str, dry_run: bool,
                 data_dir: str):
        self.telemetry_url = telemetry_url
        self.host = host
        self.username = username
        self.session_glob = session_glob
        self.cursor_path = cursor_path
        self.dry_run = dry_run
        self.data_dir = data_dir
        # cursors: {filepath: {"offset": int}}
        self.cursors: dict[str, dict] = {}
        self._http_timeout = 5
        # Derive focus-timeline URL from telemetry URL base.
        base = telemetry_url
        if base.endswith("/telemetry"):
            base = base[:-len("/telemetry")]
        self._focus_url = base + "/focus-timeline"
        self._rates_url = base + "/rates"
        self._context_url = base + "/context"
        self._rates: list | None = None
        self._rates_fetched_at = 0.0
        # Transcript cache directory.
        self._cache_dir = os.path.join(data_dir, "transcript-cache")
        # Killswitch path: touch this file to disable enhanced extraction.
        self._killswitch_path = os.path.join(data_dir, ".no-sweep")
        # Track paths whose brief directive has already been emitted this
        # process lifetime, avoiding redundant POSTs on subsequent polls.
        self._directives_emitted: set = set()
        # Transcript context breakdown (see _bd_pass): files queued by the
        # telemetry pass, state directory, and the per-poll POST circuit
        # breaker.
        self._bd_queue: list = []
        self._bd_state_dir = os.path.join(data_dir, "scraper-breakdown")
        self._bd_enabled = (os.environ.get("TEAMSTER_CONTEXT_BREAKDOWN", "")
                            .lower() not in ("off", "0", "false"))
        self._bd_post_lead = (os.environ.get("TEAMSTER_CONTEXT_BREAKDOWN_LEAD", "")
                              .lower() not in ("off", "0", "false"))
        self._bd_post_failed = False

    # ------------------------------------------------------------------
    # Cursor persistence
    # ------------------------------------------------------------------

    def load_cursors(self) -> None:
        try:
            with open(self.cursor_path) as f:
                data = json.load(f)
            if isinstance(data, dict):
                self.cursors = data
        except FileNotFoundError:
            pass  # normal first run
        except Exception as exc:
            logging.warning("loading cursors failed, starting fresh: %s", exc)

    def save_cursors(self) -> None:
        """Atomic save: write to temp file then os.replace()."""
        tmp = self.cursor_path + ".tmp"
        try:
            os.makedirs(os.path.dirname(self.cursor_path), exist_ok=True)
            with open(tmp, "w") as f:
                json.dump(self.cursors, f)
            os.replace(tmp, self.cursor_path)
        except Exception as exc:
            _log_error("save_cursors failed", error=str(exc))
            logging.error("save_cursors failed: %s", exc)

    # ------------------------------------------------------------------
    # Killswitch
    # ------------------------------------------------------------------

    def _killswitch_active(self) -> bool:
        """Check if the .no-sweep killswitch file exists."""
        return os.path.exists(self._killswitch_path)

    # ------------------------------------------------------------------
    # Transcript cache
    # ------------------------------------------------------------------

    def _cache_transcript(self, path: str) -> None:
        """Copy a transcript file to the local cache directory.

        Uses the session directory name as the cache key. Skips the copy when
        the cache is already at least as fresh as the source (mtime check).
        If the copy fails (permissions, disk full), log and continue.
        """
        try:
            session_dir = os.path.basename(os.path.dirname(path))
            if not session_dir or session_dir == ".":
                session_dir = os.path.basename(path)
            cache_path = os.path.join(self._cache_dir, session_dir + ".jsonl")
            try:
                src_stat = os.stat(path)
                dst_stat = os.stat(cache_path)
                if dst_stat.st_mtime >= src_stat.st_mtime:
                    return
            except OSError:
                pass  # cache doesn't exist yet, proceed with copy
            os.makedirs(self._cache_dir, exist_ok=True)
            shutil.copy2(path, cache_path)
        except Exception as exc:
            _log_error("transcript cache failed", path=path, error=str(exc))
            logging.warning("transcript cache failed path=%s: %s", path, exc)

    def _cached_path_for(self, path: str) -> str | None:
        """Return the cached transcript path if it exists, else None."""
        session_dir = os.path.basename(os.path.dirname(path))
        if not session_dir or session_dir == ".":
            session_dir = os.path.basename(path)
        cache_path = os.path.join(self._cache_dir, session_dir + ".jsonl")
        if os.path.exists(cache_path):
            return cache_path
        return None

    # ------------------------------------------------------------------
    # Poll
    # ------------------------------------------------------------------

    def _refresh_rates(self) -> None:
        """Fetch /rates on first poll and every 10 min; keep the last good table on failure."""
        now = time.monotonic()
        if self._rates_fetched_at and now - self._rates_fetched_at < 600:
            return
        self._rates_fetched_at = now
        fetched = _fetch_rates(self._rates_url, timeout=self._http_timeout)
        if fetched is not None:
            self._rates = fetched

    def poll(self, stop_event=None) -> None:
        self._refresh_rates()
        killswitch = self._killswitch_active()
        if killswitch:
            logging.info("killswitch active (.no-sweep exists), "
                         "skipping enhanced extraction")

        all_focus: list[dict] = []
        self._bd_queue = []
        paths = sorted(glob.glob(self.session_glob))
        seen_cursor_keys = set()

        for path in paths:
            if stop_event is not None and stop_event.is_set():
                break
            seen_cursor_keys.add(path)

            if not killswitch:
                self._cache_transcript(path)

            all_focus.extend(
                self._poll_one(path, path, killswitch, stop_event))

        # Cache recovery: process transcripts whose originals were deleted
        # between scraper polls. Only runs when killswitch is off (caching
        # is an enhanced feature). Check cursor keys we already know about
        # that didn't appear in the glob — the original is gone.
        if not killswitch:
            for cursor_key in list(self.cursors):
                if stop_event is not None and stop_event.is_set():
                    break
                if cursor_key in seen_cursor_keys:
                    continue
                cached = self._cached_path_for(cursor_key)
                if not cached:
                    continue
                logging.warning(
                    "transcript deleted, processing from cache "
                    "path=%s cache=%s", cursor_key, cached)
                all_focus.extend(
                    self._poll_one(cached, cursor_key, killswitch,
                                   stop_event))

        if all_focus:
            self._post_focus_events(all_focus)

        if not self.dry_run:
            self.save_cursors()

        # Telemetry is fully posted and the cursors saved before any
        # breakdown work starts, so it can never delay or fail /telemetry.
        if not killswitch and self._bd_enabled:
            try:
                self._bd_pass(stop_event)
            except Exception as exc:
                _log_error("breakdown pass error", error=str(exc))
                logging.error("breakdown pass error: %s", exc)

    def _poll_one(self, effective_path: str, cursor_key: str,
                  killswitch: bool, stop_event) -> list[dict]:
        """Process a single session transcript and return its brief directive.

        Real wms_setFocus/claim calls are not scraped: hookd opens those focus
        intervals itself from the identity it injects into each WMS call, so a
        scraped copy would only duplicate them, keyed by a sidecar hint.
        """
        focus: list[dict] = []

        agent_name = _agent_name_from_transcript(effective_path)
        # A transcript recovered from the cache (its original is gone) is
        # finished: no breakdown is built or posted for it, since a re-post
        # every poll would keep a dead session's row looking live.
        if effective_path == cursor_key:
            self._bd_queue.append((effective_path, cursor_key, agent_name, ""))
        try:
            self._process_file(effective_path, cursor_key, agent_name)
        except Exception as exc:
            _log_error("process_file error", path=cursor_key,
                       error=str(exc))
            logging.error("process file error path=%s: %s",
                          cursor_key, exc)

        self._process_subagents(effective_path, stop_event)

        if not killswitch:
            if effective_path not in self._directives_emitted:
                try:
                    directive = _extract_brief_directive(
                        effective_path, agent_name, self.host,
                        self.username)
                    if directive:
                        focus.append(directive)
                        self._directives_emitted.add(effective_path)
                except Exception as exc:
                    _log_error("brief_directive error", path=cursor_key,
                               error=str(exc))
                    logging.error("brief directive error path=%s: %s",
                                  cursor_key, exc)

        return focus

    # ------------------------------------------------------------------
    # Subagent walking
    # ------------------------------------------------------------------

    def _process_subagents(self, main_path: str, stop_event=None) -> None:
        """Walk the subagents/ directory next to a main session file and ingest
        each agent-<id>.jsonl with its agent_id and the sidecar agentType hint
        (hookd resolves the name; see _sidecar_agent_hint)."""
        base = main_path[:-6] if main_path.endswith(".jsonl") else main_path
        sub_dir = os.path.join(base, "subagents")
        pattern = os.path.join(sub_dir, "agent-*.jsonl")
        try:
            entries = sorted(glob.glob(pattern))
        except Exception as exc:
            logging.debug("subagent glob error dir=%s: %s", sub_dir, exc)
            return
        for sub in entries:
            if stop_event is not None and stop_event.is_set():
                return
            agent_name = self._sidecar_agent_hint(sub)
            base_name = os.path.basename(sub)
            agent_id = base_name[len("agent-"):-len(".jsonl")]
            self._bd_queue.append((sub, sub, agent_name, agent_id))
            try:
                self._process_file(sub, sub, agent_name, agent_id)
            except Exception as exc:
                _log_error("process_subagent error", path=sub, error=str(exc))
                logging.error("process subagent file error path=%s: %s", sub, exc)

    def _sidecar_agent_hint(self, sub_path: str) -> str:
        """Read the raw agentType from the sibling .meta.json as '@'+agentType,
        or ''. A hint, not the agent's identity: the row also carries the
        agent_id, and hookd's telemetry ingest keys the ledger by the roster
        name registered for it (e.g. a numbered '@Explore-5'), using this hint
        only when the roster has no row for that agent_id."""
        meta_path = (sub_path[:-6] if sub_path.endswith(".jsonl")
                     else sub_path) + ".meta.json"
        try:
            with open(meta_path) as f:
                meta = json.load(f)
        except FileNotFoundError:
            logging.debug("subagent meta missing path=%s", meta_path)
            return ""
        except Exception as exc:
            logging.debug("subagent meta malformed path=%s: %s", meta_path, exc)
            return ""
        agent_type = meta.get("agentType", "")
        if not agent_type:
            return ""
        return "@" + agent_type

    # ------------------------------------------------------------------
    # File processing — faithful port of Go processFile()
    # ------------------------------------------------------------------

    def _process_file(self, path: str, cursor_key: str,
                       agent_name: str, agent_id: str = "") -> None:
        """Ingest one session JSONL file from its current cursor offset.

        path: the file to actually read (may be a cache copy).
        cursor_key: the key to track in self.cursors (always the original path).
        agent_id: "" for a main file; the subagent's id for agent-<id>.jsonl.
        """
        try:
            file_size = os.path.getsize(path)
        except OSError:
            return  # file disappeared between glob and stat

        cursor = self.cursors.setdefault(cursor_key, {"offset": 0})

        # Reset if file was truncated/rotated.
        if file_size < cursor["offset"]:
            cursor["offset"] = 0

        if file_size == cursor["offset"]:
            return

        try:
            f = open(path, "rb")
        except OSError:
            return

        try:
            self._read_file(f, path, agent_name, agent_id, cursor)
        finally:
            f.close()

    def _read_file(self, f, path: str, agent_name: str, agent_id: str,
                   cursor: dict) -> None:
        """Inner read loop — mirrors the Go scanner loop in processFile().

        Cursor safety contract (matches Go exactly):
        - new_offset tracks the byte offset of the end of the last *successfully
          flushed* group.
        - group_start is the byte offset of the start of the *current open* group.
        - On flush success: new_offset = group_start (start of the group just flushed),
          then after advancing past EOF new_offset = pos.
        - On flush / POST failure: stop iterating; cursor.offset = new_offset
          (last safely committed position).
        """
        if cursor["offset"] > 0:
            f.seek(cursor["offset"])

        new_offset = cursor["offset"]
        post_failed = False

        # The lead's own transcript is the only one _configured_model()'s
        # "[1m]" setting can be safely attributed to — a subagent may be
        # dispatched on a different model entirely (see
        # teamster-context-bug.md), so this is scoped to agent_name == ""
        # (main session file) only.
        long_context_base = ""
        if not agent_name:
            cfg_model = _configured_model()
            if cfg_model.endswith(_LONG_CONTEXT_SUFFIX):
                long_context_base = cfg_model[:-len(_LONG_CONTEXT_SUFFIX)]

        cur: dict | None = None   # open group's running max-usage representative
        cur_key: str = ""         # dedup key of the open group
        group_start = cursor["offset"]
        pos = cursor["offset"]    # byte offset of line currently being read

        def flush() -> bool:
            nonlocal cur, new_offset, post_failed
            if cur is None:
                return True
            if not self._emit(cur, agent_name, agent_id):
                post_failed = True
                return False
            cur = None
            new_offset = group_start  # advance past the just-flushed group
            return True

        while True:
            line_start = f.tell()
            raw = f.readline()
            if not raw:
                break  # EOF

            # readline() returns bytes including the newline (or without at EOF).
            # len(raw) gives us the exact byte advance.
            line_len = len(raw)
            pos = line_start + line_len

            raw = raw.rstrip(b"\n\r")
            if not raw:
                # Blank line — flush current group, advance.
                if not flush():
                    break
                new_offset = pos
                continue

            try:
                line = json.loads(raw)
            except Exception as exc:
                logging.debug("skipping malformed line path=%s: %s", path, exc)
                if not flush():
                    break
                new_offset = pos
                continue

            if not isinstance(line, dict):
                if not flush():
                    break
                new_offset = pos
                continue

            if (line.get("type") != "assistant"
                    or not line.get("sessionId")
                    or not line.get("message")):
                if not flush():
                    break
                new_offset = pos
                continue

            msg = line.get("message") or {}
            usage = msg.get("usage") or {}
            if int(usage.get("input_tokens") or 0) + int(usage.get("output_tokens") or 0) == 0:
                if not flush():
                    break
                new_offset = pos
                continue

            u = _usage_from_line(line)
            if long_context_base and u["model"] == long_context_base:
                u["model"] = u["model"] + _LONG_CONTEXT_SUFFIX
            key = u["message_id"]  # == dedupKey(line)

            if cur is not None and key == cur_key:
                _merge_usage(cur, u)  # same request, another content block
                continue

            # New group: flush the previous one, open this.
            if not flush():
                break
            cur = u
            cur_key = key
            group_start = line_start

        # EOF reached cleanly (no scanner error equivalent in Python readline):
        # the trailing group is complete, flush it too.
        if not post_failed:
            if flush():
                new_offset = pos

        cursor["offset"] = new_offset

    # ------------------------------------------------------------------
    # Emit / POST
    # ------------------------------------------------------------------

    def _emit(self, u: dict, agent_name: str, agent_id: str = "") -> bool:
        """Price and send one deduplicated request row. Returns False on POST failure."""
        rate = _resolve_rate(self._rates, u["model"])
        rate_id = 0
        if rate is not None:
            cw_5m = u["cache_write_5m"]
            cw_1h = u["cache_write_1h"]
            if cw_5m + cw_1h < u["cache_write_tokens"]:
                cw_5m += u["cache_write_tokens"] - cw_5m - cw_1h
            try:
                cost_usd = _cost_from_rate(
                    rate, u["input_tokens"], u["output_tokens"],
                    u["cache_read_tokens"], cw_5m, cw_1h)
                rate_id = int(rate.get("id") or 0)
            except (KeyError, TypeError, ValueError) as exc:
                logging.warning("bad rate row id=%s: %s; using embedded table",
                                rate.get("id"), exc)
                rate = None
        if rate is None:
            cost_usd = compute_cost(
                u["model"], u["input_tokens"], u["output_tokens"],
                u["cache_read_tokens"], u["cache_write_tokens"])
            if cost_usd > 0:  # $0 means unknown model or no tokens, not a fallback price
                rate_id = EMBEDDED_FALLBACK_RATE_ID

        if self.dry_run:
            logging.info(
                "dry-run session_id=%s message_id=%s agent_name=%r "
                "agent_id=%r model=%s cost_usd=%.6f total_input=%d",
                u["session_id"], u["message_id"], agent_name, agent_id,
                u["model"], cost_usd, u["total_input"])
            return True

        # Normalize timestamp to RFC3339Nano UTC (matches Go time.RFC3339Nano).
        ts = u.get("timestamp", "")
        if ts:
            try:
                # Claude Code timestamps look like: 2025-09-29T12:34:56.789Z
                # or RFC3339 with offset.  Normalise to UTC RFC3339.
                if ts.endswith("Z"):
                    ts = ts[:-1] + "+00:00"
                dt = datetime.fromisoformat(ts)
                ts = dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f000Z")
            except Exception:
                pass  # leave as-is

        row = {
            "message_id":        u["message_id"],
            "session_id":        u["session_id"],
            "agent_name":        agent_name,
            "agent_id":          agent_id,
            "host":              self.host,
            "username":          self.username,
            "model":             u["model"],
            "input_tokens":      u["input_tokens"],
            "output_tokens":     u["output_tokens"],
            "cache_read_tokens": u["cache_read_tokens"],
            "cache_write_tokens": u["cache_write_tokens"],
            "cache_write_1h":    u["cache_write_1h"],
            "cache_write_5m":    u["cache_write_5m"],
            "n_text":            u["n_text"],
            "n_tool_use":        u["n_tool_use"],
            "n_thinking":        u["n_thinking"],
            "total_input":       u["total_input"],
            "stop_reason":       u["stop_reason"],
            "service_tier":      u["service_tier"],
            "speed":             u["speed"],
            "cost_usd":          cost_usd,
            "timestamp":         ts,
        }

        if rate_id > 0 or rate_id == EMBEDDED_FALLBACK_RATE_ID:
            row["rate_id"] = rate_id

        ok = self._post_telemetry(row)
        if not ok:
            logging.error("telemetry POST failed session_id=%s message_id=%s",
                          u["session_id"], u["message_id"])
        return ok

    def _post_telemetry(self, row: dict) -> bool:
        """POST a single row to the telemetry endpoint. Returns True on 202."""
        try:
            body = json.dumps(row).encode("utf-8")
            req = urllib.request.Request(
                self.telemetry_url, data=body, method="POST",
                headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=self._http_timeout) as resp:
                _ = resp.read()
                if resp.status != 202:
                    _log_error("telemetry POST non-202",
                               status=resp.status,
                               session_id=row.get("session_id"),
                               message_id=row.get("message_id"))
                    return False
            return True
        except urllib.error.HTTPError as exc:
            _log_error("telemetry POST HTTPError",
                       status=exc.code,
                       session_id=row.get("session_id"),
                       message_id=row.get("message_id"),
                       error=str(exc))
            return False
        except Exception as exc:
            _log_error("telemetry POST error",
                       session_id=row.get("session_id"),
                       message_id=row.get("message_id"),
                       error=str(exc))
            return False

    # ------------------------------------------------------------------
    # Transcript context breakdown
    # ------------------------------------------------------------------

    def _bd_pass(self, stop_event=None) -> None:
        """Rebuild each queued transcript's requests incrementally and POST its
        context breakdown to /context (source "transcript"). One wall-clock
        budget (_BD_POLL_BUDGET_SECS) covers parsing, state I/O and POSTs: it is
        checked before every transcript and inside the parse loop, so a poll
        overruns it by at most one transcript's remaining work (a feed slice
        plus one 2 s POST). The remainder resumes next poll from saved state.
        An advisory lock makes an overlapping run (a slow poll still going when
        cron fires again) skip the pass instead of duplicating its work. Never
        raises."""
        lock = self._bd_lock()
        if lock is None:
            logging.info("breakdown pass already running; skipping")
            return
        try:
            self._bd_pass_locked(stop_event)
        finally:
            try:
                _unlock_file(lock)
                lock.close()
            except OSError:
                pass

    def _bd_lock(self):
        """Non-blocking exclusive lock on <state>/.lock (msvcrt on Windows,
        flock elsewhere); None if held. Where no lock primitive exists or the
        lock file can't be opened the pass runs unlocked (atomic writes still
        keep files whole)."""
        if self.dry_run:
            return open(os.devnull)
        try:
            os.makedirs(self._bd_state_dir, exist_ok=True)
            f = open(os.path.join(self._bd_state_dir, ".lock"), "a")
        except OSError:
            return open(os.devnull)
        held = _lock_file(f)
        if held is False:
            f.close()
            return None
        return f

    def _bd_pass_locked(self, stop_event) -> None:
        now = time.time()
        self._bd_post_failed = False
        deadline = time.monotonic() + _BD_POLL_BUDGET_SECS
        index = _bd_load_index(self._bd_state_dir)
        dirty = _bd_evict_stale(self._bd_state_dir, index, now)
        seen = set()
        try:
            for path, key, agent_name, agent_id in self._bd_queue:
                if key in seen:
                    continue
                seen.add(key)
                if stop_event is not None and stop_event.is_set():
                    break
                if time.monotonic() >= deadline:
                    logging.info("breakdown budget spent; resuming next poll")
                    break
                try:
                    if self._bd_file(path, key, agent_name, agent_id,
                                     deadline, now, index):
                        dirty = True
                except Exception as exc:
                    _log_error("breakdown file error", path=key, error=str(exc))
                    logging.error("breakdown file error path=%s: %s", key, exc)
        finally:
            if dirty and not self.dry_run:
                _bd_save_index(self._bd_state_dir, index)

    def _bd_file(self, path: str, key: str, agent_name: str, agent_id: str,
                 deadline: float, now: float, index: dict) -> bool:
        """Process one transcript; returns True if the index changed. A quiet
        transcript (same size+mtime as its last save, fully fed, nothing to
        post and no heartbeat due) is skipped before its state is loaded, and
        state is rewritten only when something changed."""
        try:
            st = os.stat(path)
        except OSError:
            return False
        if not os.path.exists(key):
            return False  # original deleted (queued path is only a cache copy)
        is_lead = not agent_name and not agent_id
        if is_lead and not self._bd_post_lead:
            return False
        active = now - st.st_mtime <= _BD_ACTIVE_SECS
        ent = index.get(key)
        if (ent is not None and ent.get("q") and ent.get("sz") == st.st_size
                and ent.get("mt") == st.st_mtime_ns
                and not (active and ent.get("pa", 0) > 0
                         and now - ent["pa"] >= _BD_HEARTBEAT_SECS)):
            return False
        fs = _bd_load_state(self._bd_state_dir, key, path)
        fresh_state = fs is None
        if fresh_state:
            if now - st.st_mtime > _BD_STATE_TTL:
                return False  # long idle and no state: not worth a cold rebuild
            fs = _BDFileState()
        dirty = fresh_state
        if st.st_size > fs.fed_off:
            self._bd_feed(fs, path, st.st_size, deadline)
            dirty = True
        fs.size = st.st_size
        fs.touched = now
        before = (fs.posted_id, fs.posted_exact, fs.posted_at)
        result = self._bd_maybe_post(fs, agent_name, agent_id, is_lead, active, now)
        if (fs.posted_id, fs.posted_exact, fs.posted_at) != before:
            dirty = True
        if dirty and not self.dry_run:
            fs.head_len = min(fs.fed_off, 1024)
            fs.head = _bd_head_fingerprint(path, fs.head_len)
            _bd_save_state(self._bd_state_dir, key, fs)
        quiet = fs.fed_off >= st.st_size and result != "failed"
        new = {"sz": st.st_size, "mt": st.st_mtime_ns, "pa": fs.posted_at, "q": quiet}
        if index.get(key) == new:
            return False
        index[key] = new
        return True

    def _bd_feed(self, fs: "_BDFileState", path: str, size: int,
                 deadline: float) -> None:
        """Feed complete lines from fed_off to EOF (or until the budget is
        spent), observing every emitted sample in the calibrator."""
        rec, cal = fs.rec, fs.cal
        with open(path, "rb") as f:
            f.seek(fs.fed_off)
            pos = fs.fed_off
            n = 0
            while True:
                raw = f.readline()
                if not raw or not raw.endswith(b"\n"):
                    break  # EOF or a partial line: leave it for next time
                s = rec.feed(raw, pos)
                if s is not None:
                    cal.observe(s)
                pos += len(raw)
                n += 1
                if n % 500 == 0 and time.monotonic() >= deadline:
                    break
            fs.fed_off = pos

    def _bd_maybe_post(self, fs: "_BDFileState", agent_name: str,
                       agent_id: str, is_lead: bool, active: bool,
                       now: float) -> str:
        """Post if due. Returns "posted", "failed" (retry next poll) or
        "none" (nothing due or nothing postable)."""
        rec = fs.rec
        s = rec.latest
        if s is None or not s["trusted"] or fs.cal.diverged():
            return "none"
        if not rec.session_id:
            return "none"
        changed = s["id"] != fs.posted_id or s["exact"] != fs.posted_exact
        heartbeat = active and now - fs.posted_at >= _BD_HEARTBEAT_SECS
        if not (changed or heartbeat):
            return "none"
        if self._bd_post_failed:
            return "failed"  # breaker tripped this poll; due again next poll
        model = s["model"]
        long_context = False
        if is_lead:
            cfg = _configured_model()
            if cfg.endswith(_LONG_CONTEXT_SUFFIX):
                long_context = True
                if model and cfg[:-len(_LONG_CONTEXT_SUFFIX)] == model:
                    model += _LONG_CONTEXT_SUFFIX
        window = _bd_window(model, s["exact"], long_context)
        env = _bd_breakdown(s, fs.cal, window)
        if env is None:
            return "none"
        body = {
            "session_id": rec.session_id,
            "host": self.host,
            "agent_name": agent_name,
            "agent_id": agent_id,
            "source": "transcript",
            "context_window_size": window,
            "total_input_tokens": s["exact"],
            "used_percentage": round(100.0 * s["exact"] / window, 2),
            "model": model,
            "context_breakdown": env,
        }
        if self.dry_run:
            logging.info("dry-run context session_id=%s agent_name=%r "
                         "agent_id=%r request=%s total=%d",
                         rec.session_id, agent_name, agent_id, s["id"], s["exact"])
            return "none"
        if self._post_context(body):
            fs.posted_id, fs.posted_exact, fs.posted_at = s["id"], s["exact"], now
            return "posted"
        return "failed"

    def _post_context(self, body: dict) -> bool:
        """POST one breakdown report to /context (2 s timeout). A failure is
        logged and trips a per-poll breaker so a dead hub costs one timeout,
        not one per transcript. Never raises."""
        try:
            req = urllib.request.Request(
                self._context_url, data=json.dumps(body).encode("utf-8"),
                method="POST", headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=_BD_HTTP_TIMEOUT) as resp:
                raw = resp.read()
                if resp.status != 200:
                    _log_error("context POST non-200", status=resp.status,
                               session_id=body.get("session_id"))
                    return False
            try:
                ack = json.loads(raw) if raw else {}
            except ValueError:
                ack = {}
            if ack.get("status") == "skipped":
                # hookd could not resolve the agent_id yet; retry next poll.
                return False
            if ack.get("breakdown"):
                _log_error("context breakdown dropped by hub",
                           reason=ack.get("breakdown"),
                           session_id=body.get("session_id"))
            return True
        except urllib.error.HTTPError as exc:
            self._bd_post_failed = exc.code >= 500
            _log_error("context POST HTTPError", status=exc.code,
                       session_id=body.get("session_id"), error=str(exc))
            return False
        except Exception as exc:
            self._bd_post_failed = True
            _log_error("context POST error",
                       session_id=body.get("session_id"), error=str(exc))
            return False

    def _post_focus_events(self, events: list[dict]) -> None:
        """Batch-POST focus events to hookd /focus-timeline. Swallows errors."""
        if not events:
            return
        if self.dry_run:
            logging.info("dry-run focus_events count=%d", len(events))
            for ev in events:
                logging.info("  focus%s: session=%s agent=%s entity=%s/%s focus=%s",
                             " (brief_directive)" if ev.get("directive") else "",
                             ev.get("session_id"), ev.get("agent_name"),
                             ev.get("entity_type"), ev.get("entity_id"),
                             ev.get("focus"))
            return
        try:
            body = json.dumps(events).encode("utf-8")
            req = urllib.request.Request(
                self._focus_url, data=body, method="POST",
                headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=self._http_timeout) as resp:
                _ = resp.read()
                if resp.status not in (200, 202):
                    _log_error("focus POST non-2xx",
                               status=resp.status, count=len(events))
            logging.info("posted %d focus events", len(events))
        except urllib.error.HTTPError as exc:
            _log_error("focus POST HTTPError",
                       status=exc.code, count=len(events),
                       error=str(exc))
        except Exception as exc:
            _log_error("focus POST error", count=len(events),
                       error=str(exc))


# ---------------------------------------------------------------------------
# Config helpers
# ---------------------------------------------------------------------------

def _data_dir() -> str:
    """Resolve <basedir>/var with the same logic as config.Load().

    Uses TEAMSTER_BASEDIR or the script's own tree when present, else checks ~/teamster/var and /usr/local/teamster/var; falls back to
    ~/.local/share/teamster for legacy installs. Creates the directory.
    """
    home = os.path.expanduser("~")
    basedir = os.environ.get("TEAMSTER_BASEDIR", "") or _script_tree()
    if basedir:
        d = os.path.join(basedir, "var")
        os.makedirs(d, exist_ok=True)
        return d
    # Walk candidate base dirs (same order as config.go).
    for candidate in (os.path.join(home, "teamster"),
                      "/usr/local/teamster"):
        var_dir = os.path.join(candidate, "var")
        if os.path.isdir(var_dir):
            return var_dir
    # Legacy fallback.
    legacy = os.path.join(home, ".local", "share", "teamster")
    if os.path.isdir(legacy):
        return legacy
    # Create default.
    default = os.path.join(home, "teamster", "var")
    os.makedirs(default, exist_ok=True)
    return default


def _telemetry_url() -> str:
    """Derive telemetry URL from environment (matches Go main())."""
    direct = os.environ.get("TEAMSTER_TELEMETRY_URL", "")
    if direct:
        return direct
    hook_url = (os.environ.get("TEAMSTER_HOOK_SERVER_URL")
                or _remote_str(_remote_config(), "hub_url")
                or "http://localhost:9125/event")
    base = hook_url
    if base.endswith("/event"):
        base = base[:-len("/event")]
    return base + "/telemetry"


# ---------------------------------------------------------------------------
# Signal / daemon helpers
# ---------------------------------------------------------------------------

class _StopEvent:
    """Simple threading-free stop flag."""
    def __init__(self):
        self._set = False

    def set(self):
        self._set = True

    def is_set(self) -> bool:
        return self._set


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def _lock_file(f):
    """Try a non-blocking exclusive lock on open file f. True if acquired,
    False if another process holds it, None if no lock primitive exists."""
    if sys.platform == "win32":
        try:
            import msvcrt
        except ImportError:
            return None
        try:
            f.seek(0)
            msvcrt.locking(f.fileno(), msvcrt.LK_NBLCK, 1)
        except OSError:
            return False
        return True
    try:
        import fcntl
    except ImportError:
        return None
    try:
        fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        return False
    return True


def _unlock_file(f) -> None:
    """Release a lock taken by _lock_file on Windows; closing releases it
    elsewhere. Never raises."""
    if sys.platform != "win32":
        return
    try:
        import msvcrt
        f.seek(0)
        msvcrt.locking(f.fileno(), msvcrt.LK_UNLCK, 1)
    except Exception:
        pass


def _default_session_glob() -> str:
    return os.path.join(_claude_dir(), "projects", "*", "*.jsonl")


def _setup_logging() -> None:
    """Log to stderr; under pythonw (stderr is None) log to var/token-scraper.log."""
    fmt = "%(asctime)s %(levelname)s %(message)s"
    if sys.stderr is not None:
        logging.basicConfig(level=logging.INFO, format=fmt, stream=sys.stderr)
        return
    try:
        log_dir = os.path.join(_basedir(), "var")
        os.makedirs(log_dir, exist_ok=True)
        handler = logging.handlers.RotatingFileHandler(
            os.path.join(log_dir, "token-scraper.log"),
            maxBytes=5 * 1024 * 1024, backupCount=2, encoding="utf-8")
    except Exception:
        handler = logging.NullHandler()
    logging.basicConfig(level=logging.INFO, format=fmt, handlers=[handler])


def main() -> int:
    parser = argparse.ArgumentParser(
        description="token-scraper: ingest Claude Code session JSONL token usage")
    parser.add_argument("--daemon", action="store_true",
                        help="run as continuous poll daemon (default: single poll + exit)")
    parser.add_argument("--version", "-v", action="store_true",
                        help="print version and exit")
    args = parser.parse_args()

    if args.version:
        print(f"token-scraper {__version__}")
        return 0

    _setup_logging()

    # Config from environment.
    poll_interval = 30
    if v := os.environ.get("SCRAPER_POLL_INTERVAL", ""):
        try:
            n = int(v)
            if n > 0:
                poll_interval = n
        except ValueError:
            pass

    # On macOS, Claude Code also uses ~/.claude/projects/ (same path as Linux).
    # If a future macOS Claude Code release moves transcripts under
    # ~/Library/Application Support/, this glob would need a fallback for that path.
    session_glob = _default_session_glob()
    if v := os.environ.get("SCRAPER_SESSION_GLOB", ""):
        session_glob = v

    dry_run = os.environ.get("SCRAPER_DRY_RUN", "") in ("true", "1")

    telemetry_url = _telemetry_url()
    data_dir = _data_dir()
    cursor_path = os.path.join(data_dir, "scraper-cursors.json")

    host = os.environ.get("TEAMSTER_HOST", "") or _remote_str(_remote_config(), "host")
    if not host:
        try:
            host = socket.gethostname().split(".")[0]
        except Exception:
            host = "localhost"

    username = os.environ.get("TEAMSTER_USER", "")
    if not username:
        try:
            import getpass
            username = getpass.getuser()
        except Exception:
            username = ""

    logging.info("token-scraper %s starting daemon=%s poll_interval=%ds "
                 "glob=%s telemetry_url=%s dry_run=%s",
                 __version__, args.daemon, poll_interval,
                 session_glob, telemetry_url, dry_run)

    scraper = Scraper(
        telemetry_url=telemetry_url,
        host=host,
        username=username,
        session_glob=session_glob,
        cursor_path=cursor_path,
        dry_run=dry_run,
        data_dir=data_dir,
    )
    scraper.load_cursors()

    stop = _StopEvent()

    def _handle_signal(signum, frame):
        logging.info("shutting down (signal %d)", signum)
        stop.set()

    signal.signal(signal.SIGINT, _handle_signal)
    signal.signal(signal.SIGTERM, _handle_signal)

    if not args.daemon:
        # Single-poll mode: process new bytes, save cursors, exit 0.
        try:
            scraper.poll(stop_event=stop)
        except Exception as exc:
            _log_error("poll error", error=str(exc))
            logging.error("poll error: %s", exc)
        return 0

    # Daemon mode: poll loop until signal.
    while not stop.is_set():
        try:
            scraper.poll(stop_event=stop)
        except Exception as exc:
            _log_error("poll error", error=str(exc))
            logging.error("poll error: %s", exc)

        # Sleep in small increments so SIGTERM is handled promptly.
        deadline = time.monotonic() + poll_interval
        while not stop.is_set() and time.monotonic() < deadline:
            time.sleep(min(1.0, deadline - time.monotonic()))

    logging.info("token-scraper stopped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
