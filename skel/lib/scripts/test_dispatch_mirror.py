#!/usr/bin/env python3
"""The eight-rules.md dispatch-summary block must equal teamster.py's
TEAM_DISPATCH_INSTRUCTION, whitespace-normalised (the markdown is hard-wrapped).

Run with: python3 -I test_dispatch_mirror.py
"""
from __future__ import annotations

import os
import re
import sys
import unittest

_HERE = os.path.dirname(os.path.abspath(__file__))
_RULES = os.path.join(
    _HERE, "..", "plugin", "skills", "bootstrap", "references",
    "dispatch-pack", "eight-rules.md",
)
sys.path.insert(0, os.path.join(_HERE, "..", "hook"))
import teamster  # noqa: E402


def _norm(text):
    return re.sub(r"\s+", " ", text).strip()


def _summary_block():
    with open(_RULES, encoding="utf-8") as f:
        text = f.read()
    m = re.search(
        r"<!-- dispatch-summary:begin -->(.*?)<!-- dispatch-summary:end -->",
        text,
        re.S,
    )
    if not m:
        raise AssertionError("dispatch-summary markers not found in eight-rules.md")
    return m.group(1)


class DispatchMirrorTest(unittest.TestCase):
    def test_block_matches_constant(self):
        self.assertEqual(
            _norm(_summary_block()),
            _norm(teamster.TEAM_DISPATCH_INSTRUCTION),
        )

    def test_can_fail(self):
        self.assertNotEqual(
            _norm(_summary_block() + " drift"),
            _norm(teamster.TEAM_DISPATCH_INSTRUCTION),
        )


if __name__ == "__main__":
    unittest.main()
