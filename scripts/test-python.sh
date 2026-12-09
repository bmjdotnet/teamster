#!/usr/bin/env bash
# Runs the skel/lib/scripts Python unit tests. Shared by CI
# (.github/workflows/python-windows.yml) and tm flight-check's py-test gate.
# Contract: run from the repo root, no arguments, exit 0 = every test passed.
#
# The suite runs once, under a throwaway venv built from the chosen interpreter
# (PYTHON, else python3, else python). Installer scripts resolve their own
# interpreter from PATH, so a suite run directly under the PATH python cannot
# see a test that assumes sys.executable is that python. The venv has no pip:
# the suite is stdlib-only. If the venv cannot be built the run fails.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../skel/lib/scripts"

while IFS= read -r v; do
  case "$v" in TEAMSTER_TEST_*) ;; *) unset "$v" ;; esac
done < <(compgen -e | grep '^TEAMSTER_' || true)
unset VIRTUAL_ENV PYTHONHOME PYTHONPATH
export TEAMSTER_HOOK_SERVER_URL="http://127.0.0.1:9/dead"
export PYTHONUTF8=""
export TEAMSTER_TEST_VENV_RUNNER=1

if [ -n "${PYTHON:-}" ]; then
  py="$PYTHON"
elif command -v python3 >/dev/null 2>&1 && python3 -c 'import sys' >/dev/null 2>&1; then
  py=python3
else
  py=python
fi

tmp=""
trap '[ -z "$tmp" ] || rm -rf "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
tmp="$(mktemp -d "${TMPDIR:-/tmp}/teamster-pytest-venv.XXXXXX")"

if ! venv_err="$("$py" -m venv --without-pip "$tmp/venv" 2>&1)"; then
  echo "py-test: cannot create a venv with '$py -m venv --without-pip' (is the venv module, e.g. python3-venv, installed?): $(printf '%s' "$venv_err" | tail -3)" >&2
  exit 1
fi
if [ -x "$tmp/venv/bin/python" ]; then
  venv_py="$tmp/venv/bin/python"
elif [ -f "$tmp/venv/Scripts/python.exe" ]; then
  venv_py="$tmp/venv/Scripts/python.exe"
else
  echo "py-test: venv created but has no interpreter under bin/ or Scripts/" >&2
  exit 1
fi
if ! "$venv_py" -c 'import sys' >/dev/null 2>&1; then
  echo "py-test: the venv interpreter $venv_py cannot run" >&2
  exit 1
fi

"$venv_py" - <<'PY'
import sys
import unittest

print("== python: %s (base %s) %s" % (sys.executable, sys.base_prefix, sys.version.split()[0]), flush=True)
if sys.prefix == sys.base_prefix:
    sys.exit("the suite must run under a venv interpreter (sys.prefix == sys.base_prefix); refusing to test the base interpreter")

# Modules that drive bash/sh stubs, installrunner.sh, remote-setup.sh,
# install-remote.sh or AF_UNIX sockets. Windows installs go through
# remote-setup.py and win_tasks.py instead. Each is reported as skipped
# with its reason, never dropped silently.
SKIP_ON_WINDOWS = {
    "test_remote_basedir": "runs lib/installrunner.sh and remote-setup.sh under bash with /bin/sh stubs",
    "test_remote_claude_md": "runs lib/installrunner.sh and remote-setup.sh under bash with /bin/sh stubs",
    "test_plugin_prune": "drives installrunner.sh and install-remote.sh through bash, ssh and scp stubs",
    "test_statusline_port": "compares against teamster-statusline.sh using sh stubs and chmod",
    "test_statusline_session": "runs teamster-statusline.sh under bash and needs jq",
    "test_codex_context_subscriber": "uses socket.AF_UNIX, absent from Windows Python",
    "test_install_remote_windows": "runs install-remote.sh under bash with #!/bin/bash ssh/scp stubs",
}

# Single tests or whole classes (id prefix ending in ".") that cannot run
# on a Windows runner, inside modules that otherwise can.
SKIP_TESTS_ON_WINDOWS = {
    "test_remote_claude_setup.PythonAndShellTest.test_git_bash_is_never_reported_off_windows":
        "asserts the off-Windows branch; on Windows the existing file it names is a valid Git Bash",
}

def skip_reason(tid):
    for key, reason in SKIP_TESTS_ON_WINDOWS.items():
        if tid == key or (key.endswith(".") and tid.startswith(key)):
            return reason
    return None

# Expected failures, strict: a listed test that starts passing fails
# the run (unexpected success), so the entry must then be removed.
KNOWN_FAILURES = {}

def flatten(suite):
    for item in suite:
        if isinstance(item, unittest.TestSuite):
            yield from flatten(item)
        else:
            yield item

def skipped(test, reason):
    class _Skipped(unittest.TestCase):
        def runTest(self):
            self.skipTest(reason)
    case = _Skipped()
    case.id = lambda: test.id()
    case.shortDescription = lambda: test.id()
    return case

suite = unittest.TestSuite()
for test in flatten(unittest.defaultTestLoader.discover(".", pattern="test_*.py")):
    module = type(test).__module__
    tid = test.id()
    if sys.platform == "win32" and module in SKIP_ON_WINDOWS:
        suite.addTest(skipped(test, "skipped on Windows: " + SKIP_ON_WINDOWS[module]))
    elif sys.platform == "win32" and skip_reason(tid):
        suite.addTest(skipped(test, "skipped on Windows: " + skip_reason(tid)))
    elif tid in KNOWN_FAILURES:
        test.__unittest_expecting_failure__ = True
        suite.addTest(test)
    else:
        suite.addTest(test)

stale = [k for k in SKIP_TESTS_ON_WINDOWS
         if not any(t.id() == k or (k.endswith(".") and t.id().startswith(k)) for t in flatten(suite))]
if stale:
    sys.exit("SKIP_TESTS_ON_WINDOWS entries match no test (renamed or removed?): %s" % stale)

result = unittest.TextTestRunner(verbosity=1).run(suite)
sys.exit(0 if result.wasSuccessful() else 1)
PY
