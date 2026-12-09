"""The statusline posts context fill under the session Claude Code names in
the statusline JSON, never under CLAUDE_CODE_SESSION_ID (stale once a session
continues as another) or ~/.claude/current-session-id (rewritten by every
Claude process on the host). With no session id in the payload it posts
nothing rather than another session's."""
import json
import os
import shutil
import subprocess
import tempfile
import time
import unittest

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "teamster-statusline.sh")

CURL_STUB = """#!/bin/sh
cat >> "{root}/posts.jsonl"
echo >> "{root}/posts.jsonl"
touch "{root}/curl.done"
exit 0
"""


@unittest.skipUnless(shutil.which("jq"), "statusline forwarding needs jq")
class StatuslineSession(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root)
        bindir = os.path.join(self.root, "bin")
        os.makedirs(bindir)
        stub = os.path.join(bindir, "curl")
        with open(stub, "w") as f:
            f.write(CURL_STUB.format(root=self.root))
        os.chmod(stub, 0o755)
        home = os.path.join(self.root, "home")
        os.makedirs(os.path.join(home, ".claude"))
        with open(os.path.join(home, ".claude", "current-session-id"), "w") as f:
            f.write("sess-from-shared-file")
        self.env = {
            "PATH": bindir + os.pathsep + os.environ["PATH"],
            "HOME": home,
            "CLAUDE_CODE_SESSION_ID": "sess-stale-env",
            "TEAMSTER_HOOK_SERVER_URL": "http://127.0.0.1:1/event",
        }

    def run_statusline(self, payload, expect_post=True):
        """Run the statusline and return what the stub curl recorded. The send is
        backgrounded on purpose, so with expect_post the stub's last step, the
        curl.done marker, is what says it has finished writing: the file can be
        non-empty while the stub is still mid-write, and cleanup would race it."""
        subprocess.run(["bash", SCRIPT], input=json.dumps(payload), text=True,
                       env=self.env, capture_output=True, timeout=10)
        if expect_post:
            marker = os.path.join(self.root, "curl.done")
            deadline = time.time() + 10
            while not os.path.exists(marker):
                if time.time() > deadline:
                    self.fail("the stub curl never finished posting (no curl.done within 10 s)")
                time.sleep(0.02)
        path = os.path.join(self.root, "posts.jsonl")
        if not os.path.exists(path):
            return []
        with open(path) as f:
            return [json.loads(l) for l in f if l.strip()]

    def test_posts_under_the_payload_session(self):
        posts = self.run_statusline({"session_id": "sess-own",
                                     "context_window": {"used_percentage": 12}})
        self.assertTrue(posts, "nothing was posted")
        self.assertEqual({p.get("session_id") for p in posts}, {"sess-own"})

    def test_no_payload_session_posts_nothing(self):
        posts = self.run_statusline({"context_window": {"used_percentage": 12}}, expect_post=False)
        time.sleep(0.5)
        path = os.path.join(self.root, "posts.jsonl")
        self.assertFalse(os.path.exists(path) and os.path.getsize(path) > 0,
                         "posted without a payload session id: %r" % posts)


if __name__ == "__main__":
    unittest.main()
