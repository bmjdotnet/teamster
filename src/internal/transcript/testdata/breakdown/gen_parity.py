#!/usr/bin/env python3
"""Reference reconstruction for the Go/Python parity corpus.

This is proto/transcript/reconstruct.py (Phase 1 prototype) with two fixes:
  1. the merged form of consecutive user rows is indexed too (Claude Code sends
     parallel tool results as one user message and omits its blob);
  2. images (top-level and inside tool_result content) and base64 PDF
     documents are estimated in TOKENS from their dimensions / page count
     (Anthropic's documented visual-token formula and resize rule), not as
     characters; a tool_result's chars exclude those blocks. The tier
     (standard vs high-resolution) comes from the api-request's params.model. Expected per-request
`chars`, `exact`, `missing_blobs` and `messages` in parity.json come from this
script; internal/transcript (Go) and the token-scraper.py port must match them
exactly.

usage: python3 -I gen_parity.py <transcript.jsonl> [...]   -> JSON on stdout
       {"<basename>": {"requests": [...]}, ...}
"""
import base64
import collections
import decimal
import gzip
import hashlib
import json
import math
import os
import re
import struct
import sys

NAME = {"reminders/memory": "memory_reminders"}

# --- images / documents (mirror of internal/transcript/breakdown_image.go) ---
# https://platform.claude.com/docs/en/build-with-claude/vision ("Resolution and
# token cost") and .../vision-coordinates (reference resize implementation).
PATCH, STD, HIGH = 28, (1568, 1568), (2576, 4784)
PDF_TOKENS_PER_PAGE = 1568 + 2250
IMAGE_HEADER_BUDGET, PDF_DECODE_BUDGET = 256 << 10, 32 << 20


def patches(n):
    return (n + PATCH - 1) // PATCH


def resized_size(w, h, max_edge, max_tokens):
    def fits(w, h):
        return patches(w) * PATCH <= max_edge and patches(h) * PATCH <= max_edge and patches(w) * patches(h) <= max_tokens
    if w <= 0 or h <= 0 or fits(w, h):
        return w, h
    if h > w:
        rh, rw = resized_size(h, w, max_edge, max_tokens)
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


def image_tokens(w, h, tier):
    rw, rh = resized_size(w, h, *tier)
    return patches(rw) * patches(rh)


B64 = {c: i for i, c in enumerate("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/")}


def b64_stream(data, budget, chunk):
    """Yield decoded chunks (<= chunk bytes) of standard base64, up to budget
    bytes. Mirror of Go b64Stream: '\\n', '\\r', ' ' skipped; complete 4-char
    quanta decoded; '=' finishes the current quantum (2 chars -> 1 byte,
    3 -> 2) and stops; any other non-alphabet character stops."""
    buf, q, total = bytearray(), [], 0

    def emit(bs):
        nonlocal total
        for c in bs:
            if total >= budget:
                return False
            buf.append(c)
            total += 1
        return True

    out = []
    for ch in data:
        if ch in "\n\r ":
            continue
        v = B64.get(ch)
        if v is None:
            if ch == "=":
                if len(q) == 2:
                    emit([(q[0] << 2 | q[1] >> 4) & 0xFF])
                elif len(q) == 3:
                    emit([(q[0] << 2 | q[1] >> 4) & 0xFF, (q[1] << 4 | q[2] >> 2) & 0xFF])
            break
        q.append(v)
        if len(q) == 4:
            ok = emit([(q[0] << 2 | q[1] >> 4) & 0xFF, (q[1] << 4 | q[2] >> 2) & 0xFF, (q[2] << 6 | q[3]) & 0xFF])
            q = []
            while len(buf) >= chunk:
                out.append(bytes(buf[:chunk]))
                del buf[:chunk]
            if out:
                yield from out
                out = []
            if not ok:
                break
    if buf:
        while len(buf) > chunk:
            yield bytes(buf[:chunk])
            del buf[:chunk]
        yield bytes(buf)


def decode_prefix(data, budget):
    return b"".join(b64_stream(data, budget, budget))


MAX_IMAGE_DIM = 1 << 20


def image_dims(b):
    """(w, h) or None; zero or > 1<<20 dimensions count as unreadable."""
    d = raw_image_dims(b)
    if not d or d[0] <= 0 or d[1] <= 0 or d[0] > MAX_IMAGE_DIM or d[1] > MAX_IMAGE_DIM:
        return None
    return d


def raw_image_dims(b):
    if len(b) >= 24 and b[:8] == b"\x89PNG\r\n\x1a\n" and b[12:16] == b"IHDR":
        return struct.unpack(">II", b[16:24])
    if len(b) >= 10 and b[:6] in (b"GIF87a", b"GIF89a"):
        return struct.unpack("<HH", b[6:10])
    if len(b) >= 30 and b[:4] == b"RIFF" and b[8:12] == b"WEBP":
        c = b[12:16]
        if c == b"VP8 " and b[23:26] == b"\x9d\x01\x2a":
            return struct.unpack("<H", b[26:28])[0] & 0x3FFF, struct.unpack("<H", b[28:30])[0] & 0x3FFF
        if c == b"VP8L" and b[20] == 0x2F:
            return 1 + (b[21] | (b[22] & 0x3F) << 8), 1 + ((b[22] >> 6) | b[23] << 2 | (b[24] & 0x0F) << 10)
        if c == b"VP8X":
            return 1 + (b[24] | b[25] << 8 | b[26] << 16), 1 + (b[27] | b[28] << 8 | b[29] << 16)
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


def add_image(b, out):
    src = b.get("source") or {}
    dims = None
    if isinstance(src, dict) and src.get("type") == "base64" and isinstance(src.get("data"), str):
        dims = image_dims(decode_prefix(src["data"], IMAGE_HEADER_BUDGET))
    if not dims:
        out["@img_std"] += STD[1]
        out["@img_high"] += HIGH[1]
        return
    out["@img_std"] += image_tokens(dims[0], dims[1], STD)
    out["@img_high"] += image_tokens(dims[0], dims[1], HIGH)


PDF_PAGE = re.compile(rb"/Type\s*/Page[^s]")
PDF_COUNT = re.compile(rb"/Count\s+(\d+)")
PDF_CHUNK, PDF_CARRY, PDF_MAX_COUNT = 1 << 20, 64, 10000


def pdf_pages(data):
    """max(uncompressed page objects, largest /Count in 1..10000), at least 1;
    streamed in 1 MiB chunks with a 64-byte carry (a match counts only if it
    ends past the carry). Mirror of Go pdfPages."""
    objs, count, carry = 0, 0, b""
    for chunk in b64_stream(data, PDF_DECODE_BUDGET, PDF_CHUNK):
        buf = carry + chunk
        objs += sum(1 for m in PDF_PAGE.finditer(buf) if m.end() > len(carry))
        for m in PDF_COUNT.finditer(buf):
            n = int(m.group(1))
            if count < n <= PDF_MAX_COUNT:
                count = n
        carry = buf[-PDF_CARRY:]
    return max(objs, count, 1)


def add_document(b, out):
    src = b.get("source") or {}
    if not (isinstance(src, dict) and src.get("type") == "base64" and isinstance(src.get("data"), str)):
        return False
    out["@doc"] += pdf_pages(src["data"]) * PDF_TOKENS_PER_PAGE
    return True


def tool_result_chars(c, out):
    if not isinstance(c, list):
        return L(c)
    kept = []
    for e in c:
        t = e.get("type") if isinstance(e, dict) else None
        if t == "image":
            add_image(e, out)
        elif t == "document" and add_document(e, out):
            pass
        else:
            kept.append(e)
    return L(kept)


def high_res_model(model):
    """Claude 4.7 and later are high-resolution. Parsed wherever "claude-" appears
    (Bedrock/Vertex ids too, "@version" stripped); unparseable -> standard."""
    if not isinstance(model, str) or "claude-" not in model:
        return False
    rest = model[model.index("claude-") + len("claude-"):].split("@", 1)[0]
    major, minor = -1, 0
    for part in rest.split("-"):
        m = re.match(r"\d+", part)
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


def L(x):
    return len(x) if isinstance(x, str) else len(json.dumps(x, ensure_ascii=False, separators=(",", ":")))


def H(c):
    return hashlib.sha256(json.dumps(c, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()).hexdigest()


def js_num(x):
    """JavaScript Number.prototype.toString of x (JSON.stringify). Mirror of Go jsNumber."""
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


def canon_js(v):
    if isinstance(v, bool) or v is None or isinstance(v, str):
        return json.dumps(v, ensure_ascii=False)
    if isinstance(v, (int, float)):
        return js_num(v)
    if isinstance(v, list):
        return "[" + ",".join(canon_js(x) for x in v) + "]"
    return "{" + ",".join(json.dumps(k, ensure_ascii=False) + ":" + canon_js(v[k]) for k in sorted(v)) + "}"


def js_differs(v):
    if isinstance(v, bool) or v is None or isinstance(v, str):
        return False
    if isinstance(v, (int, float)):
        return js_num(v) != json.dumps(v)
    if isinstance(v, list):
        return any(js_differs(x) for x in v)
    return any(js_differs(x) for x in v.values())


def index(blobs, m):
    """Register m under its Python canonical hash and, when a number renders
    differently in JS (Claude Code hashes in JS), also under the JS form."""
    blobs.setdefault(H(m), m)
    if js_differs(m):
        blobs.setdefault(hashlib.sha256(canon_js(m).encode()).hexdigest(), m)


def cats_of_message(m):
    role, c = m.get("role"), m.get("content")
    if isinstance(c, str):
        c = [{"type": "text", "text": c}]
    out = collections.Counter()
    for b in c or []:
        t = b.get("type")
        if t == "text":
            txt = b.get("text", "")
            if role == "system":
                out["injected_system"] += L(txt)
            elif role == "user" and txt.lstrip().startswith("<system-reminder>"):
                out["reminders/memory"] += L(txt)
            else:
                out["user_input" if role == "user" else "assistant_text"] += L(txt)
        elif t == "thinking":
            out["thinking"] += L(b.get("thinking", "")) + L(b.get("signature", ""))
        elif t == "redacted_thinking":
            out["thinking"] += L(b.get("data", ""))
        elif t == "tool_use":
            out["tool_calls"] += L(b.get("input", {})) + L(b.get("name", "")) + 40
        elif t == "tool_result":
            out["tool_results"] += tool_result_chars(b.get("content", ""), out)
        elif t == "tool_addition":
            out["tool_additions"] += L(b)
        elif t == "image":
            add_image(b, out)
        elif t == "document" and add_document(b, out):
            pass
        else:
            out["other:" + str(t)] += L(b)
    return out


def load(path):
    rows = []
    opener = gzip.open if path.endswith(".gz") else open
    for line in opener(path, "rt", encoding="utf-8"):
        if line.strip():
            try:
                rows.append(json.loads(line))
            except ValueError:
                pass
    shapes = {r["shapeHash"]: r["shape"] for r in rows if r.get("type") == "api-request-shape"}
    blobs = {r["hash"]: r["message"] for r in rows if r.get("type") == "api-request-blob"}
    byid = collections.OrderedDict()
    run = []  # consecutive user rows' content blocks (the fix)
    for r in rows:
        if r.get("type") in ("user", "assistant") and isinstance(r.get("message"), dict):
            m = r["message"]
            c = m["content"]
            if isinstance(c, str):
                c = [{"type": "text", "text": c}]
            if r["type"] == "assistant":
                run = []
                byid.setdefault(m["id"], {"role": "assistant", "content": []})["content"] += c
            else:
                msg = {"role": "user", "content": m["content"]}
                index(blobs, msg)
                msg2 = {"role": "user", "content": c}
                index(blobs, msg2)
                run = run + c
                if len(run) > len(c):
                    merged = {"role": "user", "content": run}
                    index(blobs, merged)
    for m in byid.values():
        index(blobs, m)
    return rows, shapes, blobs


def requests(path):
    rows, shapes, blobs = load(path)
    msgs_by_req, reqs, last_req = {}, [], None
    for r in rows:
        t = r.get("type")
        if t == "api-request":
            base = msgs_by_req.get(r.get("base"), [])[: r.get("keep", 0)]
            ms = list(base) + [blobs[h] for h in r["tail"] if h in blobs]
            msgs_by_req[r["id"]] = ms
            reqs.append({"id": r["id"], "shape": shapes.get(r["shapeHash"]), "msgs": ms,
                         "missing": sum(1 for h in r["tail"] if h not in blobs), "usage": None,
                         "model": (r.get("params") or {}).get("model")})
            last_req = reqs[-1]
        elif t == "assistant" and last_req is not None:
            u = (r.get("message") or {}).get("usage")
            if u and (u.get("input_tokens", 0) + u.get("cache_read_input_tokens", 0) + u.get("cache_creation_input_tokens", 0)):
                last_req["usage"] = u
    out = []
    for q in reqs:
        if not q["usage"] or not q["shape"]:
            continue
        u = q["usage"]
        exact = u["input_tokens"] + u.get("cache_read_input_tokens", 0) + u.get("cache_creation_input_tokens", 0)
        c = collections.Counter()
        c["system_prompt"] = L(q["shape"]["system"])
        tools = q["shape"]["tools"]
        mcp = sum(L(t) for t in tools if t.get("name", "").startswith("mcp__"))
        c["mcp_tools"] = mcp
        c["builtin_tools"] = L(tools) - mcp
        for m in q["msgs"]:
            c.update(cats_of_message(m))
        chars = collections.Counter()
        tokens = collections.Counter()
        tokens["images"] = c.pop("@img_high" if high_res_model(q["model"]) else "@img_std", 0)
        c.pop("@img_std", None)
        c.pop("@img_high", None)
        tokens["other"] = c.pop("@doc", 0)
        for k, v in c.items():
            k = NAME.get(k, k)
            chars["other" if k.startswith("other:") else k] += v
        req = {"id": q["id"], "exact": exact, "missing_blobs": q["missing"], "messages": len(q["msgs"]),
               "chars": {k: v for k, v in sorted(chars.items()) if v}}
        if any(tokens.values()):
            req["tokens"] = {k: v for k, v in sorted(tokens.items()) if v}
        out.append(req)
    return out


if __name__ == "__main__":
    json.dump({os.path.basename(p): {"requests": requests(p)} for p in sys.argv[1:]},
              sys.stdout, ensure_ascii=False, indent=1, sort_keys=True)
    sys.stdout.write("\n")
