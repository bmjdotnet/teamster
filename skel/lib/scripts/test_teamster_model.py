import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "hook"))
import teamster  # noqa: E402


def _assistant(model):
    return json.dumps({"type": "assistant", "message": {"model": model}})


def _write(path, lines):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write("\n".join(lines) + "\n")


class EventModelTest(unittest.TestCase):
    def test_tool_event_reads_own_transcript(self):
        with tempfile.TemporaryDirectory() as tmp:
            tp = os.path.join(tmp, "s.jsonl")
            _write(tp, [_assistant("claude-sonnet-5-5"), _assistant("<synthetic>"), _assistant("claude-opus-5-5")])
            ev = {"hook_event_name": "PreToolUse", "transcript_path": tp}
            self.assertEqual(teamster._event_model(ev), "claude-opus-5-5")

    def test_subagent_start_reads_child_then_sidecar_never_parent(self):
        with tempfile.TemporaryDirectory() as tmp:
            tp = os.path.join(tmp, "s.jsonl")
            _write(tp, [_assistant("claude-opus-5-5")])
            ev = {"hook_event_name": "SubagentStart", "transcript_path": tp, "agent_id": "a1"}
            self.assertEqual(teamster._event_model(ev), "")
            sub = os.path.join(tmp, "s", "subagents")
            _write(os.path.join(sub, "agent-a1.meta.json"), [json.dumps({"model": "haiku"})])
            self.assertEqual(teamster._event_model(ev), "haiku")
            _write(os.path.join(sub, "agent-a1.jsonl"), [_assistant("claude-haiku-5-5")])
            self.assertEqual(teamster._event_model(ev), "claude-haiku-5-5")

    def test_never_raises(self):
        for ev in ({}, {"transcript_path": "/nonexistent.jsonl"},
                   {"hook_event_name": "SubagentStart", "transcript_path": "/x.jsonl", "agent_id": "../x"}):
            self.assertEqual(teamster._event_model(ev), "")


if __name__ == "__main__":
    unittest.main()
