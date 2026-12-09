#!/usr/bin/env python3
"""The Codex solo skill's team-name step must match the roster MCP schema."""
from __future__ import annotations

import os
import re
import unittest

_HERE = os.path.dirname(os.path.abspath(__file__))
_ROOT = os.path.abspath(os.path.join(_HERE, "..", "..", ".."))
SKILL = os.path.join(_ROOT, "skel", "lib", "codex-plugin", "skills", "teamster-solo", "SKILL.md")
ROSTER_GO = os.path.join(_ROOT, "src", "internal", "mcp", "roster", "roster.go")


def _read(path):
    with open(path, encoding="utf-8") as f:
        return f.read()


def _skill_call():
    m = re.search(r"registerPeer\(\n(.*?)\n\)", _read(SKILL), re.DOTALL)
    assert m, "registerPeer call block not found in teamster-solo/SKILL.md"
    return dict(re.findall(r'^\s*(\w+):\s*(.+?),?\s*$', m.group(1), re.MULTILINE))


def _register_peer_schema():
    src = _read(ROSTER_GO)
    block = src[src.index('"name":        "registerPeer"'):]
    block = block[:block.index('"required"') + 200]
    props = set(re.findall(r'"(\w+)":\s+map\[string\]interface\{\}\{"type"', block))
    required = set(re.findall(r'"(\w+)"', re.search(r'"required": \[\]string\{([^}]*)\}', block).group(1)))
    return props, required


class TestCodexTeamStep(unittest.TestCase):
    def test_call_args_match_roster_schema(self):
        props, required = _register_peer_schema()
        args = _skill_call()
        self.assertIn("team_name", props)
        self.assertTrue(required <= set(args), f"missing required args {required - set(args)}")
        self.assertTrue(set(args) <= props, f"unknown args {set(args) - props}")

    def test_lead_shape(self):
        args = _skill_call()
        self.assertEqual(args["agent_name"], '""')
        self.assertEqual(args["runtime"], '"codex"')
        self.assertEqual(args["relationship"], '"lead"')
        self.assertIn("team_name", args)
        self.assertNotIn("session_id", args)

    def test_team_tag_stamped_and_failure_is_non_blocking(self):
        text = _read(SKILL)
        self.assertIn("`team:<team-name>`", text)
        self.assertIn("If the roster server is unavailable", text)
        self.assertIn("getRosterEntry", text)
        self.assertIn("Codex subagents you spawn\n  must not call it", text)


if __name__ == "__main__":
    unittest.main()
