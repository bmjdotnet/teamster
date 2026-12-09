"""The remote CLAUDE.md protocol block is managed the way the hub's is.

Runs the real lib/installrunner.sh client mode (which stages the hub-rendered
lib/claude-md-block.json and runs remote-setup.sh) twice into a scratch HOME
with claude/codex/crontab/launchctl/pgrep stubbed. The first run must migrate
the legacy block older remote-setup.sh appended into one managed block; the
second must replace a stale block in place with no duplicate. User text
outside the markers must survive both."""
import json
import os
import shutil
import subprocess
import tempfile
import unittest

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
HUB = "127.0.0.1:1"
BEGIN_PREFIX = "<!-- teamster:begin claude-md:"
END = "<!-- teamster:end claude-md -->"

STUB = """#!/bin/sh
echo "$(basename "$0") $*" >> "{root}/calls.log"
case "$(basename "$0") $1" in
  "crontab -") cat > "{root}/crontab.new" && mv "{root}/crontab.new" "{root}/crontab.txt" ;;
  "crontab -l") cat "{root}/crontab.txt" 2>/dev/null ;;
  "codex --strict-config") echo '{{"checks":{{"config.load":{{"status":"ok","summary":"ok"}}}}}}' ;;
  "codex --version"|"claude --version") echo "stub 0.0.0" ;;
esac
exit 0
"""
STUBBED = ("claude", "codex", "crontab", "launchctl", "pgrep")

# What remote-setup.sh appended before the managed block existed.
LEGACY = """
## Activity Reporting

You have three MCP tools from the `activity` server. Use them every turn:

1. **`reportActivity(type, message)`** — call at the start of each turn before
   doing work. Types: thought, reading, writing, executing, planning, reviewing.
   Keep messages under 8 words, imperative.

2. **`setOverallIntent(message)`** — call on your first turn to declare your
   mission. Update when focus shifts fundamentally.

3. **`completeActivity(message)`** — call when you finish a task or turn.

Every turn. No exceptions.

## The Eight Rules of Agent Teams

**I.** Use one persistent team per project — create once, reuse across all tasks.
**II.** Name agents for their domain, not their role (@store, @engine, not @builder).
**III.** Route work by affinity — send tasks to agents that already touched those files.
**IV.** Match the model to the cognitive load (haiku=search, sonnet=implement, opus=review).
**V.** Never kill idle agents — idle means ready, not done.
**VI.** Name entities consistently: @agent, #team, <model>.
**VII.** Let agents talk to each other directly via SendMessage — the lead does not relay.
**VIII.** Verify autonomously (build, test, exercise) before reporting work as done.
"""
USER_BEFORE = "# My own rules\n\nAlways use tabs.\n"
USER_AFTER = "\n## Mine\n\nKeep this paragraph.\n"


class RemoteClaudeMDTest(unittest.TestCase):
    def setUp(self):
        for d in ("/usr/local/bin", "/opt/homebrew/bin"):
            for name in STUBBED:
                if os.path.exists(os.path.join(d, name)):
                    self.skipTest("%s/%s would shadow the stub" % (d, name))
        self.root = tempfile.mkdtemp(prefix="rr-claudemd-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.home = os.path.join(self.root, "home")
        stub = os.path.join(self.root, "stub")
        os.makedirs(os.path.join(self.home, ".claude"))
        os.makedirs(stub)
        for name in STUBBED:
            p = os.path.join(stub, name)
            with open(p, "w") as f:
                f.write(STUB.format(root=self.root))
            os.chmod(p, 0o755)
        self.env = {"HOME": self.home, "SHELL": "/bin/bash",
                    "PATH": stub + ":/usr/local/bin:/usr/bin:/bin", "LANG": "C.UTF-8"}
        self.claude_md = os.path.join(self.home, ".claude", "CLAUDE.md")
        with open(os.path.join(REPO, "skel", "lib", "claude-md-block.json")) as f:
            self.block = json.load(f)["block"]

    def _install(self):
        p = subprocess.run(["bash", os.path.join(REPO, "lib", "installrunner.sh"),
                            "--hookd-mode=external", "--hookd-endpoint=" + HUB],
                           env=self.env, cwd=REPO, capture_output=True, text=True, timeout=600)
        self.assertEqual(p.returncode, 0, p.stdout[-3000:] + p.stderr[-3000:])
        with open(self.claude_md) as f:
            return f.read()

    def test_install_then_update_in_place(self):
        with open(self.claude_md, "w") as f:
            f.write(USER_BEFORE + LEGACY + USER_AFTER)

        first = self._install()
        self.assertEqual(first.count(BEGIN_PREFIX), 1, first)
        self.assertEqual(first.count(END), 1, first)
        self.assertIn(self.block, first)
        self.assertNotIn("Keep messages under 8 words, imperative.\n", first, "legacy block not migrated")
        self.assertNotIn("Use one persistent team per project", first, "legacy block not migrated")
        self.assertTrue(first.startswith(USER_BEFORE), first)
        self.assertIn("## Mine\n\nKeep this paragraph.\n", first)

        start = first.index(BEGIN_PREFIX)
        end = first.index(END) + len(END) + 1
        stale = first[:start] + BEGIN_PREFIX + " old -->\nstale protocol text\n" + END + "\n" + first[end:]
        stale += "\nAppended by me after the first install.\n"
        with open(self.claude_md, "w") as f:
            f.write(stale)

        second = self._install()
        self.assertEqual(second.count(BEGIN_PREFIX), 1, second)
        self.assertEqual(second.count(END), 1, second)
        self.assertIn(self.block, second)
        self.assertNotIn("stale protocol text", second)
        self.assertEqual(second, first + "\nAppended by me after the first install.\n")

        third = self._install()
        self.assertEqual(third, second, "a rerun with a current block must be a no-op")


if __name__ == "__main__":
    unittest.main()
