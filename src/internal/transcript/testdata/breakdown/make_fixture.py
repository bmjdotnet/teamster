#!/usr/bin/env python3
"""Build a sanitised parity fixture from a real Claude Code transcript.

Method (counts and hash resolution survive, text does not):
  * Every string value is replaced character-for-character by 'x', except
    characters JSON-escapes ('"', '\\', control characters, which keep their
    escaped length). Values are kept ONLY at structural positions: the row
    fields this script writes itself (type, subtype, shapeHash, hash, version,
    timestamp, api-request id/base/params/querySource), message role/id/model,
    content-block type/id/tool_use_id/name, shape.tools[].name, and a leading
    whitespace + "<system-reminder>" prefix. Everything nested deeper (tool_use
    input, tool_result content, tool schemas and definitions, system text) is
    filled. claude.ai connector tool names (mcp__claude_ai_*) become a
    same-length "mcp__xxx..." so they still classify as mcp_tools. Code-point length and compact
    json.dumps length are therefore unchanged for every string, so every
    per-category character count equals the original's.
  * Object keys, numbers (including floats) and structure are kept.
  * Hashes are recomputed AFTER sanitising: each tail hash that resolved in the
    original (blob, transcript row, merged assistant rows, merged consecutive
    user rows) is replaced by sha256 of the sanitised message's canonical JSON;
    blob rows get the same new hash; unresolved hashes get an opaque new value.
  * Rows are minimised to what reconstruction reads (user/assistant
    type+message, api-request*, compact_boundary); everything else is dropped.
  * --window A:B keeps only api-requests A..B-1. Request A is rewritten as a
    fresh chain (keep=0, no base) whose tail lists its whole reconstructed
    message chain, with a blob row for each message — a format-valid way to
    start mid-session (e.g. just before a compaction).
  * Image blocks keep type/source.type/media_type; their base64 data becomes a
    synthetic PNG/JPEG header with the original width/height, padded with 'A'
    to the original length (synth_image), so token estimates and lengths are
    unchanged and no pixel data survives.
The fixture is written gzip-compressed (the 'x' filler compresses ~50x).
Expectations: gen_parity.py on the fixture; verify_fixture compares them with
gen_parity.py on the original (must be identical per request).

usage: python3 -I make_fixture.py <in.jsonl> <out.jsonl.gz> [--window A:B]
"""
import base64
import gzip
import hashlib
import json
import os
import struct
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gen_parity  # noqa: E402

PREFIX = "<system-reminder>"
CONNECTOR = "mcp__claude_ai_"
BLOCK_KEEP = {"type", "id", "tool_use_id"}
MESSAGE_KEEP = {"role", "id", "model"}


def fill(s):
    stripped = s.lstrip()
    head = ""
    if stripped.startswith(PREFIX):
        head = s[: len(s) - len(stripped)] + PREFIX
        s = s[len(head):]
    return head + "".join(c if c in '"\\' or ord(c) < 0x20 else "x" for c in s)


def synth_image(data):
    """Replace base64 image data by a synthetic header carrying the original
    dimensions (PNG IHDR or JPEG SOF0, same format as the original), padded
    with 'A' (zero bytes) to the original base64 length. Token estimation only
    reads the header, so counts are unchanged and no pixels survive."""
    raw = gen_parity.decode_prefix(data, gen_parity.IMAGE_HEADER_BUDGET)
    dims = gen_parity.image_dims(raw)
    if not dims:
        return "A" * len(data)
    w, h = dims
    if raw[:2] == b"\xff\xd8":
        head = b"\xff\xd8\xff\xc0\x00\x11\x08" + struct.pack(">HH", h, w) + b"\x03\x01\x22\x00\x02\x11\x01\x03\x11\x01"
    else:
        head = b"\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR" + struct.pack(">II", w, h) + b"\x08\x02\x00\x00\x00"
    head += b"\x00" * (-len(head) % 3)
    enc = base64.b64encode(head).decode()
    return (enc + "A" * (len(data) - len(enc)))[: max(len(data), len(enc))]


def fill_image(v):
    out = {}
    for k, x in v.items():
        if k == "type":
            out[k] = x
        elif k == "source" and isinstance(x, dict):
            src = {}
            for sk, sx in x.items():
                if sk == "data" and isinstance(sx, str) and x.get("type") == "base64":
                    src[sk] = synth_image(sx)
                elif sk in ("type", "media_type"):
                    src[sk] = sx
                else:
                    src[sk] = fill_all(sx)
            out[k] = src
        else:
            out[k] = fill_all(x)
    return out


def fill_all(v):
    """Fill every string value at any depth (keys and numbers kept); image
    blocks keep a synthetic header with their real dimensions."""
    if isinstance(v, dict) and v.get("type") == "image":
        return fill_image(v)
    if isinstance(v, str):
        return fill(v)
    if isinstance(v, list):
        return [fill_all(x) for x in v]
    if isinstance(v, dict):
        return {k: fill_all(x) for k, x in v.items()}
    return v


def tool_name(n):
    """Keep tool names (they classify builtin vs mcp) except claude.ai connector
    names, which become a same-length neutral mcp__ name."""
    if isinstance(n, str) and n.startswith(CONNECTOR):
        return "mcp__" + "x" * (len(n) - 5)
    return n


def S_block(b):
    if not isinstance(b, dict) or b.get("type") == "image":
        return fill_all(b)
    out = {}
    for k, v in b.items():
        if k in BLOCK_KEEP and isinstance(v, str):
            out[k] = v
        elif k == "name" and isinstance(v, str):
            out[k] = tool_name(v)
        else:
            out[k] = fill_all(v)
    return out


def S_content(c):
    if isinstance(c, list):
        return [S_block(b) for b in c]
    return fill_all(c)


def S_message(m):
    out = {}
    for k, v in m.items():
        if k in MESSAGE_KEEP and isinstance(v, str):
            out[k] = v
        elif k == "content":
            out[k] = S_content(v)
        elif k == "usage":
            out[k] = v
        else:
            out[k] = fill_all(v)
    return out


def S_shape(shape):
    out = {}
    for k, v in shape.items():
        if k == "tools" and isinstance(v, list):
            tools = []
            for t in v:
                if isinstance(t, dict):
                    tools.append({tk: (tool_name(tv) if tk == "name" and isinstance(tv, str) else fill_all(tv))
                                  for tk, tv in t.items()})
                else:
                    tools.append(fill_all(t))
            out[k] = tools
        else:
            out[k] = fill_all(v)
    return out


def build(src, window):
    rows, shapes, blobs = gen_parity.load(src)
    newhash = {h: gen_parity.H(S_message(m)) for h, m in blobs.items()}

    def nh(h):
        return newhash.get(h) or hashlib.sha256(("missing:" + h).encode()).hexdigest()

    req_idx = -1
    chains = {}
    out = []
    a, b = window if window else (-1, 1 << 60)
    for r in rows:
        t = r.get("type")
        if t == "api-request":
            req_idx += 1
            base = chains.get(r.get("base"), [])[: r.get("keep", 0)]
            chains[r["id"]] = chain = base + [h for h in r["tail"] if h in blobs]
            if req_idx < a or req_idx >= b:
                continue
            q = dict(r)
            for k in ("sessionId", "agentId", "requestDigest", "cacheControl"):
                q.pop(k, None)
            if req_idx == a and window:
                for h in chain:
                    out.append({"type": "api-request-blob", "hash": nh(h), "message": S_message(blobs[h])})
                q.pop("base", None)
                q["keep"] = 0
                q["tail"] = [nh(h) for h in chain]
            else:
                q["tail"] = [nh(h) for h in r["tail"]]
            out.append(q)
            continue
        if (req_idx < a or req_idx >= b) and t != "api-request-shape":
            # Rows before the window's first request are covered by its
            # rewritten fresh chain; rows after the window are cut.
            continue
        if t == "api-request-shape":
            out.append({"type": t, "shapeHash": r["shapeHash"], "version": r.get("version"),
                        "timestamp": r.get("timestamp"), "shape": S_shape(r["shape"])})
        elif t == "api-request-blob":
            out.append({"type": t, "hash": nh(r["hash"]), "message": S_message(r["message"])})
        elif t in ("user", "assistant") and isinstance(r.get("message"), dict):
            m = r["message"]
            keep = {k: m[k] for k in ("role", "id", "model", "content", "usage") if k in m}
            if "usage" in keep and isinstance(keep["usage"], dict):
                keep["usage"] = {k: v for k, v in keep["usage"].items()
                                 if k in ("input_tokens", "cache_read_input_tokens",
                                          "cache_creation_input_tokens", "output_tokens")}
            out.append({"type": t, "message": S_message(keep)})
        elif t == "system" and r.get("subtype") == "compact_boundary":
            cm = r.get("compactMetadata") or {}
            out.append({"type": "system", "subtype": "compact_boundary",
                        "compactMetadata": {k: cm[k] for k in ("trigger", "preTokens", "postTokens") if k in cm}})
    return out


def main():
    src, dst = sys.argv[1], sys.argv[2]
    window = None
    if "--window" in sys.argv:
        a, b = sys.argv[sys.argv.index("--window") + 1].split(":")
        window = (int(a), int(b))
    rows = build(src, window)
    with gzip.open(dst, "wt", encoding="utf-8", compresslevel=9) as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False, separators=(",", ":")) + "\n")


if __name__ == "__main__":
    main()
