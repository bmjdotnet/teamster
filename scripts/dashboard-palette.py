#!/usr/bin/env python3
"""Pin reserved neutral colors for placeholder series on Teamster dashboards.

Grafana's palette-classic hands out hues by series position, so a bucket such as
"(unallocated)" lands on the same color as a real series (classic includes
reds and greys-adjacent tones). This script adds a by-name fixed-color override
to every multi-series panel whose SQL emits a placeholder label, using greys
that palette-classic never produces. It is idempotent.

Series are never capped or folded into "(other)": every series renders, with
colors repeating only past the palette size. Grafana 13.0.2 palette-classic has
64 colors (18 named hues/shades, then 46 hex colors), verified in the shipped
frontend bundle (function returning the classic palette array). Panels
previously wrapped by the top-N fold are restored to their original SQL.

Usage: scripts/dashboard-palette.py [--check] [DASHBOARD_DIR]
  --check   report panels that need changes, write nothing, exit 1 if any
Exits 1 as well when a non-reserved pinned color is too close to a reserved
one, or a file cannot be rewritten in its existing style.
"""
import glob
import json
import os
import re
import sys

DEFAULT_DIR = os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "..", "skel", "etc", "grafana", "dashboards"
)

SKIP_FILES = {"fleet-view.json"}

SERIES_TYPES = {"timeseries", "piechart", "barchart", "bargauge"}
PALETTE_MODES = {"palette-classic", "palette-classic-by-name"}

TOPN_MARK = "/* palette-topn */"
OTHER = "(other)"

# Pure greys, 15 L* apart (44 / 59 / 75) so the three buckets that appear
# together stay distinguishable. Contrast: (unallocated) 3.1:1 on the dark
# theme (#181b1f) and 5.6:1 on white; (untagged) 7.7:1 on dark, 2.0:1 on white.
# Neutral enough that Grafana's palettes never produce them.
RESERVED = {
    "(unallocated)": "#686868",
    "unallocated": "#686868",
    OTHER: "#8F8F8F",
    "(untagged)": "#B8B8B8",
    "untagged": "#B8B8B8",
    "unattributed": "#B8B8B8",
    "(unstamped)": "#B8B8B8",
    "(no team)": "#B8B8B8",
}
# "Missing tag" placeholders share one grey. No two of them ever appear in the
# same panel; a panel with (unallocated) and (untagged) keeps those distinct.
# Real values that were pinned to a grey and now need a hue of their own.
RECOLOR = {}
# One color per work-type/phase value, chosen for pairwise distance (min dE 15
# including the three reserved greys; 'test' is both a work-type and a phase).
# Applied to the panels below so a value looks the same everywhere and no two
# values on a panel share or nearly share a color.
CURATED = {
    "feature": "#3CB923",
    "bug": "#F02D32",
    "research": "#BE4BDC",
    "docs": "#0096FF",
    "test": "#FAB900",
    "infra": "#FAA073",
    "refactor": "#00DCB4",
    "admin": "#FF7DAF",
    "design": "#DCB4FF",
    "build": "#B9D200",
    "review": "#00D7FF",
    "iterate": "#7D8223",
}
CURATED_PANELS = {
    ("fd-ai-spend-overview.json", 13),
    ("fd-cost-explorer.json", 11),
    ("fd-cost-explorer.json", 31),
    ("fd-outcome-accounting.json", 31),
    ("fd-outcome-accounting.json", 32),
    ("tag-stack-explorer.json", 131),
}
# Grafana's named colors, for comparing them with hex pins.
NAMED = {
    "red": "#F2495C", "dark-red": "#C4162A", "orange": "#FF9830", "yellow": "#FADE2A",
    "green": "#73BF69", "blue": "#5794F2", "purple": "#B877D9",
}
MIN_DELTA_E = 15
# bargauge shows one value per row, so a by-name override there cannot match a
# row label. barchart is different only when a groupingToMatrix transform turns
# the categories into series; a plain single-series barchart is inert.
INERT_WITHOUT_MATRIX = {"barchart", "bargauge"}


def lab(hex_color):
    c = [int(hex_color[i:i + 2], 16) / 255 for i in (1, 3, 5)]
    c = [x / 12.92 if x <= 0.04045 else ((x + 0.055) / 1.055) ** 2.4 for x in c]
    x = (0.4124 * c[0] + 0.3576 * c[1] + 0.1805 * c[2]) / 0.95047
    y = 0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2]
    z = (0.0193 * c[0] + 0.1192 * c[1] + 0.9505 * c[2]) / 1.08883

    def f(t):
        return t ** (1 / 3) if t > 216 / 24389 else (24389 / 27 * t + 16) / 116

    return 116 * f(y) - 16, 500 * (f(x) - f(y)), 200 * (f(y) - f(z))


def delta_e(a, b):
    return sum((p - q) ** 2 for p, q in zip(lab(a), lab(b))) ** 0.5


def has_matrix(panel):
    return any(t.get("id") == "groupingToMatrix" for t in panel.get("transformations", []))


def original_sql(sql):
    if not sql.lstrip().startswith(TOPN_MARK):
        return sql
    return sql.split("WITH pal_q AS (\n", 1)[1].split("\n),\npal_rank AS (", 1)[0]


def emitted_labels(panel):
    sql = " ".join(original_sql(t.get("rawSql", "")) for t in panel.get("targets", []))
    return [name for name in RESERVED if "'" + name + "'" in sql]


def unwrap_topn(panel):
    changed = False
    for t in panel.get("targets", []):
        sql = t.get("rawSql", "")
        new = original_sql(sql)
        if new != sql:
            t["rawSql"] = new
            changed = True
    return changed


def walk(panels):
    for p in panels:
        yield p
        yield from walk(p.get("panels", []))


def want_override(name):
    return {
        "matcher": {"id": "byName", "options": name},
        "properties": [
            {"id": "color", "value": {"fixedColor": RESERVED[name], "mode": "fixed"}}
        ],
    }


current_file = ""


def apply_panel(panel, warnings):
    if panel.get("type") not in SERIES_TYPES:
        return False
    fc = panel.setdefault("fieldConfig", {})
    if fc.get("defaults", {}).get("color", {}).get("mode") not in PALETTE_MODES:
        return False
    overrides = fc.setdefault("overrides", [])
    names = emitted_labels(panel)
    topn = unwrap_topn(panel)
    inert = panel.get("type") in INERT_WITHOUT_MATRIX and not has_matrix(panel)
    changed = topn
    for name in RESERVED:
        for i, o in enumerate(overrides):
            m = o.get("matcher", {})
            if m.get("id") == "byName" and m.get("options") == name:
                if o != want_override(name):
                    overrides[i] = want_override(name)
                    changed = True
                break
        else:
            if name in names and not inert:
                overrides.append(want_override(name))
                changed = True
    curated = (current_file, panel.get("id")) in CURATED_PANELS
    pins = []
    for o in overrides:
        m = o.get("matcher", {})
        if m.get("id") != "byName" or m.get("options") in RESERVED:
            continue
        for prop in o.get("properties", []):
            val = prop.get("value")
            if prop.get("id") != "color" or not isinstance(val, dict) or val.get("mode") != "fixed":
                continue
            want = CURATED.get(m["options"]) if curated else RECOLOR.get(m["options"])
            if want and val.get("fixedColor") != want:
                val["fixedColor"] = want
                changed = True
            col = NAMED.get(val.get("fixedColor"), val.get("fixedColor", ""))
            if col.startswith("#"):
                pins.append((m["options"], col))
    for i, (n1, c1) in enumerate(pins):
        for n2, c2 in pins[i + 1:]:
            if delta_e(c1, c2) < MIN_DELTA_E:
                warnings.append("%s: %s %s is within dE %d of %s %s" % (panel.get("title", "?"), n1, c1, MIN_DELTA_E, n2, c2))
        for rname, rcol in RESERVED.items():
            if delta_e(c1, rcol) < MIN_DELTA_E:
                warnings.append("%s: %s %s is within dE %d of reserved %s %s" % (panel.get("title", "?"), n1, c1, MIN_DELTA_E, rname, rcol))
    return changed


STYLES = [
    dict(indent=2, ensure_ascii=ea, sort_keys=sk)
    for sk in (False, True)
    for ea in (False, True)
]


def percent_style(text, data):
    """Files that escape non-ASCII in some strings and not in others: keep each
    string's original spelling when the escaped literal occurs in the file."""
    out = json.dumps(data, indent=2, ensure_ascii=False)

    def pick(m):
        lit = m.group(0)
        if all(ord(c) < 128 for c in lit):
            return lit
        esc = json.dumps(json.loads(lit), ensure_ascii=True)
        return esc if esc in text else lit

    out = re.sub(r'"(?:[^"\\\n]|\\.)*"', pick, out)
    return out + ("\n" if text.endswith("\n") else "") == text, out + ("\n" if text.endswith("\n") else "")


def detect_style(text, data):
    for kw in STYLES:
        for nl in ("", "\n"):
            if json.dumps(data, **kw) + nl == text:
                return kw, nl
    ok, _ = percent_style(text, data)
    return "mixed" if ok else None


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    check = "--check" in sys.argv
    root = args[0] if args else DEFAULT_DIR
    dirty = 0
    seen = set()
    failed = False
    for path in sorted(glob.glob(os.path.join(root, "*.json"))):
        name = os.path.basename(path)
        if name in SKIP_FILES:
            continue
        with open(path, encoding="utf-8") as fh:
            text = fh.read()
        data = json.loads(text)
        style = detect_style(text, data)
        global current_file
        current_file = name
        warnings = []
        seen.update((name, p.get("id")) for p in walk(data.get("panels", [])))
        touched = [p.get("title", "?") for p in walk(data.get("panels", [])) if apply_panel(p, warnings)]
        for w in warnings:
            print("WARN %s: %s" % (name, w), file=sys.stderr)
            failed = True
        if not touched:
            continue
        dirty += len(touched)
        print("%s: %d panel(s): %s" % (name, len(touched), "; ".join(touched)))
        if check:
            continue
        if style is None:
            print("  ! %s does not round-trip under any known style; not written" % name, file=sys.stderr)
            failed = True
            continue
        if style == "mixed":
            _, payload = percent_style(text, data)
        else:
            kw, nl = style
            payload = json.dumps(data, **kw) + nl
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(payload)
    if failed or (check and dirty):
        sys.exit(1)


if __name__ == "__main__":
    main()
