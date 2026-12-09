"""End-to-end check for #6: a client-mode install with --basedir other than
~/teamster must never create ~/teamster, not at install time and not when
the things it schedules (hook client, scrapers, codex hook) later run.

Runs the real lib/installrunner.sh client mode into a scratch HOME with
claude/codex/crontab/launchctl/pgrep stubbed, then executes exactly what the
install registered: the cron lines, the settings.json hook command under its
env block, and the Codex hook command from config.toml."""
import json
import os
import plistlib
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
HUB = "127.0.0.1:1"  # unreachable: every POST fails fast and is logged

STUB = """#!/bin/sh
echo "$(basename "$0") $*" >> "{root}/calls.log"
case "$(basename "$0") $1" in
  "crontab -") cat > "{root}/crontab.new" && mv "{root}/crontab.new" "{root}/crontab.txt" ;;
  "crontab -l") cat "{root}/crontab.txt" 2>/dev/null ;;
  "codex --strict-config") echo '{{"checks":{{"config.load":{{"status":"ok","summary":"ok"}}}}}}' ;;
  "codex --version"|"claude --version") echo "stub ${{STUB_VERSION:-0.0.0}}" ;;
esac
exit 0
"""


STUBBED = ("claude", "codex", "crontab", "launchctl", "pgrep")


class RemoteBasedirTest(unittest.TestCase):
    def setUp(self):
        # remote-setup.sh prepends these dirs to PATH ahead of our stubs, and
        # crontab is per OS user, not per $HOME: a real one found first would
        # write the developer's own crontab (CLAUDE.md pitfall).
        for d in ("/usr/local/bin", "/opt/homebrew/bin"):
            for name in STUBBED:
                if os.path.exists(os.path.join(d, name)):
                    self.skipTest("%s/%s would shadow the stub" % (d, name))

    def _install(self, basedir_arg, seed_settings=None, claude_version="2.1.336"):
        root = tempfile.mkdtemp(prefix="rr-basedir-")
        self.addCleanup(shutil.rmtree, root, True)
        home = os.path.join(root, "home")
        stub = os.path.join(root, "stub")
        os.makedirs(home)
        os.makedirs(stub)
        for name in STUBBED:
            p = os.path.join(stub, name)
            with open(p, "w") as f:
                f.write(STUB.format(root=root))
            os.chmod(p, 0o755)
        env = {"HOME": home, "SHELL": "/bin/bash", "PATH": stub + ":/usr/local/bin:/usr/bin:/bin",
               "LANG": "C.UTF-8"}
        if claude_version:
            env["STUB_VERSION"] = claude_version
        args = ["bash", os.path.join(REPO, "lib", "installrunner.sh"),
                "--hookd-mode=external", "--hookd-endpoint=" + HUB]
        basedir = os.path.join(home, "teamster")
        if basedir_arg:
            basedir = os.path.join(root, "opt", "tc")
            args.append("--basedir=" + basedir)
        if seed_settings:
            os.makedirs(os.path.join(home, ".claude"))
            with open(os.path.join(home, ".claude", "settings.json"), "w") as f:
                json.dump(seed_settings(basedir), f)
        p = subprocess.run(args, env=env, cwd=REPO, capture_output=True, text=True, timeout=600)
        self.assertEqual(p.returncode, 0, p.stdout[-3000:] + p.stderr[-3000:])
        self._last_stdout = p.stdout
        with open(os.path.join(root, "calls.log")) as f:
            self.assertIn("crontab -", f.read(), "cron wiring did not go through the stub")
        return root, home, env, basedir

    def _rerun_setup(self, env, basedir, *extra):
        p = subprocess.run(["bash", os.path.join(REPO, "skel", "lib", "scripts", "remote-setup.sh"),
                            "--server", HUB, "--basedir", basedir, "--python3", sys.executable, *extra],
                           env=env, capture_output=True, text=True, timeout=300)
        self.assertEqual(p.returncode, 0, p.stdout[-2000:] + p.stderr[-2000:])
        return p.stdout

    def _assert_wired_paths_exist(self, root, home, basedir):
        """Every executable the install wired (Claude hooks, both status lines,
        the marketplace dir, each cron line, the Codex hook) must exist under
        basedir: a command pointing at an unstaged script fails silently."""
        with open(os.path.join(home, ".claude", "settings.json")) as f:
            settings = json.load(f)
        wired = set()
        for entries in settings["hooks"].values():
            for entry in entries:
                for h in entry["hooks"]:
                    args = h.get("args", [])
                    if args and args[0].startswith(basedir + "/") and args[0].endswith(".py"):
                        # The command is the interpreter installrunner.sh chose
                        # from its own PATH. It lives outside basedir by design
                        # and need not be the interpreter running this test, so
                        # check its role instead of its path.
                        interp = h["command"]
                        self.assertTrue(os.path.isabs(interp), interp)
                        self.assertTrue(os.access(interp, os.X_OK), "not executable: " + interp)
                        self.assertEqual(subprocess.run([interp, "-c", "import sys"], timeout=30, capture_output=True).returncode, 0, interp)
                    else:
                        wired.add(h["command"])
                    wired.update(args)
        wired.add(settings["statusLine"]["command"])
        wired.add(settings["extraKnownMarketplaces"]["teamster"]["source"]["path"])
        with open(os.path.join(root, "crontab.txt")) as f:
            for line in f.read().splitlines():
                wired.update(t for t in line.split()
                             if t.startswith((basedir + "/bin/", basedir + "/lib/")))
        with open(os.path.join(home, ".codex", "config.toml")) as f:
            wired.update(re.findall(r'(\S+codex-hook\.py)"', f.read()))
        for w in sorted(wired):
            with self.subTest(path=w):
                self.assertTrue(w.startswith(basedir + "/"), w)
                self.assertTrue(os.path.exists(w), "wired but not staged: " + w)
                if not w.endswith((".py", "/lib")):
                    self.assertTrue(os.access(w, os.X_OK), "not executable: " + w)
        # Step 9 wires the subscriber only when it is staged, so its absence
        # here means the staging regressed, not that the check passed.
        self.assertTrue(any(w.endswith("codex-context-subscriber") for w in wired),
                        "codex-context-subscriber never wired (not staged?)")

    def _run_registered(self, root, home, env):
        """Fire everything the install registered, the way cron/Claude/Codex would."""
        with open(os.path.join(root, "crontab.txt")) as f:
            cron = [l for l in f.read().splitlines() if l.strip() and not l.startswith("@reboot")]
        self.assertTrue(any("token-scraper" in l for l in cron), cron)
        self.assertTrue(any("codex-scraper" in l for l in cron), cron)
        for line in cron:
            cmd = line.split(None, 5)[5]
            subprocess.run(["sh", "-c", cmd], env=env, capture_output=True, timeout=120)

        with open(os.path.join(home, ".claude", "settings.json")) as f:
            settings = json.load(f)
        h = settings["hooks"]["PreToolUse"][0]["hooks"][0]
        hook = [h["command"]] + h["args"]
        hook_env = dict(env, **settings["env"])
        subprocess.run(hook, input='{"hook_event_name":"PreToolUse","session_id":"s1"}',
                       env=hook_env, capture_output=True, text=True, timeout=60)

        with open(os.path.join(home, ".codex", "config.toml")) as f:
            toml = f.read()
        cmds = set(re.findall(r'command = "([^"]*codex-hook\.py)"', toml))
        self.assertEqual(len(cmds), 1, toml)
        codex_cmd = cmds.pop()
        subprocess.run(shlex.split(codex_cmd), input='{"hook_event_name":"SessionStart","session_id":"c1"}',
                       env=env, capture_output=True, text=True, timeout=60)
        return cron, hook, codex_cmd

    def test_custom_basedir_never_creates_home_teamster(self):
        root, home, env, basedir = self._install(True)
        self.assertFalse(os.path.exists(os.path.join(home, "teamster")), "created at install time")
        self._assert_wired_paths_exist(root, home, basedir)
        self._run_registered(root, home, env)
        self.assertFalse(os.path.exists(os.path.join(home, "teamster")),
                         "created after the hook client / scrapers / codex hook ran")
        logs = set(os.listdir(os.path.join(basedir, "var")))
        for want in ("hook-errors.log", "scraper-cursors.json", "codex-scraper-cursors.json"):
            self.assertIn(want, logs)

    def test_default_basedir_entries_unchanged(self):
        root, home, env, basedir = self._install(False)
        self._assert_wired_paths_exist(root, home, basedir)
        cron, hook, codex_cmd = self._run_registered(root, home, env)
        self.assertEqual(hook[1:], [os.path.join(home, "teamster", "lib", "hook", "teamster.py")])
        for s in cron + [codex_cmd]:
            self.assertNotIn("TEAMSTER_BASEDIR", s)
        self.assertIn("hook-errors.log", os.listdir(os.path.join(basedir, "var")))


    def test_macos_plists_parse_and_carry_basedir(self):
        """The launchd branch never runs on Linux, so render it with uname
        stubbed to Darwin and parse the three plists with plistlib."""
        root = tempfile.mkdtemp(prefix="rr-basedir-")
        self.addCleanup(shutil.rmtree, root, True)
        home = os.path.join(root, "home")
        stub = os.path.join(root, "stub")
        basedir = os.path.join(root, "opt", "tc")
        os.makedirs(home)
        os.makedirs(stub)
        for name in STUBBED + ("uname",):
            p = os.path.join(stub, name)
            with open(p, "w") as f:
                f.write("#!/bin/sh\necho Darwin\nexit 0\n" if name == "uname" else STUB.format(root=root))
            os.chmod(p, 0o755)
        lib = os.path.join(REPO, "skel", "lib")
        os.makedirs(os.path.join(basedir, "bin"))
        os.makedirs(os.path.join(basedir, "lib", "scripts"))
        shutil.copytree(os.path.join(lib, "plugin"), os.path.join(basedir, "lib", "plugin"))
        shutil.copytree(os.path.join(lib, ".claude-plugin"), os.path.join(basedir, "lib", ".claude-plugin"))
        shutil.copytree(os.path.join(lib, "codex-plugin"), os.path.join(basedir, "lib", "codex-plugin"))
        shutil.copy(os.path.join(lib, "scripts", "remote-codex-setup.py"), os.path.join(basedir, "lib", "scripts"))
        shutil.copy(os.path.join(lib, "scripts", "claude-md-merge.py"), os.path.join(basedir, "lib", "scripts"))
        shutil.copy(os.path.join(lib, "claude-md-block.json"), os.path.join(basedir, "lib"))
        for src, dst in (("token-scraper.py", "token-scraper"), ("codex-scraper.py", "codex-scraper"),
                         ("codex-context-subscriber.py", "codex-context-subscriber")):
            d = os.path.join(basedir, "bin", dst)
            shutil.copy(os.path.join(lib, "scripts", src), d)
            os.chmod(d, 0o755)
        env = {"HOME": home, "SHELL": "/bin/bash", "PATH": stub + ":/usr/local/bin:/usr/bin:/bin",
               "LANG": "C.UTF-8"}
        p = subprocess.run(["bash", os.path.join(lib, "scripts", "remote-setup.sh"), "--server", HUB,
                            "--basedir", basedir, "--python3", "/usr/bin/python3"],
                           env=env, capture_output=True, text=True, timeout=300)
        self.assertEqual(p.returncode, 0, p.stdout[-3000:] + p.stderr[-3000:])
        agents = os.path.join(home, "Library", "LaunchAgents")
        names = sorted(os.listdir(agents))
        self.assertEqual(len(names), 3, names)
        for name in names:
            with open(os.path.join(agents, name), "rb") as f:
                pl = plistlib.load(f)
            self.assertEqual(pl["EnvironmentVariables"]["TEAMSTER_BASEDIR"], basedir, name)
            self.assertTrue(pl["StandardOutPath"].startswith(basedir + "/var/"), name)
        self.assertFalse(os.path.exists(os.path.join(home, "teamster")))

    def test_reinstall_over_the_shell_statusline_rewires_it_and_keeps_the_chain(self):
        """A host installed before the Python statusline has teamster-statusline.sh wired.
        Re-installing must recognise it as ours: rewire both slots to the .py and leave
        the operator's chain variable alone. If it were taken for the operator's own
        command it would be saved as the chain and the new script would chain to the old
        one."""
        chain = "/opt/operator/their-statusline.sh"

        def seed(basedir):
            old = os.path.join(basedir, "lib", "scripts", "teamster-statusline.sh")
            return {"statusLine": {"type": "command", "command": old},
                    "env": {"TEAMSTER_STATUSLINE_CHAIN": chain}}

        root, home, env, basedir = self._install(False, seed_settings=seed)
        with open(os.path.join(home, ".claude", "settings.json")) as f:
            settings = json.load(f)
        want = os.path.join(basedir, "lib", "scripts", "teamster-statusline.py")
        self.assertEqual(settings["statusLine"]["command"], want)
        self.assertEqual(settings["env"]["TEAMSTER_STATUSLINE_CHAIN"], chain,
                         "the old .sh was saved as the operator's chain")
        self.assertTrue(os.access(want, os.X_OK))

    def _settings(self, home):
        with open(os.path.join(home, ".claude", "settings.json")) as f:
            return json.load(f)

    def test_subagent_statusline_is_never_wired_or_touched(self):
        """subagentStatusLine was removed in Claude Code 2.1.323: step 2c is gone, so
        a fresh install writes none and an existing entry (ours or the operator's) is
        left exactly as found, under either mod verdict."""
        own = {"type": "command", "command": "/opt/operator/own.sh"}
        for version in ("2.1.336", "0.0.0"):
            with self.subTest(claude=version):
                root, home, env, basedir = self._install(False, claude_version=version)
                self.assertNotIn("subagentStatusLine", self._settings(home))
                self.assertTrue(self._settings(home)["env"]["TEAMSTER_HOST"])
                root, home, env, basedir = self._install(
                    False, seed_settings=lambda b: {"subagentStatusLine": own,
                                                    "env": {"TEAMSTER_SUBAGENT_STATUSLINE_CHAIN": "/x"}},
                    claude_version=version)
                settings = self._settings(home)
                self.assertEqual(settings["subagentStatusLine"], own)
                self.assertEqual(settings["env"]["TEAMSTER_SUBAGENT_STATUSLINE_CHAIN"], "/x")
        self.assertNotIn("Step 2c", self._last_stdout)

    def _hook_forms(self, home):
        return {ev: [h for e in entries for h in e["hooks"]]
                for ev, entries in self._settings(home)["hooks"].items()}

    def test_hooks_use_string_form_below_the_exec_floor_or_when_version_unreadable(self):
        """A Claude Code older than 2.1.295 may drop args and run the bare interpreter
        on the event JSON, so it gets the string form; so does an unreadable version."""
        for version in ("2.1.294", "2.0.9", "no-digits-here"):
            with self.subTest(claude=version):
                root, home, env, basedir = self._install(False, claude_version=version)
                for ev, hs in self._hook_forms(home).items():
                    self.assertEqual(len(hs), 1, ev)
                    self.assertEqual(hs[0], {"type": "command", "timeout": 10,
                                             "command": os.path.join(basedir, "bin", "teamster")}, ev)

    def test_exec_floor_is_inclusive(self):
        root, home, env, basedir = self._install(False, claude_version="2.1.295")
        self.assertEqual(self._hook_forms(home)["Stop"][0]["onFailure"], "continue")

    def test_hook_form_follows_the_claude_version_in_both_directions(self):
        root, home, env, basedir = self._install(False, claude_version="2.1.336")
        self.assertIn("args", self._hook_forms(home)["Stop"][0])
        self._rerun_setup(dict(env, STUB_VERSION="2.1.200"), basedir)
        hs = self._hook_forms(home)["Stop"]
        self.assertEqual(len(hs), 1)
        self.assertNotIn("args", hs[0])
        self.assertNotIn("onFailure", hs[0])
        self.assertEqual(hs[0]["command"], os.path.join(basedir, "bin", "teamster"))
        self._rerun_setup(dict(env, STUB_VERSION="2.1.336"), basedir)
        hs = self._hook_forms(home)["Stop"]
        self.assertEqual(len(hs), 1)
        self.assertEqual(hs[0]["args"], [os.path.join(basedir, "lib", "hook", "teamster.py")])

    def test_both_legacy_string_forms_collapse_to_one_hook(self):
        def seed(basedir):
            absolute = {"type": "command", "command": os.path.join(basedir, "bin", "teamster"), "timeout": 10}
            tilde = {"type": "command", "command": "~/teamster/bin/teamster", "timeout": 10}
            return {"hooks": {"Stop": [{"matcher": "", "hooks": [tilde]}, {"matcher": "", "hooks": [absolute]}],
                              "PreToolUse": [{"matcher": "", "hooks": [tilde, absolute]}]}}

        root, home, env, basedir = self._install(False, seed_settings=seed)
        forms = self._hook_forms(home)
        self.assertEqual(len(forms["Stop"]), 1)
        self.assertEqual(len(forms["PreToolUse"]), 1)
        self.assertEqual(len(self._settings(home)["hooks"]["Stop"]), 1, "emptied entry was left behind")

    def test_hooks_are_exec_form_and_string_form_upgrades_in_place(self):
        """Hooks spawn the interpreter directly (no shebang, no exec bit). Entries the
        earlier string-form installs wrote (absolute and tilde) are rewritten in place,
        keeping operator hooks and their order, and never duplicated."""
        events = ("UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop",
                  "SubagentStart", "SubagentStop", "TeammateIdle", "TaskCompleted")
        theirs = {"matcher": "Bash", "hooks": [{"type": "command", "command": "/opt/operator/audit.sh"}]}

        def seed(basedir):
            old = os.path.join(basedir, "bin", "teamster")
            return {"hooks": {
                "PreToolUse": [theirs, {"matcher": "", "hooks": [{"type": "command", "command": old, "timeout": 10}]}],
                "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "~/teamster/bin/teamster", "timeout": 10}]}],
            }}

        root, home, env, basedir = self._install(False, seed_settings=seed)
        hooks = self._settings(home)["hooks"]
        want_py = os.path.join(basedir, "lib", "hook", "teamster.py")
        for ev in events:
            ours = [h for e in hooks[ev] for h in e["hooks"] if h["command"] != "/opt/operator/audit.sh"]
            self.assertEqual(len(ours), 1, (ev, hooks[ev]))
            h = ours[0]
            self.assertTrue(os.path.isabs(h["command"]), h)
            self.assertEqual(h["args"], [want_py], ev)
            self.assertEqual((h["type"], h["timeout"], h["onFailure"]), ("command", 10, "continue"), ev)
        self.assertEqual(hooks["PreToolUse"][0], theirs)
        self.assertEqual(len(hooks["PreToolUse"]), 2)
        self.assertTrue(os.path.exists(want_py))

    def test_exec_form_hook_is_idempotent_and_follows_a_new_interpreter(self):
        root, home, env, basedir = self._install(False)
        first = self._settings(home)["hooks"]
        path = os.path.join(home, ".claude", "settings.json")
        data = self._settings(home)
        for entries in data["hooks"].values():
            for e in entries:
                for h in e["hooks"]:
                    h["command"] = "/old/python"
        with open(path, "w") as f:
            json.dump(data, f)
        self._rerun_setup(env, basedir)
        again = self._settings(home)["hooks"]
        self.assertEqual(set(again), set(first))
        for entries in again.values():
            self.assertEqual(len(entries), 1)
            self.assertEqual(entries[0]["hooks"][0]["command"], sys.executable)

    def test_teamster_remote_json_matches_the_contract(self):
        root, home, env, basedir = self._install(True)
        path = os.path.join(basedir, "etc", "teamster-remote.json")
        with open(path, "rb") as f:
            raw = f.read()
        self.assertFalse(raw.startswith(b"\xef\xbb\xbf"))
        self.assertNotIn(b"\r", raw)
        doc = json.loads(raw.decode("utf-8"))
        self.assertEqual(doc["version"], 1)
        self.assertEqual(doc["hub_url"], "http://%s/event" % HUB)
        self.assertEqual(doc["basedir"], basedir)
        self.assertEqual(doc["host"], self._settings(home)["env"]["TEAMSTER_HOST"])
        self.assertEqual(doc["written_by"], "remote-setup")
        self.assertRegex(doc["written_at"], r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$")
        self.assertNotIn("codex_otel_port", doc)
        self.assertFalse([n for n in os.listdir(os.path.dirname(path)) if n.endswith(".tmp")])

    def test_teamster_remote_json_carries_otel_port_when_given(self):
        root, home, env, basedir = self._install(True)
        self._rerun_setup(env, basedir, "--otel-codex-port", "4329")
        with open(os.path.join(basedir, "etc", "teamster-remote.json")) as f:
            self.assertEqual(json.load(f)["codex_otel_port"], 4329)

    def test_teamster_remote_json_is_written_before_codex_wiring(self):
        root, home, env, basedir = self._install(True)
        out = self._last_stdout
        self.assertLess(out.index("Step 1b"), out.index("Step 7"))

    def test_default_basedir_json_and_hooks_resolve_without_home_teamster_env(self):
        root, home, env, basedir = self._install(False)
        with open(os.path.join(basedir, "etc", "teamster-remote.json")) as f:
            self.assertEqual(json.load(f)["basedir"], os.path.join(home, "teamster"))


if __name__ == "__main__":
    unittest.main()
