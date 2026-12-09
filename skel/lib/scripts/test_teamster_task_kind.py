import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "hook"))
import teamster  # noqa: E402


def _sidecar(tmp, agent_id, body):
    transcript = os.path.join(tmp, "sess.jsonl")
    d = os.path.join(tmp, "sess", "subagents")
    os.makedirs(d)
    with open(os.path.join(d, "agent-%s.meta.json" % agent_id), "w") as f:
        f.write(body)
    return transcript


class TaskKindTest(unittest.TestCase):
    def test_reads_task_kind(self):
        with tempfile.TemporaryDirectory() as tmp:
            tp = _sidecar(tmp, "a1", json.dumps({"taskKind": "in_process_teammate"}))
            ev = {"agent_id": "a1", "transcript_path": tp}
            self.assertEqual(teamster._task_kind_from_sidecar(ev), "in_process_teammate")

    def test_never_raises(self):
        with tempfile.TemporaryDirectory() as tmp:
            tp = _sidecar(tmp, "a1", "{not json")
            for ev in (
                {},
                {"agent_id": "a1"},
                {"agent_id": "a1", "transcript_path": tp},
                {"agent_id": "../x", "transcript_path": tp},
                {"agent_id": "missing", "transcript_path": tp},
            ):
                self.assertEqual(teamster._task_kind_from_sidecar(ev), "")


if __name__ == "__main__":
    unittest.main()
