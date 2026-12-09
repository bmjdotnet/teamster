#!/usr/bin/env python3
"""Enforce the Claude Code floor for Teamster's mod (the plugin's hooks/ module).

Claude Code before the mod API cannot load the module: 2.1.150 reads hooks/hooks.json
as a classic hook config and logs "Failed to load hooks for teamster". So below the
floor, or when the version cannot be determined, hooks/ is withheld from the plugin
dir (skills and agents are unaffected) and the decision is recorded in a marker file.
The install itself never fails on this: the host cannot fix its Claude Code version
from here, and a loud, recorded "mod unavailable" is the point.

The marker is the state at install time only. It says nothing about a Claude Code
updated or downgraded afterwards; the live truth is whether the mod subscribes.

Exit 0: decided (ok, withheld or no mod shipped). Exit 2: could not decide (bad
usage, unreadable floor file); nothing is withheld, nothing is written.
"""
import argparse
import datetime
import json
import os
import re
import shutil
import subprocess
import sys

VER = re.compile(r"(\d+)\.(\d+)\.(\d+)")


def parse(text):
    m = VER.search(text or "")
    return tuple(int(x) for x in m.groups()) if m else None


def read_floor(path):
    with open(path) as f:
        for line in f:
            line = line.strip()
            if line and not line.startswith("#"):
                v = parse(line)
                if v:
                    return line, v
    raise ValueError("no version in " + path)


def probe(claude_bin):
    try:
        out = subprocess.run([claude_bin, "--version"], capture_output=True, text=True, timeout=20)
        return (out.stdout or "").strip().splitlines()[0] if out.stdout.strip() else ""
    except (OSError, subprocess.SubprocessError):
        return ""


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--plugin-dir", required=True)
    ap.add_argument("--floor-file", required=True)
    ap.add_argument("--marker", required=True)
    ap.add_argument("--claude-bin", default="claude")
    ap.add_argument("--claude-version", help="override the probe (tests)")
    a = ap.parse_args()

    try:
        floor_s, floor = read_floor(a.floor_file)
    except (OSError, ValueError) as e:
        print("ERROR: mod floor undecidable: cannot read floor file %s: %s" % (a.floor_file, e), file=sys.stderr)
        return 2

    raw = a.claude_version if a.claude_version is not None else probe(a.claude_bin)
    have = parse(raw)
    hooks = os.path.join(a.plugin_dir, "hooks")
    shipped = os.path.isdir(hooks)

    if have is not None and have >= floor:
        state, reason = "ok", "claude %s >= floor %s" % (raw, floor_s)
    elif have is None:
        state, reason = "unknown", "claude version not determinable (got %r); floor is %s" % (raw, floor_s)
    else:
        state, reason = "below", "claude %s < floor %s" % (raw, floor_s)

    if not shipped:
        mod = "not-shipped"
    elif state == "ok":
        mod = "shipped"
    else:
        shutil.rmtree(hooks)
        mod = "withheld"

    marker = {
        "claude_version": raw,
        "floor": floor_s,
        "verdict": state,
        "mod": mod,
        "reason": reason,
        "checked_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }
    os.makedirs(os.path.dirname(os.path.abspath(a.marker)), exist_ok=True)
    tmp = a.marker + ".tmp"
    with open(tmp, "w") as f:
        json.dump(marker, f, indent=2)
        f.write("\n")
    os.replace(tmp, a.marker)

    if mod == "withheld":
        print("!" * 72)
        print("  WAKE MOD UNAVAILABLE ON THIS HOST: %s" % reason)
        print("  The Teamster plugin was installed WITHOUT its hooks/ module. Skills and")
        print("  agents work; mailbox wake-up of idle in-process teammates will report")
        print("  unreachable (mod_absent) until Claude Code is updated and Teamster is")
        print("  re-installed here. Update with: claude update")
        print("!" * 72)
    else:
        print("  Wake mod: %s (%s)" % (mod, reason))
    return 0


if __name__ == "__main__":
    sys.exit(main())
