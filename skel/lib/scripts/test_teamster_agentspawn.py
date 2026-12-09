import io
import json
import os
import tempfile
import sys
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "hook"))
import teamster  # noqa: E402

FIXTURE = os.path.join(HERE, "..", "..", "..", "src", "internal", "hook", "testdata",
                       "agentspawn_parity.json")


class AgentSpawnParityTest(unittest.TestCase):
    """Same fixture as src/internal/hook/agentspawn_parity_test.go."""

    def test_fixture(self):
        with open(FIXTURE) as f:
            cases = json.load(f)["cases"]
        for c in cases:
            with self.subTest(c["name"]):
                self.assertEqual(teamster._agent_spawn_outcome(c["resp"]), (c["status"], c["agent_id"]))


class AgentSpawnWiringTest(unittest.TestCase):
    def _run(self, payload):
        captured = {}
        real = teamster._redact_event

        def spy(ev):
            captured.update(ev)
            real(ev)
        with mock.patch.dict(os.environ, {"TEAMSTER_HOOK_SERVER_URL": "", "TEAMSTER_BASEDIR": tempfile.mkdtemp()}), \
                mock.patch.object(teamster, "_remote_config", return_value={}), \
                mock.patch.object(teamster, "_parent_identity", return_value=None), \
                mock.patch.object(teamster.sys, "stdin", io.TextIOWrapper(io.BytesIO(json.dumps(payload).encode("utf-8")), encoding="utf-8")), \
                mock.patch.object(teamster, "_redact_event", spy):
            teamster.main()
        return captured

    def test_fixture_events(self):
        """Same payloads as TestParity_AgentSpawnEvents (Go ProcessEvent)."""
        with open(FIXTURE) as f:
            events = json.load(f)["events"]
        self.assertTrue(events)
        for c in events:
            with self.subTest(c["name"]):
                ev = self._run(dict(c["payload"]))
                got = {k: v for k, v in ev.items() if k.startswith("_agent_spawn_")}
                self.assertEqual(got, c["want"])

    def test_post_agent_forwards_outcome_before_cap(self):
        # The agentId sits past the 1024-char cap applied to tool_response.
        resp = "Async agent launched successfully." + " " * 2000 + "\nagentId: aLate1"
        ev = self._run({"hook_event_name": "PostToolUse", "tool_name": "Agent",
                        "session_id": "s", "tool_response": resp})
        self.assertEqual(ev["_agent_spawn_status"], "async_launched")
        self.assertEqual(ev["_agent_spawn_id"], "aLate1")

    def test_teammate_has_no_id_field(self):
        ev = self._run({"hook_event_name": "PostToolUse", "tool_name": "Agent", "session_id": "s",
                        "tool_response": {"status": "teammate_spawned", "name": "store"}})
        self.assertEqual(ev["_agent_spawn_status"], "teammate_spawned")
        self.assertNotIn("_agent_spawn_id", ev)

    def test_only_post_agent(self):
        for name, tool in (("PreToolUse", "Agent"), ("PostToolUse", "Bash"), ("PostToolUseFailure", "Agent")):
            with self.subTest(name + "/" + tool):
                ev = self._run({"hook_event_name": name, "tool_name": tool, "session_id": "s",
                                "tool_response": {"status": "async_launched", "agentId": "a1"}})
                self.assertNotIn("_agent_spawn_status", ev)
                self.assertNotIn("_agent_spawn_id", ev)


if __name__ == "__main__":
    unittest.main()
