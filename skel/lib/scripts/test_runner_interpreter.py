"""Guards the venv condition scripts/test-python.sh sets up, so it cannot
quietly become a second copy of the system-interpreter run."""
import os
import shutil
import sys
import unittest


IN_VENV = sys.prefix != sys.base_prefix
RUNNER = os.environ.get("TEAMSTER_TEST_VENV_RUNNER") == "1"


class RunnerEnvTest(unittest.TestCase):
    def test_a_venv_run_comes_from_the_runner(self):
        if IN_VENV and not RUNNER:
            self.fail("running in a venv without TEAMSTER_TEST_VENV_RUNNER=1: "
                      "the runner stopped exporting it, so the guard below would skip silently")


@unittest.skipUnless(RUNNER, "only meaningful under scripts/test-python.sh")
class RunnerInterpreterTest(unittest.TestCase):
    def test_runs_under_a_venv_that_is_not_the_path_python3(self):
        self.assertNotEqual(sys.prefix, sys.base_prefix)
        path_python = shutil.which("python3")
        if path_python:
            self.assertNotEqual(os.path.abspath(sys.executable), os.path.abspath(path_python))


if __name__ == "__main__":
    unittest.main()
