"""An upgrade must leave each installer-owned plugin tree (lib/plugin,
lib/.claude-plugin, lib/codex-plugin) mirroring the repo: files the repo has
dropped are removed, not left next to their replacements. Covers client mode
(lib/installrunner.sh) and install-remote.sh; hub mode is covered in Go
(src/cmd/teamster-install/prune_plugin_test.go)."""
import json
import os
import shutil
import subprocess
import tempfile
import unittest

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
SKEL_LIB = os.path.join(REPO, "skel", "lib")
REFS = os.path.join("plugin", "skills", "bootstrap", "references")
STALE = (
    os.path.join(REFS, "eight-rules.md"),
    os.path.join(REFS, "rubrics.md"),
    os.path.join("plugin", "skills", "init", "SKILL.md"),
    os.path.join(".claude-plugin", "old-marketplace.json"),
    os.path.join("codex-plugin", "skills", "retired", "SKILL.md"),
)
# The client-mode install runs mod-floor.py, which withholds plugin/hooks/ when
# `claude --version` is below this floor, so the stub reports exactly the floor
# and the staged plugin must mirror the repo with hooks/ included.
with open(os.path.join(SKEL_LIB, "claude-mod-floor")) as _f:
    MOD_FLOOR = _f.read().strip()
REAL = (
    os.path.join(REFS, "dispatch-pack", "eight-rules.md"),
    os.path.join("plugin", ".claude-plugin", "plugin.json"),
    os.path.join(".claude-plugin", "marketplace.json"),
    os.path.join("codex-plugin", "agents-protocol.md"),
)

LOGGING_STUB = """#!/bin/sh
echo "$(basename "$0") $*" >> "{root}/calls.log"
case "$(basename "$0") $1" in
  "crontab -") cat > "{root}/crontab.new" && mv "{root}/crontab.new" "{root}/crontab.txt" ;;
  "crontab -l") cat "{root}/crontab.txt" 2>/dev/null ;;
  "codex --strict-config") echo '{{"checks":{{"config.load":{{"status":"ok","summary":"ok"}}}}}}' ;;
  "codex --version") echo "stub 0.0.0" ;;
  "claude --version") echo "{claude_version} (Claude Code)" ;;
esac
exit 0
"""

# Runs the commands that touch the remote filesystem locally under $HOME;
# answers everything else (probes, remote-setup, verify) with success.
SSH_STUB = """#!/bin/bash
while [[ "$1" == -o ]]; do shift 2; done
shift
cmd="$*"
case "$cmd" in
  *teamster-remote.tar.gz*|*"rm -rf ~/teamster"*|*"cat > ~/teamster/VERSION"*)
    cd "$HOME" && exec bash -c "$cmd" ;;
  *"command -v python3"*) cat >/dev/null; echo /usr/bin/python3; echo /usr/bin/claude ;;
  *) cat >/dev/null ;;
esac
exit 0
"""

SCP_STUB = """#!/bin/bash
while [[ "$1" == -o ]]; do shift 2; done
dst="$2"; rel="${dst#*:}"; rel="${rel#\\~/}"
cp "$1" "$HOME/$rel"
"""


def _plant(lib):
    for rel in STALE:
        p = os.path.join(lib, rel)
        os.makedirs(os.path.dirname(p), exist_ok=True)
        with open(p, "w") as f:
            f.write("stale\n")


class PluginPruneTest(unittest.TestCase):
    def setUp(self):
        for rel in STALE:
            self.assertFalse(os.path.exists(os.path.join(SKEL_LIB, rel)),
                             "repo now ships %s; pick another stale name" % rel)
        self.root = tempfile.mkdtemp(prefix="plugin-prune-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.home = os.path.join(self.root, "home")
        self.stub = os.path.join(self.root, "stub")
        os.makedirs(self.home)
        os.makedirs(self.stub)
        self.env = {"HOME": self.home, "SHELL": "/bin/bash", "LANG": "C.UTF-8",
                    "PATH": self.stub + ":/usr/local/bin:/usr/bin:/bin"}

    def _stub(self, name, body):
        p = os.path.join(self.stub, name)
        with open(p, "w") as f:
            f.write(body)
        os.chmod(p, 0o755)

    def _assert_mirrors(self, lib):
        for rel in STALE:
            self.assertFalse(os.path.exists(os.path.join(lib, rel)), "stale file survived: " + rel)
        self.assertFalse(os.path.exists(os.path.join(lib, "plugin", "skills", "init")))
        for rel in REAL:
            self.assertTrue(os.path.isfile(os.path.join(lib, rel)), "shipped file missing: " + rel)
        for tree in ("plugin", ".claude-plugin", "codex-plugin"):
            p = subprocess.run(["diff", "-r", os.path.join(SKEL_LIB, tree), os.path.join(lib, tree)],
                               capture_output=True, text=True)
            self.assertEqual(p.returncode, 0, p.stdout[-2000:])
        leftovers = [n for n in os.listdir(lib) if ".new." in n or ".old." in n]
        self.assertEqual(leftovers, [])

    def test_client_mode_upgrade_prunes_stale_plugin_files(self):
        for d in ("/usr/local/bin", "/opt/homebrew/bin"):
            for name in ("claude", "codex", "crontab", "launchctl", "pgrep"):
                if os.path.exists(os.path.join(d, name)):
                    self.skipTest("%s/%s would shadow the stub" % (d, name))
        for name in ("claude", "codex", "crontab", "launchctl", "pgrep"):
            self._stub(name, LOGGING_STUB.format(root=self.root, claude_version=MOD_FLOOR))
        basedir = os.path.join(self.root, "opt", "tc")
        lib = os.path.join(basedir, "lib")
        args = ["bash", os.path.join(REPO, "lib", "installrunner.sh"),
                "--hookd-mode=external", "--hookd-endpoint=127.0.0.1:1", "--basedir=" + basedir]
        for attempt in ("fresh", "upgrade"):
            if attempt == "upgrade":
                _plant(lib)
            p = subprocess.run(args, env=self.env, cwd=REPO, capture_output=True, text=True, timeout=600)
            self.assertEqual(p.returncode, 0, p.stdout[-3000:] + p.stderr[-3000:])
        with open(os.path.join(lib, "mod-status.json")) as f:
            self.assertEqual(json.load(f)["mod"], "shipped")
        self._assert_mirrors(lib)

    def test_install_remote_upgrade_prunes_stale_plugin_files(self):
        self._stub("ssh", SSH_STUB)
        self._stub("scp", SCP_STUB)
        lib = os.path.join(self.home, "teamster", "lib")
        env = dict(self.env, TEAMSTER_BASEDIR=os.path.join(REPO, "skel"))
        args = ["bash", os.path.join(SKEL_LIB, "scripts", "install-remote.sh"),
                "user@remote", "--server", "127.0.0.1:1"]
        for attempt in ("fresh", "upgrade"):
            if attempt == "upgrade":
                _plant(lib)
                keep = os.path.join(self.home, "teamster", "var", "keep.log")
                os.makedirs(os.path.dirname(keep))
                open(keep, "w").close()
            p = subprocess.run(args, env=env, cwd=REPO, stdin=subprocess.DEVNULL,
                               capture_output=True, text=True, timeout=300)
            self.assertEqual(p.returncode, 0, p.stdout[-3000:] + p.stderr[-3000:])
        self._assert_mirrors(lib)
        self.assertTrue(os.path.exists(keep), "remote install touched state outside the plugin trees")
        self.assertEqual([n for n in os.listdir(self.home) if n.startswith(".teamster-remote-xfer")], [])


if __name__ == "__main__":
    unittest.main()
