"""install-remote.sh: Windows target (OS detection, tar.exe staging, remote-setup.py
hand-off, --emit-bundle) and proof that the POSIX path is unchanged.

ssh and scp are replaced by recording stubs; nothing here contacts a host. What
this cannot show: how a real Windows sshd quotes the command strings (the facts
in probe-results/FINDINGS-AUTO.md are what the strings are designed for)."""
import hashlib
import json
import os
import shutil
import subprocess
import tarfile
import tempfile
import unittest
import zipfile

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", "..", ".."))
SKEL = os.path.join(REPO, "skel")
SCRIPT = os.path.join(HERE, "install-remote.sh")
BASELINE = os.path.join(REPO, "scripts", "testdata", "install-remote.b217ea0.sh")
BASELINE_HELP = (
    "\nThe POSIX path of install-remote.sh no longer matches the frozen baseline "
    "scripts/testdata/install-remote.b217ea0.sh. If that change is intentional, refresh "
    "the baseline (copy the new script over it) in the same commit and state the reason "
    "in the commit message; otherwise the edit has altered POSIX behaviour.")

WINDOWS_EXTRAS = ("remote-setup.py", "remote-claude-setup.py", "win_tasks.py",
                  "codex-rollout-context.py", "token-scraper.py", "codex-scraper.py")

# Behaves like a Windows host whose default shell is cmd: `true` is not a command.
SSH_STUB = r"""#!/bin/bash
while [[ "$1" == -o ]]; do shift 2; done
shift
cmd="$*"
{ printf 'ssh %s\n' "$cmd"; } >> "$CALLS"
stdin=$(cat)
[[ -n "$stdin" ]] && printf 'stdin %s\n' "$stdin" | tr '\n' '|' >> "$CALLS" && echo >> "$CALLS"
if [[ "$MODE" == "down" ]]; then echo "Permission denied (publickey)." >&2; exit 255; fi
case "$MODE:$cmd" in
  windows:"cmd.exe /c ver") printf '\r\nMicrosoft Windows [Version 10.0.26100.1]\r\n' ;;
  windows:true) exit 1 ;;
  posix:"cmd.exe /c ver") echo "bash: cmd.exe: command not found" >&2; exit 127 ;;
  windows:py\ -3\ -X\ utf8\ -c*sys.executable*) [[ -n "$PROBE_STDERR" ]] && echo "$PROBE_STDERR" >&2; printf '%s\r\n' "$PY_EXE" "$PY_MAJOR" "$PY_MINOR" 'C:\Users\bj' ;;
  windows:"where.exe claude") printf 'C:\\Users\\bj\\.local\\bin\\claude.exe\r\n' ;;
  windows:py\ -3\ *remote-setup.py*) echo "remote-setup ok"; exit "${SETUP_RC:-0}" ;;
  windows:*) exit 0 ;;
  posix:*"command -v python3"*) echo /usr/bin/python3; echo /usr/bin/claude ;;
  posix:*) exit 0 ;;
esac
exit 0
"""

SCP_STUB = r"""#!/bin/bash
while [[ "$1" == -o ]]; do shift 2; done
printf 'scp %s -> %s\n' "$1" "$2" >> "$CALLS"
case "$1" in *teamster-remote.tar.gz) cp "$1" "$SHIPPED" ;; esac
exit 0
"""


def _sha(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def _members(tar_path):
    with tarfile.open(tar_path) as t:
        out = {}
        for m in t.getmembers():
            if m.isfile():
                out[m.name] = hashlib.sha256(t.extractfile(m).read()).hexdigest()
        return out


class _Base(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="ir-win-", dir=os.environ.get("TEAMSTER_TEST_TMP"))
        self.addCleanup(shutil.rmtree, self.root, True)
        self.bin = os.path.join(self.root, "bin")
        os.makedirs(self.bin)
        for name, body in (("ssh", SSH_STUB), ("scp", SCP_STUB)):
            p = os.path.join(self.bin, name)
            with open(p, "w") as f:
                f.write(body)
            os.chmod(p, 0o755)
        self.calls = os.path.join(self.root, "calls.log")
        self.shipped = os.path.join(self.root, "shipped.tar.gz")
        self.home = os.path.join(self.root, "home")
        os.makedirs(self.home)
        self.basedir = os.path.join(self.root, "hub")
        shutil.copytree(os.path.join(SKEL, "lib"), os.path.join(self.basedir, "lib"))
        scripts = os.path.join(self.basedir, "lib", "scripts")
        for name in WINDOWS_EXTRAS:
            p = os.path.join(scripts, name)
            if not os.path.exists(p):
                with open(p, "w") as f:
                    f.write("# placeholder\n")
        with open(os.path.join(self.basedir, "VERSION"), "w") as f:
            f.write("9.9.9\n")
        self.env = dict(
            os.environ, HOME=self.home, PATH=self.bin + os.pathsep + os.environ["PATH"],
            TEAMSTER_BASEDIR=self.basedir, CALLS=self.calls, SHIPPED=self.shipped, MODE="windows",
            PY_EXE=r"C:\Users\bj\AppData\Local\Programs\Python\Python313\python.exe",
            PY_MAJOR="3", PY_MINOR="13", TEAMSTER_HOOK_SERVER_URL="http://127.0.0.1:9/dead")

    def run_script(self, args, script=SCRIPT, **env):
        e = dict(self.env, **env)
        return subprocess.run(["bash", script] + args, env=e, cwd=self.root,
                              stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=300)

    def call_lines(self):
        if not os.path.exists(self.calls):
            return []
        with open(self.calls) as f:
            return f.read().splitlines()


class WindowsInstallTest(_Base):
    def test_auto_detects_windows_after_posix_preflight_fails(self):
        p = self.run_script(["bj@win", "--server", "hub:9125"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        calls = self.call_lines()
        self.assertEqual(calls[0], "ssh true")
        self.assertEqual(calls[1], "ssh cmd.exe /c ver")
        self.assertFalse([c for c in calls if "bash -lc" in c or "zsh -lc" in c], calls)
        self.assertIn("Target OS: windows", p.stdout)

    def test_ship_extract_and_setup_commands(self):
        p = self.run_script(["bj@win", "--server", "hub:9125", "--codex-mode", "none"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        calls = self.call_lines()
        stage = r"C:\Users\bj\.teamster-stage"
        self.assertTrue(any(c.startswith("scp ") and c.endswith("bj@win:teamster-remote.tar.gz") for c in calls))
        self.assertIn(r'ssh tar.exe -xzf "C:\Users\bj\teamster-remote.tar.gz" -C "%s"' % stage, calls)
        setup = [c for c in calls if "remote-setup.py" in c]
        self.assertEqual(setup, [
            r'ssh py -3 "%s\teamster\lib\scripts\remote-setup.py" --stage "%s\teamster" '
            r'--config "%s\setup-config.json"' % (stage, stage, stage)])
        self.assertTrue(calls[-1].startswith("ssh py -3 -c") and "rmtree" in calls[-1])
        self.assertNotIn("cmd /c", " ".join(calls).replace("cmd.exe /c", ""))
        self.assertIn("remote-setup ok", p.stdout)

    def test_done_line_does_not_mention_install_verify(self):
        p = self.run_script(["bj@win", "--server", "hub:9125"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertNotIn("install-verify", p.stdout)
        self.assertIn("run a Claude or Codex turn on bj@win", p.stdout)

    def test_tarball_and_stage_removed_after_success(self):
        p = self.run_script(["bj@win", "--server", "hub:9125"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        cleanup = [c for c in self.call_lines() if "rmtree" in c and "makedirs" not in c]
        self.assertEqual(len(cleanup), 1)
        self.assertIn(".teamster-stage", cleanup[0])
        self.assertIn("teamster-remote.tar.gz", cleanup[0])
        self.assertTrue(self.call_lines()[-1] == cleanup[0])

    def test_payload_contents_and_config(self):
        p = self.run_script(["bj@win", "--server", "hub:9125", "--codex-mode", "install"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        with tarfile.open(self.shipped) as t:
            names = set(t.getnames())
            cfg = json.load(t.extractfile("setup-config.json"))
            version = t.extractfile("teamster/VERSION").read().decode()
        for name in WINDOWS_EXTRAS:
            self.assertIn("teamster/lib/scripts/" + name, names)
        for name in ("teamster/bin/teamster", "teamster/bin/token-scraper", "teamster/bin/codex-scraper",
                     "teamster/lib/hook/teamster.py", "teamster/lib/hook/codex-hook.py",
                     "teamster/lib/scripts/remote-codex-setup.py", "teamster/lib/scripts/mod-floor.py",
                     "teamster/lib/claude-mod-floor"):
            self.assertIn(name, names)
        self.assertNotIn("teamster/lib/scripts/remote-setup.sh", names)
        self.assertEqual(version, "9.9.9\n")
        self.assertEqual(cfg, {"server": "hub:9125", "codex_mode": "install", "otel_codex_port": "",
                               "otel_environment": "", "version": "9.9.9"})

    def test_explicit_windows_skips_posix_preflight(self):
        p = self.run_script(["bj@win", "--server", "hub:9125", "--target-os", "windows"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        calls = self.call_lines()
        self.assertNotIn("ssh true", calls)
        self.assertEqual(calls[0], "ssh cmd.exe /c ver")

    def test_explicit_windows_on_posix_host_fails(self):
        p = self.run_script(["u@h", "--server", "hub:1", "--target-os", "windows"], MODE="posix")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("did not answer 'cmd.exe /c ver'", p.stderr)

    def test_store_stub_python_rejected(self):
        p = self.run_script(["bj@win", "--server", "hub:1"],
                            PY_EXE=r"C:\Users\bj\AppData\Local\Microsoft\WindowsApps\python.exe")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("Microsoft Store stub", p.stderr)
        self.assertFalse([c for c in self.call_lines() if c.startswith("scp ")])

    def test_old_python_rejected(self):
        p = self.run_script(["bj@win", "--server", "hub:1"], PY_MINOR="10")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("3.11 or newer is required", p.stderr)

    def test_setup_failure_is_fatal_and_keeps_stage(self):
        p = self.run_script(["bj@win", "--server", "hub:1"], SETUP_RC="2")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("remote-setup.py returned nonzero", p.stderr)
        self.assertFalse([c for c in self.call_lines() if "rmtree" in c and "mkdirs" not in c and "makedirs" not in c])

    def test_remote_basedir_passthrough(self):
        p = self.run_script(["bj@win", "--server", "hub:1", "--remote-basedir", r"C:\teamster"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        setup = [c for c in self.call_lines() if "remote-setup.py" in c][0]
        self.assertTrue(setup.endswith(r'--basedir "C:\teamster"'), setup)

    def test_dry_run_prints_windows_commands_and_runs_nothing(self):
        p = self.run_script(["bj@win", "--server", "hub:1", "--target-os", "windows", "--dry-run"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertEqual(self.call_lines(), [])
        for frag in ("cmd.exe /c ver", "tar.exe -xzf", "remote-setup.py", "where.exe claude"):
            self.assertIn(frag, p.stdout)

    def test_dry_run_auto_assumes_posix(self):
        p = self.run_script(["u@h", "--server", "hub:1", "--dry-run"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertNotIn("Target OS: windows", p.stdout)
        self.assertIn("remote-setup.sh", p.stdout)

    def test_bad_target_os(self):
        p = self.run_script(["u@h", "--server", "hub:1", "--target-os", "plan9"])
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("--target-os must be one of", p.stderr)


class EmitBundleTest(_Base):
    def bundle(self, *extra):
        out = os.path.join(self.root, "out", "win.zip")
        os.makedirs(os.path.dirname(out))
        p = self.run_script(["--emit-bundle", out, "--server", "hub:9125"] + list(extra))
        return p, out

    def test_bundle_contents_without_contacting_anything(self):
        p, out = self.bundle()
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertEqual(self.call_lines(), [])
        with zipfile.ZipFile(out) as z:
            names = set(z.namelist())
            cfg = json.loads(z.read("setup-config.json"))
            readme = z.read("README.txt").decode()
        self.assertEqual(cfg["server"], "hub:9125")
        self.assertEqual(cfg["version"], "9.9.9")
        for name in WINDOWS_EXTRAS:
            self.assertIn("teamster/lib/scripts/" + name, names)
        self.assertIn("teamster/VERSION", names)
        self.assertIn("teamster/lib/hook/teamster.py", names)
        self.assertFalse([n for n in names if "\\" in n])

    def test_readme_is_powershell_51_safe(self):
        p, out = self.bundle()
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        with zipfile.ZipFile(out) as z:
            readme = z.read("README.txt").decode()
        self.assertNotIn("&&", readme)
        self.assertIn(r"py -3 C:\teamster-bundle\teamster\lib\scripts\remote-setup.py --config", readme)
        for line in readme.splitlines():
            self.assertFalse(line.strip().startswith(("python ", "python3 ")), line)
        self.assertIn("Expand-Archive", readme)

    def test_bundle_dry_run_writes_nothing(self):
        out = os.path.join(self.root, "dry.zip")
        p = self.run_script(["--emit-bundle", out, "--server", "hub:1", "--dry-run"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertFalse(os.path.exists(out))

    def test_bundle_with_posix_target_os_rejected(self):
        p, _ = self.bundle("--target-os", "posix")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("cannot be combined", p.stderr)

    def test_missing_target_without_bundle_is_usage_error(self):
        p = self.run_script(["--server", "hub:1"])
        self.assertEqual(p.returncode, 1)
        self.assertIn("Usage:", p.stdout)


class PosixUnchangedTest(_Base):
    """The script must make the same ssh/scp calls and ship the same payload as the
    frozen pre-Windows baseline (scripts/testdata, copied from b217ea0) for a POSIX
    target that answers the pre-flight."""

    def setUp(self):
        super().setUp()
        self.head = BASELINE
        self.assertTrue(os.path.isfile(self.head), "frozen baseline missing: " + BASELINE)
        self.env["MODE"] = "posix"

    def _run(self, script, tag):
        for f in (self.calls, self.shipped):
            if os.path.exists(f):
                os.remove(f)
        os.makedirs(os.path.join(self.home, tag), exist_ok=True)
        self.env["HOME"] = os.path.join(self.home, tag)
        p = self.run_script(["u@h", "--server", "hub:1", "--codex-mode", "install"], script=script)
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        calls = [c for c in self.call_lines()]
        scp = [c.rsplit(" -> ", 1)[1] for c in calls if c.startswith("scp ")]
        shipped = _members(self.shipped)
        calls = [c if not c.startswith("scp ") else "scp -> " + c.rsplit(" -> ", 1)[1] for c in calls]
        return p.stdout, calls, shipped

    def test_same_calls_and_payload_as_head(self):
        old = self._run(self.head, "old")
        new = self._run(SCRIPT, "new")
        self.assertEqual(old[1], new[1], BASELINE_HELP)
        self.assertEqual(old[2], new[2], BASELINE_HELP)
        self.assertEqual(old[0], new[0], BASELINE_HELP)
        self.assertNotIn("cmd.exe", " ".join(new[1]))

    def test_same_dry_run_output_as_head(self):
        outs = []
        for script in (self.head, SCRIPT):
            p = self.run_script(["u@h", "--server", "hub:1", "--dry-run"], script=script)
            self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
            outs.append(p.stdout)
        self.assertEqual(outs[0], outs[1], BASELINE_HELP)


class OtelGateTest(_Base):
    """Codex OTEL is forwarded to a remote from the hub's otelcol.mode. One gate in
    install-remote.sh serves the POSIX ssh path, the Windows ssh path and the zip
    bundle, so each mode is checked on all three."""

    def write_yaml(self, mode, port=4329):
        os.makedirs(os.path.join(self.basedir, "etc"), exist_ok=True)
        with open(os.path.join(self.basedir, "etc", "teamster.yaml"), "w") as f:
            f.write("env: staging\notelcol:\n    mode: %s\n    grpc_port: 4317\n"
                    "    http_port: 4318\n    codex_http_port: %s\ntoken-scraper:\n    mode: install\n"
                    % (mode, port))

    def posix_dry_run(self):
        self.env["MODE"] = "posix"
        p = self.run_script(["u@h", "--server", "hub.invalid:9125", "--dry-run"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        return p

    def windows_setup_config(self):
        self.env["MODE"] = "windows"
        p = self.run_script(["bj@win", "--server", "hub.invalid:9125", "--codex-mode", "install"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        with tarfile.open(self.shipped) as t:
            return json.load(t.extractfile("setup-config.json")), p

    def bundle_setup_config(self):
        out = os.path.join(self.root, "b.zip")
        p = self.run_script(["--emit-bundle", out, "--server", "hub.invalid:9125"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        with zipfile.ZipFile(out) as z:
            return json.loads(z.read("setup-config.json")), p

    def test_install_and_managed_forward_the_codex_port_on_every_path(self):
        for mode in ("install", "managed"):
            with self.subTest(mode=mode):
                self.write_yaml(mode)
                self.assertIn("--otel-codex-port 4329", self.posix_dry_run().stdout)
                self.assertEqual(self.windows_setup_config()[0]["otel_codex_port"], "4329")
                self.assertEqual(self.bundle_setup_config()[0]["otel_codex_port"], "4329")

    def test_external_and_none_do_not_forward_on_any_path(self):
        for mode in ("external", "none"):
            with self.subTest(mode=mode):
                self.write_yaml(mode)
                self.assertNotIn("--otel-codex-port", self.posix_dry_run().stdout)
                self.assertEqual(self.windows_setup_config()[0]["otel_codex_port"], "")
                self.assertEqual(self.bundle_setup_config()[0]["otel_codex_port"], "")

    def test_no_yaml_or_a_bad_port_forwards_nothing(self):
        self.assertNotIn("--otel-codex-port", self.posix_dry_run().stdout)
        for bad in ("0", "abc"):
            with self.subTest(port=bad):
                self.write_yaml("managed", bad)
                self.assertNotIn("--otel-codex-port", self.posix_dry_run().stdout)

    def test_environment_label_is_forwarded_under_managed(self):
        self.write_yaml("managed")
        self.assertIn("--otel-environment staging", self.posix_dry_run().stdout)

    def test_managed_warns_when_nothing_answers_at_the_codex_port(self):
        self.write_yaml("managed")
        p = self.posix_dry_run()
        self.assertIn("--otel-codex-port 4329", p.stdout)
        self.assertIn("otelcol.mode is managed but nothing answers at hub.invalid:4329", p.stderr)
        self.assertIn("otlp/codex", p.stderr)

    def test_managed_is_quiet_when_a_collector_answers(self):
        import socket
        srv = socket.socket()
        self.addCleanup(srv.close)
        srv.bind(("127.0.0.1", 0))
        srv.listen(5)
        self.write_yaml("managed", srv.getsockname()[1])
        self.env["MODE"] = "posix"
        p = self.run_script(["u@h", "--server", "127.0.0.1:9125", "--dry-run"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertIn("--otel-codex-port %d" % srv.getsockname()[1], p.stdout)
        self.assertNotIn("nothing answers", p.stderr)

    def test_install_mode_never_probes_or_warns(self):
        self.write_yaml("install")
        self.assertNotIn("nothing answers", self.posix_dry_run().stderr)


class FailureTest(_Base):
    def test_ssh_failure_reports_real_error_and_makes_one_call(self):
        # The one call is the target's own preflight: a POSIX target never sees
        # cmd.exe, a Windows target is probed with it.
        for args, preflight in ((["u@h", "--server", "hub:1"], "ssh true"),
                                (["u@h", "--server", "hub:1", "--target-os", "windows"], "ssh cmd.exe /c ver")):
            if os.path.exists(self.calls):
                os.remove(self.calls)
            p = self.run_script(args, MODE="down")
            self.assertNotEqual(p.returncode, 0)
            self.assertIn("Permission denied (publickey)", p.stderr)
            self.assertNotIn("did not answer", p.stderr)
            self.assertEqual(self.call_lines(), [preflight])

    def test_baseline_vs_new_failure_exit_code(self):
        p_old = self.run_script(["u@h", "--server", "hub:1"], script=BASELINE, MODE="down")
        p_new = self.run_script(["u@h", "--server", "hub:1"], MODE="down")
        self.assertEqual(p_old.returncode, p_new.returncode)
        self.assertIn("cannot SSH to u@h", p_new.stderr)

    def test_remote_basedir_trailing_backslash_and_quote(self):
        p = self.run_script(["bj@win", "--server", "hub:1", "--remote-basedir", "C:\\teamster\\"])
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        setup = [c for c in self.call_lines() if "remote-setup.py" in c][0]
        self.assertTrue(setup.endswith('--basedir "C:\\teamster"'), setup)
        p = self.run_script(["bj@win", "--server", "hub:1", "--remote-basedir", 'C:\\a"b'])
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("double quote", p.stderr)

    def test_remote_basedir_rejected_for_posix_target(self):
        p = self.run_script(["u@h", "--server", "hub:1", "--remote-basedir", "C:\\t"], MODE="posix")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("only applies to a Windows target", p.stderr)

    def test_probe_ignores_stderr_noise(self):
        p = self.run_script(["bj@win", "--server", "hub:1"], PROBE_STDERR="warning: something")
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)

    def test_probe_uses_utf8_mode(self):
        self.run_script(["bj@win", "--server", "hub:1"])
        self.assertTrue([c for c in self.call_lines() if c.startswith("ssh py -3 -X utf8 -c")])

    def test_readme_has_basedir_uninstall(self):
        out = os.path.join(self.root, "w.zip")
        self.run_script(["--emit-bundle", out, "--server", "hub:1"])
        with zipfile.ZipFile(out) as z:
            self.assertIn("--uninstall --basedir", z.read("README.txt").decode())


if __name__ == "__main__":
    unittest.main()
