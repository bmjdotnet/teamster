#!/usr/bin/env python3
"""Unit tests for remote-codex-setup.py — the Python port of
internal/codexconfig. Pure-stdlib (unittest), synthetic fixtures only.

The TrustedHash/HookStateKey tests below are BYTE-VERIFIED against reference
values generated directly from the Go implementation (internal/codexconfig's
TrustedHash + HookStateKey), not just structurally similar — see the
docstring on TestTrustedHash.MatchesGoReference for how the golden values
were produced.

Run with: python3 test_remote_codex_setup.py
"""
from __future__ import annotations

import contextlib
import importlib.util
import io
import os
import shlex
import shutil
import sys
import tempfile
import time
import unittest
from unittest import mock

_HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "remote_codex_setup", os.path.join(_HERE, "remote-codex-setup.py"))
rcs = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(rcs)


def _read(path):
    with open(path, encoding="utf-8") as f:
        return f.read()


class TempDirCase(unittest.TestCase):
    # Every config writer ends in run_doctor_gate, which runs whatever `codex`
    # resolves on this host against the developer's real CODEX_HOME, not the
    # temp file under test. Stub it so writer tests never run the real binary;
    # classes that test the gate itself opt out. TestRealCodexDoctorGate is the
    # one opt-in test against the real binary.
    stub_doctor_gate = True

    def setUp(self):
        self._tmp = tempfile.mkdtemp(prefix="rcs-test-")
        if self.stub_doctor_gate:
            gate = mock.patch.object(rcs, "run_doctor_gate",
                                     return_value=rcs.DoctorResult(rcs.DOCTOR_OK, "stubbed by TempDirCase"))
            gate.start()
            self.addCleanup(gate.stop)

    def tearDown(self):
        shutil.rmtree(self._tmp, ignore_errors=True)

    def path(self, *parts):
        return os.path.join(self._tmp, *parts)


# ---------------------------------------------------------------------------
# upsert_section / remove_section (sectionpatch.go port)
# ---------------------------------------------------------------------------

class TestUpsertSection(unittest.TestCase):
    def test_operator_comments_survive_three_runs(self):
        content = "# operator's own comment\nmodel = \"gpt-5.5\"\n"
        for _ in range(3):
            content, result = rcs.upsert_section(
                content, "mcp_servers.wms", "[mcp_servers.wms]\nurl = \"http://hub:9125/mcp/wms\"\n",
                "[mcp_servers.wms]", rcs.SKIP_IF_PRESENT)
        self.assertIn("# operator's own comment", content)
        self.assertEqual(content.count("[mcp_servers.wms]"), 1)

    def test_skip_if_present_does_not_touch_existing_marked_block(self):
        first, _ = rcs.upsert_section("", "otel", "[otel]\nenvironment = \"production\"\n", "[otel]", rcs.ALWAYS_UPSERT)
        # Operator hand-edits inside the marker span.
        hand_edited = first.replace('"production"', '"staging"')
        second, result = rcs.upsert_section(hand_edited, "otel", "[otel]\nenvironment = \"production\"\n", "[otel]", rcs.SKIP_IF_PRESENT)
        self.assertTrue(result["skipped_existing"])
        self.assertIn('"staging"', second)

    def test_always_upsert_replaces_in_place(self):
        first, _ = rcs.upsert_section("", "otel", "[otel]\nenvironment = \"production\"\n", "[otel]", rcs.ALWAYS_UPSERT)
        second, result = rcs.upsert_section(first, "otel", "[otel]\nenvironment = \"staging\"\n", "[otel]", rcs.ALWAYS_UPSERT)
        self.assertTrue(result["changed"])
        self.assertIn('"staging"', second)
        self.assertNotIn('"production"', second)

    def test_unmarked_collision_never_touches_foreign_content(self):
        content = "[mcp_servers.wms]\ncommand = \"my-own-server\"\n"
        new_content, result = rcs.upsert_section(
            content, "mcp_servers.wms", "[mcp_servers.wms]\nurl = \"http://hub:9125/mcp/wms\"\n",
            "[mcp_servers.wms]", rcs.SKIP_IF_PRESENT)
        self.assertTrue(result["unmarked_collision"])
        self.assertEqual(content, new_content)

    def test_remove_section_restores_byte_for_byte(self):
        original = "model = \"gpt-5.5\"\n"
        with_block, _ = rcs.upsert_section(original, "otel", "[otel]\nenvironment = \"production\"\n", "[otel]", rcs.ALWAYS_UPSERT)
        removed = rcs.remove_section(with_block, "otel")
        self.assertEqual(removed.strip("\n"), original.strip("\n"))

    def test_remove_section_no_op_when_absent(self):
        content = "model = \"gpt-5.5\"\n"
        self.assertEqual(rcs.remove_section(content, "otel"), content)

    def test_collapse_blank_runs(self):
        self.assertEqual(rcs._collapse_blank_runs("a\n\n\n\nb"), "a\n\nb")

    def test_contains_line_full_line_match_only(self):
        content = "# this comment mentions [mcp_servers.wms] in prose\nx = 1\n"
        self.assertFalse(rcs._contains_line(content, "[mcp_servers.wms]"))
        self.assertTrue(rcs._contains_line("[mcp_servers.wms]\nurl = \"x\"\n", "[mcp_servers.wms]"))


class TestQuoteTOMLString(unittest.TestCase):
    def test_escapes_backslash_and_quote(self):
        self.assertEqual(rcs._quote_toml_string('a"b\\c'), '"a\\"b\\\\c"')

    def test_plain_path_unquoted_inside(self):
        s = "/home/alice/teamster/lib/hook/codex-hook.py"
        self.assertEqual(rcs._quote_toml_string(s), f'"{s}"')


# ---------------------------------------------------------------------------
# MCP servers (WP-R1 direct-HTTP url form)
# ---------------------------------------------------------------------------

class TestRenderRemoteMcpServer(unittest.TestCase):
    def test_url_form_and_approval_mode(self):
        body = rcs._render_remote_mcp_server("wms", "http://hub.example.com:9125/mcp/wms")
        self.assertIn("[mcp_servers.wms]", body)
        self.assertIn('url = "http://hub.example.com:9125/mcp/wms"', body)
        self.assertIn('default_tools_approval_mode = "approve"', body)
        self.assertNotIn("command", body)


class TestDoctorGateRollback(TempDirCase):
    """A write the doctor gate rejects is rolled back and reported."""

    def _reject(self):
        gate = mock.patch.object(rcs, "run_doctor_gate",
                                 return_value=rcs.DoctorResult(rcs.DOCTOR_FAILED, "bad config"))
        gate.start()
        self.addCleanup(gate.stop)

    def test_rejected_write_restores_the_previous_bytes(self):
        config_path = self.path("config.toml")
        before = b'# operator\r\nmodel = "x"\r\n'
        with open(config_path, "wb") as f:
            f.write(before)
        self._reject()
        with self.assertRaisesRegex(RuntimeError, "rejected by doctor gate, rolled back: bad config"):
            rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        with open(config_path, "rb") as f:
            self.assertEqual(f.read(), before)

    def test_rejected_write_to_a_new_file_leaves_no_file(self):
        config_path = self.path("config.toml")
        self._reject()
        with self.assertRaises(RuntimeError):
            rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        self.assertFalse(os.path.exists(config_path))


class TestWriteMcpServers(TempDirCase):
    def test_fresh_file_writes_both_servers(self):
        config_path = self.path("config.toml")
        changed = rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        self.assertTrue(changed)
        content = _read(config_path)
        self.assertIn('url = "http://hub.example.com:9125/mcp/activity"', content)
        self.assertIn('url = "http://hub.example.com:9125/mcp/wms"', content)

    def test_rerun_is_idempotent_and_preserves_operator_content(self):
        config_path = self.path("config.toml")
        with open(config_path, "w", encoding="utf-8", newline="\n") as f:
            f.write("# my own notes\n")
        rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        first = _read(config_path)
        changed = rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        second = _read(config_path)
        self.assertFalse(changed)
        self.assertEqual(first, second)
        self.assertIn("# my own notes", second)

    def test_no_op_write_skips_backup(self):
        config_path = self.path("config.toml")
        rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        # First write: config.toml did not exist beforehand, so backup()
        # found nothing to preserve — no .pre-teamster is fabricated
        # (installbackup's "nothing to preserve" case, backup.go's
        # TestBackup_NonexistentPathIsNoOp).
        self.assertFalse(os.path.exists(config_path + ".pre-teamster"))
        # Second run: nothing changes, so no NEW timestamped backup should
        # be created beyond none-yet-existing.
        backups_before = [f for f in os.listdir(self._tmp) if f.endswith(".bak")]
        rcs.write_mcp_servers(config_path, "hub.example.com:9125")
        backups_after = [f for f in os.listdir(self._tmp) if f.endswith(".bak")]
        self.assertEqual(backups_before, backups_after)


# ---------------------------------------------------------------------------
# OTEL
# ---------------------------------------------------------------------------

class TestRenderOtel(unittest.TestCase):
    def test_matches_verified_shape(self):
        body = rcs._render_otel("production", "http://hub.example.com:4329/")
        self.assertIn('environment = "production"', body)
        self.assertIn("log_user_prompt = false", body)
        self.assertIn('exporter = "none"', body)
        self.assertIn('trace_exporter = "none"', body)
        self.assertIn(
            'metrics_exporter = { otlp-http = { endpoint = "http://hub.example.com:4329/", protocol = "binary" } }',
            body)


class TestWriteOtelConfig(TempDirCase):
    def test_fresh_file(self):
        config_path = self.path("config.toml")
        changed = rcs.write_otel_config(config_path, "production", "http://hub:4329/")
        self.assertTrue(changed)
        self.assertIn("[otel]", _read(config_path))

    def test_rerun_replaces_in_place(self):
        config_path = self.path("config.toml")
        rcs.write_otel_config(config_path, "production", "http://hub:4329/")
        rcs.write_otel_config(config_path, "staging", "http://hub:4400/")
        content = _read(config_path)
        self.assertIn('environment = "staging"', content)
        self.assertNotIn('environment = "production"', content)
        self.assertEqual(content.count("[otel]"), 1)

    def test_unmarked_collision_leaves_foreign_otel_untouched(self):
        config_path = self.path("config.toml")
        with open(config_path, "w", encoding="utf-8", newline="\n") as f:
            f.write("[otel]\nenvironment = \"operator-defined\"\n")
        changed = rcs.write_otel_config(config_path, "production", "http://hub:4329/")
        self.assertFalse(changed)
        self.assertIn("operator-defined", _read(config_path))


# ---------------------------------------------------------------------------
# hooktrust — BYTE-VERIFIED against internal/codexconfig's TrustedHash and
# HookStateKey. Golden values below were generated by a one-shot Go test
# (TestZZZGeneratePythonReferenceHashes in
# src/internal/codexconfig/zzz_pygen_test.go, deleted after use — not part
# of the shipped test suite) that called TrustedHash/HookStateKey directly
# and dumped their output. Reproducing here proves this Python port derives
# byte-identical trust hashes to the Go installer for the same inputs — a
# mismatch means a Codex-trusted hook on the hub would come up UNTRUSTED
# (or vice versa) on a remote for the exact same registration.
# ---------------------------------------------------------------------------

_GOLDEN_CASES = [
    # (event, matcher, command, timeout_sec, config_path, expected_hash, expected_state_key)
    ("SessionStart", ".*", "python3 /home/alice/teamster/lib/hook/codex-hook.py", 10,
     "/home/alice/.codex/config.toml",
     "sha256:1aeb3b44dedca33df18e848f4e29f57a4053f3f817f5abb9116adaff2d288552",
     "/home/alice/.codex/config.toml:session_start:0:0"),
    ("PreToolUse", ".*", "python3 /home/alice/teamster/lib/hook/codex-hook.py", 10,
     "/home/alice/.codex/config.toml",
     "sha256:d3402508ee53768e4b03235f006d34162cf1adda6037b192122b577c8d5d514a",
     "/home/alice/.codex/config.toml:pre_tool_use:0:0"),
    ("PostToolUse", ".*", "python3 /home/alice/teamster/lib/hook/codex-hook.py", 10,
     "/home/alice/.codex/config.toml",
     "sha256:f6a546c4a7fb5b53abb60851b71f7c1c58d481f7b7a94f8093249cb7e0e29c11",
     "/home/alice/.codex/config.toml:post_tool_use:0:0"),
    ("UserPromptSubmit", "", "python3 /home/alice/teamster/lib/hook/codex-hook.py", 10,
     "/home/alice/.codex/config.toml",
     "sha256:063a0c49c0c7a0fe25fc1c2e6a244d0f64118e79f559e56a790c0a1dc0eddbb8",
     "/home/alice/.codex/config.toml:user_prompt_submit:0:0"),
    ("Stop", "", "python3 /home/alice/teamster/lib/hook/codex-hook.py", 10,
     "/home/alice/.codex/config.toml",
     "sha256:a0888350ab42ab6dd1090991c09d64ac1e2723f163a7ee5fc46cabdae5500a56",
     "/home/alice/.codex/config.toml:stop:0:0"),
    ("SessionStart", "", "python3 /x/codex-hook.py", 0,
     "/home/bob/.codex/config.toml",
     "sha256:91ec797ae76e3a242f3a0e3a0497a152a4d300da4752950b68d854cb8682a02f",
     "/home/bob/.codex/config.toml:session_start:0:0"),
    ("PreToolUse", ".*", "python3 /x/codex-hook.py", -5,
     "/home/bob/.codex/config.toml",
     "sha256:f10def50ebb4ff714d67e5c709f3c64dcbe847f2361126afe5eb2b2e2db0633f",
     "/home/bob/.codex/config.toml:pre_tool_use:0:0"),
    ("PostToolUse", ".*", "python3 /Users/carol/teamster/lib/hook/codex-hook.py", 10,
     "/Users/carol/.codex/config.toml",
     "sha256:b87e53473b10a29977f804eca2151d6d707ea6bb567784e8c457e54dc78c6a7e",
     "/Users/carol/.codex/config.toml:post_tool_use:0:0"),
]


class TestTrustedHashMatchesGoReference(unittest.TestCase):
    def test_byte_identical_to_go_implementation(self):
        for event, matcher, command, timeout_sec, config_path, expected_hash, expected_key in _GOLDEN_CASES:
            with self.subTest(event=event, command=command, timeout_sec=timeout_sec):
                got_hash = rcs.trusted_hash(event, matcher, command, timeout_sec)
                self.assertEqual(got_hash, expected_hash)
                got_key = rcs.hook_state_key(config_path, event, 0, 0)
                self.assertEqual(got_key, expected_key)

    def test_unknown_event_raises(self):
        with self.assertRaises(ValueError):
            rcs.trusted_hash("NotARealEvent", ".*", "cmd", 10)

    def test_path_independent_hash_but_path_dependent_key(self):
        # Same definition, two different config paths: hash must match
        # (hooktrust.go's TrustedHash never takes the config path as
        # input); the state KEY must differ (it embeds the path).
        h1 = rcs.trusted_hash("SessionStart", ".*", "python3 /a/codex-hook.py", 10)
        h2 = rcs.trusted_hash("SessionStart", ".*", "python3 /a/codex-hook.py", 10)
        self.assertEqual(h1, h2)
        k1 = rcs.hook_state_key("/path/one/config.toml", "SessionStart", 0, 0)
        k2 = rcs.hook_state_key("/path/two/config.toml", "SessionStart", 0, 0)
        self.assertNotEqual(k1, k2)


FAKE_CODEX_BODY = r'''
import json, os, re, sys
args = sys.argv[1:]
cfg = os.environ["FAKE_CODEX_CONFIG"]
if args[:1] == ["--version"]:
    print("codex-cli 9.9.9"); sys.exit(0)
if "doctor" in args:
    print(json.dumps({"checks": {"config.load": {"status": os.environ.get("FAKE_DOCTOR", "ok")}}})); sys.exit(0)
if args[:1] != ["app-server"]:
    sys.exit(2)
if os.environ.get("FAKE_APP_SERVER") == "hang":
    sys.stdin.read(); sys.exit(0)
SNAKE = {"SessionStart": "session_start", "PreToolUse": "pre_tool_use", "PostToolUse": "post_tool_use",
         "UserPromptSubmit": "user_prompt_submit", "Stop": "stop"}
HOOK = re.compile(r'\[\[hooks\.(\w+)\.hooks\]\]\ntype = "command"\ncommand = "((?:[^"\\]|\\.)*)"\n(?:commandWindows = "((?:[^"\\]|\\.)*)"\n)?')
STATE = re.compile(r'\[hooks\.state\."([^"]+)"\]\ntrusted_hash = "([^"]+)"')
def listing():
    text = open(cfg, encoding="utf-8").read()
    state = {json.loads('"%s"' % k): v for k, v in STATE.findall(text)}
    is_win = os.environ.get("FAKE_WINDOWS") == "1" or os.name == "nt"
    hooks = []
    for event, cmd, cw in HOOK.findall(text):
        cmd = json.loads('"%s"' % cmd)
        cw = json.loads('"%s"' % cw) if cw else ""
        key = "%s:%s:1:0" % (cfg, SNAKE[event])
        h = "sha256:fake-" + event
        hooks.append({"source": "user", "eventName": event, "key": key,
                      "command": cw if (is_win and cw) else cmd, "currentHash": h,
                      "trustStatus": "trusted" if state.get(key) == h else "untrusted"})
    hooks.append({"source": "system", "eventName": "Stop", "key": "sys", "command": "x",
                  "currentHash": "h", "trustStatus": "managed"})
    return [{"cwd": "/", "hooks": hooks}]
for line in sys.stdin:
    msg = json.loads(line)
    if msg.get("method") == "initialize":
        print(json.dumps({"id": msg["id"], "result": {}}), flush=True)
    elif msg.get("method") == "hooks/list":
        print(json.dumps({"id": msg["id"], "result": {"data": listing()}}), flush=True)
'''


def _fake_codex(directory):
    """A stand-in codex: `--version`, `--strict-config doctor --json`, and an
    `app-server` stdio JSON-RPC loop whose hooks/list reports every hook in
    $FAKE_CODEX_CONFIG as group 1 (never 0, so a hard-coded index is caught)
    with hash sha256:fake-<event>, trusted only when the config's state block
    carries that exact key and hash."""
    path = os.path.join(directory, "codex")
    with open(path, "w", encoding="utf-8", newline="\n") as f:
        f.write("#!" + sys.executable + "\n" + FAKE_CODEX_BODY)
    os.chmod(path, 0o755)
    if os.name == "nt":
        # Windows cannot execute a shebang script; front it with a .cmd shim,
        # the same shape as npm's codex.cmd, which codex_argv runs via cmd /c.
        shim = path + ".cmd"
        with open(shim, "w", encoding="utf-8", newline="\r\n") as f:
            f.write('@"%s" "%s" %%*\n' % (sys.executable, path))
        return shim
    return path


class TestHookSpecs(unittest.TestCase):
    def test_command_has_no_env_prefix_and_names_python_and_hook(self):
        with mock.patch.object(rcs, "_is_windows", return_value=False):
            specs = rcs.teamster_hook_specs("/home/alice/teamster", "/usr/bin/python3")
        self.assertEqual(len(specs), 5)
        hook = os.path.join("/home/alice/teamster", "lib", "hook", "codex-hook.py")
        for spec in specs:
            self.assertEqual(spec["command"], "/usr/bin/python3 " + shlex.quote(hook))
            self.assertNotIn("/usr/bin/env", spec["command"])
            self.assertNotIn("TEAMSTER_", spec["command"])
            self.assertEqual(spec["command_windows"], "")

    def test_default_python_is_this_interpreter(self):
        specs = rcs.teamster_hook_specs("/x")
        self.assertTrue(specs[0]["command"].startswith(rcs._join_command([sys.executable])))

    def test_posix_paths_with_spaces_are_shell_quoted(self):
        with mock.patch.object(rcs, "_is_windows", return_value=False):
            specs = rcs.teamster_hook_specs("/path with space/teamster", "/usr/bin/python3")
        hook = os.path.join("/path with space/teamster", "lib", "hook", "codex-hook.py")
        self.assertEqual(specs[0]["command"], "/usr/bin/python3 " + shlex.quote(hook))

    def test_explicit_windows_launcher_is_emitted(self):
        launcher = r"C:\tm\bin\codex-hook.cmd"
        specs = rcs.teamster_hook_specs("/x", "/usr/bin/python3", launcher)
        for spec in specs:
            self.assertEqual(spec["command_windows"], launcher)
            with mock.patch.object(rcs, "_is_windows", return_value=False):
                self.assertEqual(rcs.effective_command(spec), spec["command"])
            with mock.patch.object(rcs, "_is_windows", return_value=True):
                self.assertEqual(rcs.effective_command(spec), launcher)

    def test_windows_defaults_launcher_under_teamster_dir(self):
        with mock.patch.object(rcs, "_is_windows", return_value=True):
            specs = rcs.teamster_hook_specs(r"C:\tm", r"C:\Python313\python.exe")
            self.assertEqual(specs[0]["command_windows"], r"C:\tm\bin\codex-hook.cmd")
            self.assertEqual(rcs.effective_command(specs[0]), r"C:\tm\bin\codex-hook.cmd")

    def test_launcher_path_with_whitespace_warns(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            rcs.teamster_hook_specs("/x", "/usr/bin/python3", r"C:\Jane Doe\tm\bin\codex-hook.cmd")
        self.assertIn("WARNING", stderr.getvalue())

    def test_no_warning_for_clean_paths(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            rcs.teamster_hook_specs("/x", "/usr/bin/python3", r"C:\tm\bin\codex-hook.cmd")
        self.assertEqual(stderr.getvalue(), "")


class TestRenderHookRegistration(unittest.TestCase):
    def test_command_windows_emitted_with_toml_escaping(self):
        text = rcs._render_hook_registration("Stop", "", "py hook", 10, r"C:\tm\bin\codex-hook.cmd")
        self.assertIn('commandWindows = "C:\\\\tm\\\\bin\\\\codex-hook.cmd"', text)

    def test_command_windows_omitted_when_empty(self):
        text = rcs._render_hook_registration("Stop", "", "py hook", 10)
        self.assertNotIn("commandWindows", text)


class TestWriteHooks(TempDirCase):
    def _specs(self, **kw):
        return rcs.teamster_hook_specs(self.path("teamster"), "/usr/bin/python3", **kw)

    def test_registers_five_hooks_with_trust_state(self):
        config_path = self.path("config.toml")
        changed = rcs.write_hooks(config_path, self._specs())
        self.assertTrue(changed)
        content = _read(config_path)
        for event in ("SessionStart", "PreToolUse", "PostToolUse", "UserPromptSubmit", "Stop"):
            self.assertIn(f"[[hooks.{event}]]", content)
        self.assertEqual(content.count("trusted_hash ="), 5)
        for event in ("UserPromptSubmit", "Stop"):
            self.assertIn(f"[[hooks.{event}]]\n[[hooks.{event}.hooks]]\n", content)
        self.assertIn("[hooks.state]", content)

    def test_fallback_hash_covers_effective_command(self):
        config_path = self.path("config.toml")
        specs = self._specs()
        rcs.write_hooks(config_path, specs)
        self.assertIn(rcs.trusted_hash("Stop", "", rcs.effective_command(specs[-1]), 10), _read(config_path))

    def test_windows_hash_covers_command_windows_not_command(self):
        launcher = r"C:\tm\bin\codex-hook.cmd"
        specs = self._specs(windows_launcher=launcher)
        config_path = self.path("config.toml")
        with mock.patch.object(rcs, "_is_windows", return_value=True):
            rcs.write_hooks(config_path, specs)
        content = _read(config_path)
        self.assertIn(rcs.trusted_hash("Stop", "", launcher, 10), content)
        self.assertNotIn(rcs.trusted_hash("Stop", "", specs[-1]["command"], 10), content)
        self.assertEqual(content.count("commandWindows ="), 5)

    def test_rerun_self_heals_after_definition_change(self):
        config_path = self.path("config.toml")
        rcs.write_hooks(config_path, rcs.teamster_hook_specs(self.path("teamster"), "/usr/bin/python3", timeout_sec=10))
        first_hash_line = [l for l in _read(config_path).splitlines() if "trusted_hash" in l][0]

        rcs.write_hooks(config_path, rcs.teamster_hook_specs(self.path("teamster"), "/usr/bin/python3", timeout_sec=20))
        second_hash_line = [l for l in _read(config_path).splitlines() if "trusted_hash" in l][0]
        self.assertNotEqual(first_hash_line, second_hash_line)

    def test_config_written_utf8_lf_even_with_crlf_input(self):
        config_path = self.path("config.toml")
        with open(config_path, "wb") as f:
            f.write('# caf\u00e9\r\nmodel = "x"\r\n'.encode("utf-8"))
        rcs.write_hooks(config_path, self._specs())
        with open(config_path, "rb") as f:
            raw = f.read()
        self.assertNotIn(b"\r", raw)
        self.assertIn("caf\u00e9".encode("utf-8"), raw)


class TestWriteHooksFromCodex(TempDirCase):
    """hooks/list is the source of truth for the trust key and hash."""

    def setUp(self):
        super().setUp()
        self.config_path = self.path("config.toml")
        self.codex = _fake_codex(self._tmp)
        env = mock.patch.dict(os.environ, {"FAKE_CODEX_CONFIG": self.config_path})
        env.start()
        self.addCleanup(env.stop)
        self.specs = rcs.teamster_hook_specs(self.path("teamster"), "/usr/bin/python3")

    def test_state_uses_codex_key_and_hash(self):
        self.assertTrue(rcs.write_hooks(self.config_path, self.specs, self.codex))
        content = _read(self.config_path)
        for event, snake in (("SessionStart", "session_start"), ("Stop", "stop")):
            self.assertIn(f'[hooks.state.{rcs._quote_toml_string(f"{self.config_path}:{snake}:1:0")}]', content)
            self.assertIn(f'trusted_hash = "sha256:fake-{event}"', content)
        self.assertNotIn(":0:0", content)
        self.assertEqual(content.count("trusted_hash ="), 5)

    def test_all_trusted_gives_no_warning(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            rcs.write_hooks(self.config_path, self.specs, self.codex)
        self.assertEqual(stderr.getvalue(), "")

    def test_rerun_is_stable(self):
        rcs.write_hooks(self.config_path, self.specs, self.codex)
        first = _read(self.config_path)
        rcs.write_hooks(self.config_path, self.specs, self.codex)
        self.assertEqual(_read(self.config_path).strip(), first.strip())

    def test_windows_effective_command_is_matched(self):
        launcher = r"C:\tm\bin\codex-hook.cmd"
        specs = rcs.teamster_hook_specs(self.path("teamster"), "/usr/bin/python3", launcher)
        stderr = io.StringIO()
        with mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.dict(os.environ, {"FAKE_WINDOWS": "1"}), \
                contextlib.redirect_stderr(stderr):
            rcs.write_hooks(self.config_path, specs, self.codex)
        self.assertEqual(stderr.getvalue(), "")
        self.assertIn(":1:0", _read(self.config_path))

    def test_codex_hang_falls_back_to_port_hashes(self):
        real = rcs.hooks_list
        stderr = io.StringIO()
        with mock.patch.dict(os.environ, {"FAKE_APP_SERVER": "hang"}), \
                mock.patch.object(rcs, "hooks_list", lambda p: real(p, 1.0)), \
                contextlib.redirect_stderr(stderr):
            rcs.write_hooks(self.config_path, self.specs, self.codex)
        self.assertIn(rcs.trusted_hash("Stop", "", rcs.effective_command(self.specs[-1]), 10),
                      _read(self.config_path))
        self.assertIn("locally computed", stderr.getvalue())

    def test_hooks_list_timeout_returns_none(self):
        with mock.patch.dict(os.environ, {"FAKE_APP_SERVER": "hang"}):
            started = time.time()
            self.assertIsNone(rcs.hooks_list(self.codex, timeout=1.0))
            self.assertLess(time.time() - started, 15)

    def test_hooks_list_returns_only_user_source(self):
        rcs.write_hooks(self.config_path, self.specs, "")
        entries = rcs.hooks_list(self.codex)
        self.assertEqual(len(entries), 5)
        self.assertTrue(all(e["source"] == "user" for e in entries))

    def test_hooks_list_missing_binary_returns_none(self):
        self.assertIsNone(rcs.hooks_list(self.path("no-such-codex")))

    def test_unlisted_hook_keeps_port_hash_and_warns(self):
        real = rcs.hooks_list
        stderr = io.StringIO()
        with mock.patch.object(rcs, "hooks_list",
                               lambda p: [e for e in real(p) if e["eventName"] != "Stop"]), \
                contextlib.redirect_stderr(stderr):
            rcs.write_hooks(self.config_path, self.specs, self.codex)
        content = _read(self.config_path)
        self.assertIn("lists 4 of 5", stderr.getvalue())
        self.assertIn(rcs.trusted_hash("Stop", "", rcs.effective_command(self.specs[-1]), 10), content)
        self.assertIn('trusted_hash = "sha256:fake-SessionStart"', content)


class TestCodexResolution(TempDirCase):
    stub_doctor_gate = False

    def test_posix_uses_path_lookup(self):
        with mock.patch.object(rcs, "_is_windows", return_value=False), \
                mock.patch.object(rcs.shutil, "which", return_value="/usr/local/bin/codex"):
            self.assertEqual(rcs.resolve_codex(), "/usr/local/bin/codex")

    def test_windows_prefers_standalone_real_path_over_path(self):
        exe = self.path("packages", "standalone", "current", "bin", "codex.exe")
        os.makedirs(os.path.dirname(exe))
        open(exe, "w").close()
        with mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.dict(os.environ, {"CODEX_HOME": self._tmp}), \
                mock.patch.object(rcs.shutil, "which", return_value=r"C:\junction\codex.cmd"):
            self.assertEqual(rcs.resolve_codex(), exe)

    def test_windows_falls_back_to_release_dir_then_path(self):
        exe = self.path("packages", "standalone", "releases", "0.174.0-x86_64-pc-windows-msvc", "bin", "codex.exe")
        os.makedirs(os.path.dirname(exe))
        open(exe, "w").close()
        with mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.dict(os.environ, {"CODEX_HOME": self._tmp}):
            self.assertEqual(rcs.resolve_codex(), exe)
        with mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.dict(os.environ, {"CODEX_HOME": self.path("empty")}), \
                mock.patch.object(rcs.shutil, "which", return_value=r"C:\bin\codex.exe"):
            self.assertEqual(rcs.resolve_codex(), r"C:\bin\codex.exe")

    def test_release_dirs_sorted_numerically_newest_first(self):
        for ver in ("0.174.9", "0.174.10", "0.99.0"):
            exe = self.path("packages", "standalone", "releases", ver + "-x86_64-pc-windows-msvc", "bin", "codex.exe")
            os.makedirs(os.path.dirname(exe))
            open(exe, "w").close()
        with mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.dict(os.environ, {"CODEX_HOME": self._tmp}):
            self.assertIn("0.174.10-", rcs.resolve_codex())

    def test_cmd_shim_goes_through_cmd_c_on_windows_only(self):
        with mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.dict(os.environ, {"COMSPEC": r"C:\Windows\System32\cmd.exe"}):
            self.assertEqual(rcs.codex_argv(r"C:\npm\codex.cmd", "--version"),
                             [r"C:\Windows\System32\cmd.exe", "/c", r"C:\npm\codex.cmd", "--version"])
            self.assertEqual(rcs.codex_argv(r"C:\c\codex.exe", "--version"), [r"C:\c\codex.exe", "--version"])
        with mock.patch.object(rcs, "_is_windows", return_value=False):
            self.assertEqual(rcs.codex_argv("/x/codex.cmd", "a"), ["/x/codex.cmd", "a"])

    def test_doctor_gate_uses_resolved_codex(self):
        codex = _fake_codex(self._tmp)
        with mock.patch.object(rcs, "resolve_codex", return_value=codex), \
                mock.patch.dict(os.environ, {"FAKE_CODEX_CONFIG": self.path("c.toml")}):
            self.assertEqual(rcs.run_doctor_gate().status, rcs.DOCTOR_OK)
            with mock.patch.dict(os.environ, {"FAKE_DOCTOR": "fail"}):
                self.assertEqual(rcs.run_doctor_gate().status, rcs.DOCTOR_FAILED)

    def test_doctor_gate_skipped_when_codex_absent(self):
        with mock.patch.object(rcs, "resolve_codex", return_value=""):
            self.assertEqual(rcs.run_doctor_gate().status, rcs.DOCTOR_SKIPPED)


@unittest.skipUnless(os.environ.get("TEAMSTER_TEST_CODEX_REAL") == "1" and shutil.which("codex"),
                     "set TEAMSTER_TEST_CODEX_REAL=1 (and have codex on PATH) to run the doctor gate "
                     "against the real binary; it runs in a temp CODEX_HOME and makes no model calls")
class TestRealCodexDoctorGate(TempDirCase):
    stub_doctor_gate = False

    def setUp(self):
        super().setUp()
        self.codex_home = self.path("codex-home")
        os.makedirs(self.codex_home)
        env = mock.patch.dict(os.environ, {"CODEX_HOME": self.codex_home})
        env.start()
        self.addCleanup(env.stop)
        self.config_path = os.path.join(self.codex_home, "config.toml")

    def test_real_doctor_accepts_written_config_and_rejects_a_broken_one(self):
        self.assertTrue(rcs.write_mcp_servers(self.config_path, "hub.example.com:9125"))
        good = _read(self.config_path)
        self.assertIn("[mcp_servers.wms]", good)
        with open(self.config_path, "a", encoding="utf-8") as f:
            f.write("\n[mcp_servers.wms]\nurl = \"duplicate table\"\n")
        self.assertEqual(rcs.run_doctor_gate().status, rcs.DOCTOR_FAILED)
        with open(self.config_path, "w", encoding="utf-8") as f:
            f.write(good)
        self.assertEqual(rcs.run_doctor_gate().status, rcs.DOCTOR_OK)


# ---------------------------------------------------------------------------
# Skills
# ---------------------------------------------------------------------------

class TestInstallSkills(TempDirCase):
    def test_copies_skill_directories(self):
        src = self.path("skills-src")
        os.makedirs(os.path.join(src, "teamster-status"))
        with open(os.path.join(src, "teamster-status", "SKILL.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("---\nname: teamster-status\n---\nbody\n")
        codex_home = self.path("codex-home")
        installed = rcs.install_skills(src, codex_home)
        self.assertEqual(installed, ["teamster-status"])
        self.assertTrue(os.path.exists(os.path.join(codex_home, "skills", "teamster-status", "SKILL.md")))

    def test_overwrites_stale_copy(self):
        src = self.path("skills-src")
        os.makedirs(os.path.join(src, "start"))
        with open(os.path.join(src, "start", "SKILL.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("v2\n")
        codex_home = self.path("codex-home")
        stale_dir = os.path.join(codex_home, "skills", "start")
        os.makedirs(stale_dir)
        with open(os.path.join(stale_dir, "SKILL.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("v1-stale\n")
        with open(os.path.join(stale_dir, "orphan.txt"), "w", encoding="utf-8", newline="\n") as f:
            f.write("should be removed\n")

        rcs.install_skills(src, codex_home)
        self.assertEqual(_read(os.path.join(stale_dir, "SKILL.md")), "v2\n")
        self.assertFalse(os.path.exists(os.path.join(stale_dir, "orphan.txt")))


# ---------------------------------------------------------------------------
# AGENTS.md merge
# ---------------------------------------------------------------------------

class TestMergeCodexAgentsMd(TempDirCase):
    def _teamster_dir_with_protocol(self):
        teamster_dir = self.path("teamster")
        plugin_dir = os.path.join(teamster_dir, "lib", "codex-plugin")
        os.makedirs(plugin_dir)
        real = os.path.join(_HERE, "..", "codex-plugin", "agents-protocol.md")
        with open(real, encoding="utf-8") as f:
            text = f.read()
        with open(os.path.join(plugin_dir, "agents-protocol.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write(text)
        return teamster_dir

    def test_creates_when_absent(self):
        teamster_dir = self._teamster_dir_with_protocol()
        codex_home = self.path("codex-home")
        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        content = _read(os.path.join(codex_home, "AGENTS.md"))
        self.assertIn(rcs.CODEX_AGENTS_MARKER, content)
        self.assertNotIn("Eight Rules", content)
        self.assertFalse(os.path.exists(os.path.join(codex_home, "AGENTS.md.pre-teamster")))

    def test_backs_up_before_write(self):
        teamster_dir = self._teamster_dir_with_protocol()
        codex_home = self.path("codex-home")
        os.makedirs(codex_home)
        original = "# My own Codex notes\n"
        path = os.path.join(codex_home, "AGENTS.md")
        with open(path, "w", encoding="utf-8", newline="\n") as f:
            f.write(original)

        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        self.assertEqual(_read(path + ".pre-teamster"), original)
        merged = _read(path)
        self.assertIn(original, merged)
        self.assertIn(rcs.CODEX_AGENTS_MARKER, merged)

    def _protocol_and_path(self):
        teamster_dir = self._teamster_dir_with_protocol()
        codex_home = self.path("codex-home")
        os.makedirs(codex_home)
        protocol = _read(os.path.join(teamster_dir, "lib", "codex-plugin", "agents-protocol.md"))
        return teamster_dir, codex_home, protocol, os.path.join(codex_home, "AGENTS.md")

    def test_fresh_write_is_delimited(self):
        teamster_dir, codex_home, protocol, path = self._protocol_and_path()
        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        content = _read(path)
        self.assertIn(rcs.AGENTS_BEGIN + "\n", content)
        self.assertTrue(content.rstrip("\n").endswith(rcs.AGENTS_END))
        self.assertIn(protocol.rstrip("\n"), content)

    def test_legacy_exact_text_is_wrapped_in_place(self):
        teamster_dir, codex_home, protocol, path = self._protocol_and_path()
        with open(path, "w", encoding="utf-8", newline="\n") as f:
            f.write("operator head\n" + protocol + "operator tail\n")
        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        content = _read(path)
        self.assertEqual(content.count(rcs.CODEX_AGENTS_MARKER), 1)
        self.assertTrue(content.startswith("operator head\n" + rcs.AGENTS_BEGIN))
        self.assertTrue(content.endswith(rcs.AGENTS_END + "\noperator tail\n"))

    def test_legacy_mismatch_left_unchanged_with_warning(self):
        teamster_dir, codex_home, protocol, path = self._protocol_and_path()
        legacy = rcs.CODEX_AGENTS_MARKER + "\nOLD text\n"
        with open(path, "w", encoding="utf-8", newline="\n") as f:
            f.write(legacy)
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rcs.merge_codex_agents_md(teamster_dir, codex_home)
        self.assertEqual(_read(path), legacy)
        self.assertFalse(os.path.exists(path + ".pre-teamster"))
        self.assertIn(path, err.getvalue())
        self.assertIn("older kit", err.getvalue())
        self.assertIn("delete that section and re-run", err.getvalue())

    def test_delimited_block_updated_in_place_and_rerun_is_noop(self):
        teamster_dir, codex_home, protocol, path = self._protocol_and_path()
        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        first = _read(path)
        for f in os.listdir(codex_home):
            if f.startswith("AGENTS.md."):
                os.remove(os.path.join(codex_home, f))
        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        self.assertEqual(_read(path), first)
        self.assertEqual([f for f in os.listdir(codex_home) if f.startswith("AGENTS.md.")], [])
        with open(os.path.join(teamster_dir, "lib", "codex-plugin", "agents-protocol.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write(rcs.CODEX_AGENTS_MARKER + "\nNEWER text\n")
        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        content = _read(path)
        self.assertIn("NEWER text", content)
        self.assertEqual(content.count(rcs.AGENTS_BEGIN), 1)

    def test_prefers_override_when_present(self):
        teamster_dir = self._teamster_dir_with_protocol()
        codex_home = self.path("codex-home")
        os.makedirs(codex_home)
        agents_path = os.path.join(codex_home, "AGENTS.md")
        override_path = os.path.join(codex_home, "AGENTS.override.md")
        with open(agents_path, "w", encoding="utf-8", newline="\n") as f:
            f.write("# base — should not be touched\n")
        with open(override_path, "w", encoding="utf-8", newline="\n") as f:
            f.write("# operator override\n")

        rcs.merge_codex_agents_md(teamster_dir, codex_home)
        self.assertEqual(_read(agents_path), "# base — should not be touched\n")
        self.assertIn(rcs.CODEX_AGENTS_MARKER, _read(override_path))


class TestAgentsMdEncodings(TempDirCase):
    """AGENTS.md is operator-owned and, on Windows, often not UTF-8: PowerShell
    5.1 `>` writes UTF-16 LE with a BOM and Notepad "ANSI" writes cp1252. A
    BOM-marked file is merged and keeps its encoding; anything else is warned
    about and left byte-identical. Neither may abort the install."""

    TEXT = "# notes \u2014 caf\u00e9\n"

    def _staged(self):
        tdir = self.path("teamster")
        os.makedirs(os.path.join(tdir, "lib", "codex-plugin"))
        with open(os.path.join(tdir, "lib", "codex-plugin", "agents-protocol.md"),
                  "w", encoding="utf-8", newline="\n") as f:
            f.write("## Getting Started with Teamster (Codex)\nprotocol body\n")
        codex_home = self.path("codex-home")
        os.makedirs(codex_home)
        return tdir, codex_home, os.path.join(codex_home, "AGENTS.md")

    def _put(self, path, raw):
        with open(path, "wb") as f:
            f.write(raw)

    def _cases(self):
        text = self.TEXT.replace("\n", "\r\n")
        return {
            "utf-16-le-bom": (b"\xff\xfe" + text.encode("utf-16-le"), ("utf-16-le", b"\xff\xfe")),
            "utf-16-be-bom": (b"\xfe\xff" + text.encode("utf-16-be"), ("utf-16-be", b"\xfe\xff")),
            "utf-8-bom": (b"\xef\xbb\xbf" + text.encode("utf-8"), ("utf-8", b"\xef\xbb\xbf")),
        }

    def test_bom_files_merge(self):
        # UTF-16 is converted to UTF-8 with BOM (Codex ignores UTF-16); UTF-8
        # and UTF-8-BOM keep their encoding exactly.
        for name, (raw, (codec, bom)) in self._cases().items():
            with self.subTest(name):
                shutil.rmtree(self._tmp, ignore_errors=True)
                os.makedirs(self._tmp)
                tdir, codex_home, path = self._staged()
                self._put(path, raw)
                out_io = io.StringIO()
                with contextlib.redirect_stdout(out_io):
                    rcs.merge_codex_agents_md(tdir, codex_home)
                with open(path, "rb") as f:
                    out = f.read()
                if codec.startswith("utf-16"):
                    self.assertEqual(out[:3], b"\xef\xbb\xbf")
                    self.assertIn("NOTE:", out_io.getvalue())
                    self.assertIn("was UTF-16", out_io.getvalue())
                    baks = [f for f in os.listdir(codex_home) if f.endswith(".bak")]
                    self.assertEqual(len(baks), 1)
                    self.assertIn(baks[0], out_io.getvalue())
                    with open(os.path.join(codex_home, baks[0]), "rb") as f:
                        self.assertEqual(f.read(), raw)
                    decoded = out.decode("utf-8-sig")
                else:
                    self.assertEqual(out[:len(bom)], bom)
                    self.assertNotIn("NOTE:", out_io.getvalue())
                    decoded = out[len(bom):].decode(codec)
                self.assertIn("caf\u00e9", decoded)
                self.assertIn(rcs.AGENTS_BEGIN, decoded)
                self.assertIn("protocol body", decoded)
                self.assertNotIn("\x00", decoded)
                with contextlib.redirect_stdout(io.StringIO()):
                    rcs.merge_codex_agents_md(tdir, codex_home)
                with open(path, "rb") as f:
                    self.assertEqual(f.read(), out)

    def test_utf16_file_already_carrying_the_block_is_still_converted(self):
        tdir, codex_home, path = self._staged()
        with contextlib.redirect_stdout(io.StringIO()):
            rcs.merge_codex_agents_md(tdir, codex_home)
        with open(path, encoding="utf-8") as f:
            merged = f.read()
        self._put(path, merged.encode("utf-16"))
        with contextlib.redirect_stdout(io.StringIO()):
            rcs.merge_codex_agents_md(tdir, codex_home)
        with open(path, "rb") as f:
            out = f.read()
        self.assertEqual(out[:3], b"\xef\xbb\xbf")
        self.assertEqual(out.decode("utf-8-sig").count(rcs.AGENTS_BEGIN), 1)

    def test_cp1252_is_warned_and_left_byte_identical(self):
        tdir, codex_home, path = self._staged()
        raw = self.TEXT.encode("cp1252")
        self._put(path, raw)
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rcs.merge_codex_agents_md(tdir, codex_home)
        with open(path, "rb") as f:
            self.assertEqual(f.read(), raw)
        self.assertIn(path, err.getvalue())
        self.assertIn("Re-save it as UTF-8", err.getvalue())
        self.assertEqual([f for f in os.listdir(codex_home) if f.startswith("AGENTS.md.")], [])

    def test_unmerge_removes_block_and_keeps_encoding(self):
        # After merge, UTF-16 inputs are UTF-8-BOM; UTF-8 inputs are unchanged.
        for name, (raw, (codec, bom)) in self._cases().items():
            with self.subTest(name):
                shutil.rmtree(self._tmp, ignore_errors=True)
                os.makedirs(self._tmp)
                tdir, codex_home, path = self._staged()
                self._put(path, raw)
                with contextlib.redirect_stdout(io.StringIO()):
                    rcs.merge_codex_agents_md(tdir, codex_home)
                with open(path, "rb") as f:
                    merged = f.read()
                self.assertEqual(rcs.unmerge_codex_agents_md(tdir, codex_home), "removed")
                with open(path, "rb") as f:
                    out = f.read()
                self.assertEqual(out[:3], merged[:3])
                decoded = out.decode("utf-8-sig")
                self.assertNotIn(rcs.AGENTS_BEGIN, decoded)
                self.assertIn("caf\u00e9", decoded)

    def test_unmerge_leaves_a_utf16_file_in_utf16(self):
        # Removing our block from a file Codex cannot read changes nothing for
        # Codex, so the operator's encoding is preserved.
        tdir, codex_home, path = self._staged()
        block = rcs.AGENTS_BEGIN + "\nprotocol body\n" + rcs.AGENTS_END + "\n"
        raw = ("operator \u2014 notes\r\n" + block).encode("utf-16")
        self._put(path, raw)
        self.assertEqual(rcs.unmerge_codex_agents_md(tdir, codex_home), "removed")
        with open(path, "rb") as f:
            out = f.read()
        self.assertEqual(out[:2], b"\xff\xfe")
        self.assertNotIn(rcs.AGENTS_BEGIN, out.decode("utf-16"))
        self.assertIn("operator \u2014 notes", out.decode("utf-16"))

    def test_crlf_line_endings_are_preserved(self):
        for name, enc in (("utf-8", "utf-8"), ("utf-8-bom", "utf-8-sig"), ("utf-16", "utf-16")):
            with self.subTest(name):
                shutil.rmtree(self._tmp, ignore_errors=True)
                os.makedirs(self._tmp)
                tdir, codex_home, path = self._staged()
                self._put(path, "line one\r\nline two\r\n".encode(enc))
                with contextlib.redirect_stdout(io.StringIO()):
                    rcs.merge_codex_agents_md(tdir, codex_home)
                with open(path, "rb") as f:
                    data = f.read().decode("utf-8-sig" if name != "utf-16" else "utf-8-sig")
                self.assertNotRegex(data, r"(?<!\r)\n")
                self.assertIn(rcs.AGENTS_BEGIN + "\r\n", data)
                self.assertEqual(rcs.unmerge_codex_agents_md(tdir, codex_home), "removed")
                with open(path, "rb") as f:
                    data = f.read().decode("utf-8-sig")
                self.assertNotRegex(data, r"(?<!\r)\n")
                self.assertIn("line one\r\nline two\r\n", data)

    def test_lf_file_stays_lf(self):
        tdir, codex_home, path = self._staged()
        self._put(path, b"line one\nline two\n")
        rcs.merge_codex_agents_md(tdir, codex_home)
        with open(path, "rb") as f:
            self.assertNotIn(b"\r", f.read())

    def test_unmerge_cp1252_warns_and_leaves_file(self):
        tdir, codex_home, path = self._staged()
        raw = self.TEXT.encode("cp1252")
        self._put(path, raw)
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            status = rcs.unmerge_codex_agents_md(tdir, codex_home)
        self.assertEqual(status, "partial")
        self.assertIn("Re-save it as UTF-8", err.getvalue())
        with open(path, "rb") as f:
            self.assertEqual(f.read(), raw)

    def test_skip_is_reported_in_the_final_status_output(self):
        tdir, codex_home, path = self._staged()
        self._put(path, self.TEXT.encode("cp1252"))
        argv = ["remote-codex-setup.py", "--server", "hub:9125", "--teamster-dir", tdir]
        proc = mock.Mock(stdout=b"codex-cli 0.174.0", stderr=b"")
        out = io.StringIO()
        with mock.patch.object(sys, "argv", argv), \
                mock.patch.dict(os.environ, {"CODEX_HOME": codex_home}), \
                mock.patch.object(rcs, "resolve_codex", return_value="codex"), \
                mock.patch.object(rcs.subprocess, "run", return_value=proc), \
                mock.patch.object(rcs, "hooks_list", return_value=None), \
                contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(rcs.main(), 0)
        lines = out.getvalue().splitlines()
        self.assertIn("CODEX_AGENTS_MD=skipped-not-utf8", lines)
        self.assertTrue(any(l.startswith("WARNING: AGENTS.md was NOT merged") for l in lines))
        self.assertLess(lines.index("CODEX_AGENTS_MD=skipped-not-utf8"), lines.index("CODEX_STATUS=wired"))

    def test_clean_install_has_no_skip_line(self):
        tdir, codex_home, path = self._staged()
        argv = ["remote-codex-setup.py", "--server", "hub:9125", "--teamster-dir", tdir]
        proc = mock.Mock(stdout=b"codex-cli 0.174.0", stderr=b"")
        out = io.StringIO()
        with mock.patch.object(sys, "argv", argv), \
                mock.patch.dict(os.environ, {"CODEX_HOME": codex_home}), \
                mock.patch.object(rcs, "resolve_codex", return_value="codex"), \
                mock.patch.object(rcs.subprocess, "run", return_value=proc), \
                mock.patch.object(rcs, "hooks_list", return_value=None), \
                contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(rcs.main(), 0)
        self.assertNotIn("CODEX_AGENTS_MD", out.getvalue())

    def test_install_completes_and_writes_hooks_despite_non_utf8_agents_md(self):
        for name, raw in (("cp1252", self.TEXT.encode("cp1252")),
                          ("utf-16", self.TEXT.encode("utf-16"))):
            with self.subTest(name):
                shutil.rmtree(self._tmp, ignore_errors=True)
                os.makedirs(self._tmp)
                tdir, codex_home, path = self._staged()
                self._put(path, raw)
                argv = ["remote-codex-setup.py", "--server", "hub:9125", "--teamster-dir", tdir]
                proc = mock.Mock(stdout=b"codex-cli 0.174.0", stderr=b"")
                out, err = io.StringIO(), io.StringIO()
                with mock.patch.object(sys, "argv", argv), \
                        mock.patch.dict(os.environ, {"CODEX_HOME": codex_home}), \
                        mock.patch.object(rcs, "resolve_codex", return_value="codex"), \
                        mock.patch.object(rcs.subprocess, "run", return_value=proc), \
                        mock.patch.object(rcs, "hooks_list", return_value=None), \
                        contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    rc = rcs.main()
                self.assertEqual(rc, 0, err.getvalue())
                self.assertIn("CODEX_STATUS=wired", out.getvalue())
                self.assertIn("[[hooks.Stop]]", _read(os.path.join(codex_home, "config.toml")))
                if name == "cp1252":
                    with open(path, "rb") as f:
                        self.assertEqual(f.read(), raw)
                    self.assertIn("Re-save it as UTF-8", err.getvalue())
                else:
                    with open(path, "rb") as f:
                        data = f.read()
                    self.assertEqual(data[:3], b"\xef\xbb\xbf")
                    self.assertIn(rcs.AGENTS_BEGIN, data.decode("utf-8-sig"))
                    self.assertIn("was UTF-16", out.getvalue())


# ---------------------------------------------------------------------------
# CODEX_HOME resolution

# ---------------------------------------------------------------------------

class TestDefaultConfigPath(unittest.TestCase):
    def test_uses_codex_home_env_when_set(self):
        old = os.environ.get("CODEX_HOME")
        try:
            os.environ["CODEX_HOME"] = "/opt/codexhome"
            self.assertEqual(rcs.default_config_path("/home/x"), os.path.join("/opt/codexhome", "config.toml"))
        finally:
            if old is None:
                os.environ.pop("CODEX_HOME", None)
            else:
                os.environ["CODEX_HOME"] = old

    def test_defaults_to_dot_codex_under_home(self):
        old = os.environ.pop("CODEX_HOME", None)
        try:
            self.assertEqual(rcs.default_config_path("/home/x"), os.path.join("/home/x", ".codex", "config.toml"))
        finally:
            if old is not None:
                os.environ["CODEX_HOME"] = old


class TestWindowsFloor(unittest.TestCase):
    def test_parse_codex_version(self):
        self.assertEqual(rcs.parse_codex_version("codex-cli 0.174.0\n"), (0, 174, 0))
        self.assertEqual(rcs.parse_codex_version("codex-cli 0.175.2-alpha.3"), (0, 175, 2))
        self.assertIsNone(rcs.parse_codex_version(""))
        self.assertIsNone(rcs.parse_codex_version("codex-cli unknown"))

    def test_floor_error(self):
        self.assertEqual(rcs.windows_floor_error("codex-cli 0.174.0"), "")
        self.assertEqual(rcs.windows_floor_error("codex-cli 0.200.1"), "")
        self.assertIn("0.173.9", rcs.windows_floor_error("codex-cli 0.173.9"))
        self.assertIn("0.174.0", rcs.windows_floor_error("codex-cli 0.137.0"))
        self.assertIn("cannot read", rcs.windows_floor_error(""))


class TestMainFloor(TempDirCase):
    def _run(self, version_out, windows, extra=()):
        argv = ["remote-codex-setup.py", "--server", "hub:9125",
                "--teamster-dir", self.path("teamster")] + list(extra)
        proc = mock.Mock(stdout=version_out.encode(), stderr=b"")
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.object(sys, "argv", argv), \
                mock.patch.object(rcs, "_is_windows", return_value=windows), \
                mock.patch.object(rcs, "resolve_codex", return_value="codex"), \
                mock.patch.object(rcs.subprocess, "run", return_value=proc), \
                mock.patch.object(rcs, "default_config_path", return_value=self.path("c", "config.toml")), \
                mock.patch.object(rcs, "write_mcp_servers") as mcp, \
                mock.patch.object(rcs, "merge_codex_agents_md"), \
                mock.patch.object(rcs, "write_hooks") as hooks, \
                contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = rcs.main()
        return rc, out.getvalue(), err.getvalue(), mcp, hooks

    def test_windows_old_codex_refused_without_writing(self):
        rc, out, err, mcp, hooks = self._run("codex-cli 0.173.0", True)
        self.assertEqual(rc, rcs.EXIT_CODEX_REFUSED)
        self.assertIn("CODEX_STATUS=refused", out)
        self.assertIn("0.174.0", err)
        mcp.assert_not_called()
        hooks.assert_not_called()

    def test_unreadable_version_message_says_what_to_do(self):
        self.assertIn("codex --version", rcs.windows_floor_error(""))

    def test_version_read_from_stderr_when_stdout_empty(self):
        proc = mock.Mock(stdout=b"", stderr=b"codex-cli 0.174.0")
        argv = ["remote-codex-setup.py", "--server", "h:1", "--teamster-dir", self.path("t"), "--check-only"]
        out = io.StringIO()
        with mock.patch.object(sys, "argv", argv), \
                mock.patch.object(rcs, "_is_windows", return_value=True), \
                mock.patch.object(rcs, "resolve_codex", return_value="codex"), \
                mock.patch.object(rcs.subprocess, "run", return_value=proc), \
                contextlib.redirect_stdout(out):
            self.assertEqual(rcs.main(), 0)

    def test_windows_unreadable_version_refused(self):
        rc, out, _, mcp, _ = self._run("", True)
        self.assertEqual(rc, rcs.EXIT_CODEX_REFUSED)
        mcp.assert_not_called()

    def test_windows_at_floor_wires(self):
        rc, out, _, mcp, hooks = self._run("codex-cli 0.174.0", True)
        self.assertEqual(rc, 0)
        self.assertIn("CODEX_STATUS=wired", out)
        mcp.assert_called_once()
        hooks.assert_called_once()

    def test_posix_old_codex_unchanged(self):
        rc, out, _, mcp, _ = self._run("codex-cli 0.137.0", False)
        self.assertEqual(rc, 0)
        self.assertIn("CODEX_STATUS=wired", out)
        mcp.assert_called_once()

    def test_launcher_path_argument_becomes_command_windows(self):
        launcher = "C:\\teamster\\bin\\codex-hook.cmd"
        _, _, _, _, hooks = self._run("codex-cli 0.174.0", True,
                                      ["--hook-launcher-windows", launcher])
        specs = hooks.call_args[0][1]
        self.assertTrue(specs)
        for spec in specs:
            self.assertEqual(spec["command_windows"], launcher)


class TestCheckOnly(TestMainFloor):
    def test_check_only_writes_nothing_and_reports_wired(self):
        rc, out, _, mcp, hooks = self._run("codex-cli 0.174.0", True, ["--check-only"])
        self.assertEqual(rc, 0)
        self.assertIn("CODEX_STATUS=wired", out)
        mcp.assert_not_called()
        hooks.assert_not_called()

    def test_check_only_applies_floor(self):
        rc, out, err, mcp, _ = self._run("codex-cli 0.150.0", True, ["--check-only"])
        self.assertEqual(rc, rcs.EXIT_CODEX_REFUSED)
        self.assertTrue(err.startswith("FLOOR:"))
        mcp.assert_not_called()

    def test_check_only_absent_codex_skips(self):
        argv = ["remote-codex-setup.py", "--server", "h:1", "--teamster-dir", self.path("t"), "--check-only"]
        out = io.StringIO()
        with mock.patch.object(sys, "argv", argv), \
                mock.patch.object(rcs, "resolve_codex", return_value=""), \
                contextlib.redirect_stdout(out):
            self.assertEqual(rcs.main(), 0)
        self.assertIn("CODEX_STATUS=skipped", out.getvalue())


class TestUninstall(TempDirCase):
    def _install(self):
        home = self.path("home")
        codex_home = os.path.join(home, ".codex")
        tdir = self.path("teamster")
        os.makedirs(os.path.join(tdir, "lib", "codex-plugin", "skills", "teamster-status"))
        with open(os.path.join(tdir, "lib", "codex-plugin", "skills", "teamster-status", "SKILL.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("skill")
        with open(os.path.join(tdir, "lib", "codex-plugin", "agents-protocol.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("## Getting Started with Teamster (Codex)\nprotocol body\n")
        os.makedirs(codex_home)
        config = os.path.join(codex_home, "config.toml")
        with open(config, "w", encoding="utf-8", newline="\n") as f:
            f.write('model = "x"\n[mcp_servers.mine]\nurl = "http://mine"\n')
        with open(os.path.join(codex_home, "AGENTS.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("operator notes\n")
        specs = rcs.teamster_hook_specs(tdir, "/usr/bin/python3")
        with mock.patch.object(rcs, "run_doctor_gate", return_value=rcs.DoctorResult(rcs.DOCTOR_OK, "")):
            rcs.write_mcp_servers(config, "hub:9125")
            rcs.write_otel_config(config, "production", "http://hub:4318/")
            rcs.write_hooks(config, specs)
        rcs.install_skills(os.path.join(tdir, "lib", "codex-plugin", "skills"), codex_home)
        rcs.merge_codex_agents_md(tdir, codex_home)
        return home, codex_home, tdir, config

    def _uninstall(self, home, tdir):
        argv = ["remote-codex-setup.py", "--server", "hub:9125", "--teamster-dir", tdir, "--uninstall"]
        out = io.StringIO()
        with mock.patch.object(sys, "argv", argv), \
                mock.patch.dict(os.environ, {"CODEX_HOME": os.path.join(home, ".codex")}), \
                mock.patch.object(rcs, "run_doctor_gate", return_value=rcs.DoctorResult(rcs.DOCTOR_OK, "")), \
                contextlib.redirect_stdout(out):
            rc = rcs.main()
        return rc, out.getvalue()

    def test_uninstall_removes_only_teamster_content(self):
        home, codex_home, tdir, config = self._install()
        self.assertIn("teamster:hooks", _read(config))
        rc, out = self._uninstall(home, tdir)
        self.assertEqual(rc, 0)
        self.assertIn("CODEX_STATUS=removed", out)
        content = _read(config)
        self.assertNotIn("teamster:", content)
        self.assertIn('model = "x"', content)
        self.assertIn("[mcp_servers.mine]", content)
        self.assertEqual(_read(os.path.join(codex_home, "AGENTS.md")).strip(), "operator notes")
        self.assertFalse(os.path.exists(os.path.join(codex_home, "skills", "teamster-status")))

    def test_legacy_text_uninstall_removes_exact_match(self):
        home, codex_home, tdir, _ = self._install()
        agents = os.path.join(codex_home, "AGENTS.md")
        with open(agents, "w", encoding="utf-8") as f:
            f.write("operator notes\n## Getting Started with Teamster (Codex)\nprotocol body\n")
        rc, out = self._uninstall(home, tdir)
        self.assertIn("CODEX_STATUS=removed", out)
        self.assertEqual(_read(agents).strip(), "operator notes")

    def test_version_skewed_delimited_block_removed(self):
        home, codex_home, tdir, _ = self._install()
        with open(os.path.join(tdir, "lib", "codex-plugin", "agents-protocol.md"), "w", encoding="utf-8", newline="\n") as f:
            f.write("## Getting Started with Teamster (Codex)\nNEW staged text\n")
        rc, out = self._uninstall(home, tdir)
        self.assertIn("CODEX_STATUS=removed", out)
        self.assertEqual(_read(os.path.join(codex_home, "AGENTS.md")).strip(), "operator notes")

    def test_legacy_mismatch_reports_partial_and_keeps_text(self):
        home, codex_home, tdir, _ = self._install()
        agents = os.path.join(codex_home, "AGENTS.md")
        with open(agents, "w", encoding="utf-8") as f:
            f.write("## Getting Started with Teamster (Codex)\nOLD text\n")
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rc, out = self._uninstall(home, tdir)
        self.assertEqual(rc, 0)
        self.assertIn("CODEX_STATUS=partial", out)
        self.assertIn("remove that section by hand", err.getvalue())
        self.assertIn("OLD text", _read(agents))

    def test_uninstall_is_idempotent(self):
        home, _, tdir, config = self._install()
        self._uninstall(home, tdir)
        before = _read(config)
        rc, out = self._uninstall(home, tdir)
        self.assertEqual(rc, 0)
        self.assertEqual(_read(config), before)
        self.assertIn("CODEX_STATUS=removed", out)

    def test_uninstall_without_codex_config_succeeds(self):
        rc, out = self._uninstall(self.path("nohome"), self.path("nostage"))
        self.assertEqual(rc, 0)
        self.assertIn("CODEX_STATUS=removed", out)


if __name__ == "__main__":
    unittest.main()
