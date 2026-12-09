#!/usr/bin/env python3
"""Give every model label on the Teamster dashboards the same short name.

Anthropic ids collapse to their family (Fable, Opus, Sonnet, Haiku). GPT ids
follow the same family-level rule, matched by shape so a new model version or a
new gpt-<ver>-<name> id needs no dashboard edit:

  *-codex               -> Codex
  gpt-<ver>-<name>[...] -> <Name>   (gpt-6.2-astra -> Astra)
  gpt-N.N               -> GPT-N.N
  anything else         -> the raw id ('unknown' when empty)

SQL panels get one CASE template (label_sql) wrapped in /*ml:<column>*/ ...
/*/ml*/ markers so reruns refresh it in place. Prometheus panels wrap the
selector in label_replace into a NEW label, ml, and sum by (ml). The raw model
label is left untouched so two raw ids of one family stay distinct series until
the sum (overwriting it makes label_replace emit duplicate labelsets and the
panel errors); PromQL cannot capitalize, so those labels are lowercase. The $model variable keeps filtering on raw ids.

Usage: scripts/dashboard-model-label.py [--check] [DASHBOARD_DIR]
  --check   report panels that need changes, write nothing, exit 1 if any
"""
import glob
import importlib.util
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
DEFAULT_DIR = os.path.join(HERE, "..", "skel", "etc", "grafana", "dashboards")

_spec = importlib.util.spec_from_file_location("dashboard_palette", os.path.join(HERE, "dashboard-palette.py"))
pal = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(pal)

FAMILIES = ["fable", "opus", "sonnet", "haiku"]

# (dashboard file, panel id): every SQL panel that shows a model label.
SQL_PANELS = {
    ("entity-cost-explorer.json", 41),
    ("entity-cost-explorer.json", 42),
    ("fd-cost-explorer.json", 51),
    ("fd-cost-explorer.json", 52),
    ("fd-usage-effectiveness.json", 201),
    ("fd-usage-effectiveness.json", 301),
    ("fd-usage-effectiveness.json", 302),
    ("fd-usage-effectiveness.json", 304),
}
PROM_PANELS = {
    ("claude-code-metrics.json", 15),
    ("claude-code-metrics.json", 17),
    ("claude-code-metrics.json", 27),
    ("codex-metrics.json", 11),
    ("codex-metrics.json", 16),
}


def label_sql(col):
    fam = "\n".join("    WHEN %s LIKE '%%%s%%' THEN '%s'" % (col, f, f.capitalize()) for f in FAMILIES)
    name = "REGEXP_SUBSTR(REGEXP_REPLACE(%s, '^gpt-[0-9.]+-', ''), '^[a-z0-9]+')" % col
    return (
        "CASE\n%s\n"
        "    WHEN %s LIKE '%%-codex' THEN 'Codex'\n"
        "    WHEN %s REGEXP '^gpt-[0-9.]+-[a-z]' THEN CONCAT(UPPER(LEFT(%s, 1)), SUBSTRING(%s, 2))\n"
        "    WHEN %s REGEXP '^gpt-[0-9.]+$' THEN CONCAT('GPT-', SUBSTRING(%s, 5))\n"
        "    ELSE COALESCE(NULLIF(%s, ''), 'unknown')\n  END"
    ) % (fam, col, col, name, name, col, col, col)


def marked(col):
    return "/*ml:%s*/%s/*/ml*/" % (col, label_sql(col))


MARKED_RE = re.compile(r"/\*ml:([\w.]+)\*/.*?/\*/ml\*/", re.S)
LEGACY_CASE_RE = re.compile(r"CASE\s+WHEN (\w+\.model) LIKE '%fable%'.*?END", re.S)


def convert_sql(sql):
    if MARKED_RE.search(sql):
        return MARKED_RE.sub(lambda m: marked(m.group(1)), sql)
    if LEGACY_CASE_RE.search(sql):
        return LEGACY_CASE_RE.sub(lambda m: marked(m.group(1)), sql)
    if "cr.model AS metric" in sql:
        sql = sql.replace("cr.model AS metric", marked("cr.model") + " AS metric")
        sql = re.sub(r"GROUP BY (1, )?cr\.model", lambda m: "GROUP BY %smetric" % (m.group(1) or ""), sql)
        return re.sub(r"ORDER BY 1, cr\.model", "ORDER BY 1, metric", sql)
    old = "SELECT tl2.model FROM token_ledger tl2"
    if old in sql:
        sql = sql.replace(old, "SELECT " + marked("tl2.model") + " FROM token_ledger tl2")
        return sql.replace("GROUP BY tl2.model ORDER BY", "GROUP BY 1 ORDER BY")
    return None


PROM_RULES = [
    ("model", "(.*)", "$1"),
    ("ml", ".*(fable|opus|sonnet|haiku).*", "$1"),
    ("ml", "gpt-.*-codex", "codex"),
    ("ml", "gpt-[0-9.]+-([a-z][a-z0-9]*).*", "$1"),
]
PROM_PREFIX = "label_replace(" * len(PROM_RULES)
PROM_SUFFIX = "".join(', "ml", "%s", "%s", "%s")' % (r, src, rx) for src, rx, r in PROM_RULES)
# Older shapes this generator produced or the dashboards shipped with.
OLD_SUFFIX = "".join(', "model", "%s", "model", "%s")' % (r, rx) for rx, r in [
    (".*(fable|opus|sonnet|haiku).*", "$1"), ("gpt-.*-codex", "codex"),
    ("gpt-[0-9.]+-([a-z][a-z0-9]*).*", "$1")])
OLD_PREFIX = "label_replace(" * 3
PROM_RE = re.compile(r"^sum(?: by \(ml\) )?\((.*?)\)(?: by \(model\))?( \* 3600)?$", re.S)


def convert_prom(expr):
    m = PROM_RE.match(expr)
    if not m:
        return None
    inner = m.group(1)
    if inner.startswith(PROM_PREFIX) and inner.endswith(PROM_SUFFIX):
        inner = inner[len(PROM_PREFIX):-len(PROM_SUFFIX)]
    elif inner.startswith(OLD_PREFIX) and inner.endswith(OLD_SUFFIX):
        inner = inner[len(OLD_PREFIX):-len(OLD_SUFFIX)]
    return "sum by (ml) (%s%s%s)%s" % (PROM_PREFIX, inner, PROM_SUFFIX, m.group(2) or "")


def apply_panel(name, panel, errors):
    key = (name, panel.get("id"))
    changed = False
    if key in SQL_PANELS:
        conv, field = convert_sql, "rawSql"
    elif key in PROM_PANELS:
        conv, field = convert_prom, "expr"
    else:
        return False
    for t in panel.get("targets", []):
        cur = t.get(field)
        if not cur:
            continue
        new = conv(cur)
        if field == "expr" and new is not None and t.get("legendFormat") == "{{model}}":
            t["legendFormat"] = "{{ml}}"
            changed = True
        if new is None:
            if field == "expr" or "model" in cur:
                errors.append("%s panel %s: unrecognised %s shape" % (name, key[1], field))
            continue
        if new != cur:
            t[field] = new
            changed = True
    return changed


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    check = "--check" in sys.argv
    root = args[0] if args else DEFAULT_DIR
    dirty, failed, seen = 0, False, set()
    for path in sorted(glob.glob(os.path.join(root, "*.json"))):
        name = os.path.basename(path)
        if name in pal.SKIP_FILES:
            continue
        with open(path, encoding="utf-8") as fh:
            text = fh.read()
        data = json.loads(text)
        style = pal.detect_style(text, data)
        errors = []
        panels = list(pal.walk(data.get("panels", [])))
        seen.update((name, p.get("id")) for p in panels)
        touched = [p.get("title", "?") for p in panels if apply_panel(name, p, errors)]
        for e in errors:
            print("ERROR " + e, file=sys.stderr)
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
            _, payload = pal.percent_style(text, data)
        else:
            kw, nl = style
            payload = json.dumps(data, **kw) + nl
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(payload)
    for key in sorted((SQL_PANELS | PROM_PANELS) - seen):
        if key not in seen:
            print("ERROR panel %s id %s not found" % key, file=sys.stderr)
            failed = True
    if failed or (check and dirty):
        sys.exit(1)


if __name__ == "__main__":
    main()
