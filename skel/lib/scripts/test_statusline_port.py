"""teamster-statusline.py against the script it replaces, teamster-statusline.sh.

A differential test: the same payloads go to both implementations and what each posts
and renders is compared. It is only worth anything if some cases make the two
DISAGREE on purpose (marked DIFFERS, each asserting the new behaviour) and if the
equal cases include the ones a plain translation gets wrong: an empty object is
present to `jq -e`, 0 and "" survive `//`, a present-but-null field is defaulted.
It needs jq to run the old script, and it FAILS rather than skips without it: a
skipped differential test is a check that cannot fail.

Also failure injection on the port: every failure must leave a line in
var/hook-errors.log AND still render.
"""
import http.server
import json
import os
import shutil
import socketserver
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
OLD = os.path.join(HERE, "teamster-statusline.sh")
LOG_WINDOW = 300  # the port's throttle window
NEW = os.environ.get("STATUSLINE_UNDER_TEST") or os.path.join(HERE, "teamster-statusline.py")  # override: prove a mutant goes red

CURL_STUB = """#!/bin/sh
cat >> "{root}/old-posts.jsonl"
echo >> "{root}/old-posts.jsonl"
exit 0
"""

CHAIN = """#!/bin/sh
printf 'CHAIN argc=%s' "$#"
for a in "$@"; do printf ' [%s]' "$a"; done
printf ' stdin=%s\\n' "$(cat)"
"""


class Hookd:
    """A /context listener recording POST bodies; mode shapes its answers."""

    def __init__(self, mode="ok"):
        self.bodies, self.mode = [], mode
        outer = self

        class H(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                n = int(self.headers.get("Content-Length") or 0)
                outer.bodies.append(json.loads(self.rfile.read(n) or b"{}"))
                if outer.mode == "hang":
                    time.sleep(8)
                code = 400 if outer.mode == "reject" else 200
                self.send_response(code)
                self.end_headers()
                try:
                    self.wfile.write(b'{"error":"bad int64"}' if code == 400 else b"{}")
                except Exception:
                    pass

            def log_message(self, *a):
                pass

        class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
            daemon_threads = True

        self.srv = S(("127.0.0.1", 0), H)
        self.url = "http://127.0.0.1:%d/event" % self.srv.server_address[1]
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def close(self):
        self.srv.shutdown()
        self.srv.server_close()


class Base(unittest.TestCase):
    def setUp(self):
        if not shutil.which("jq"):
            self.fail("jq is required to run the old script this test compares against; "
                      "a differential test that skips cannot fail")
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root, True)
        self.bin = os.path.join(self.root, "bin")
        os.makedirs(self.bin)
        stub = os.path.join(self.bin, "curl")
        with open(stub, "w") as f:
            f.write(CURL_STUB.format(root=self.root))
        os.chmod(stub, 0o755)
        self.chain = os.path.join(self.root, "chain.sh")
        with open(self.chain, "w") as f:
            f.write(CHAIN)
        os.chmod(self.chain, 0o755)
        self.base = os.path.join(self.root, "base")
        os.makedirs(self.base)

    def env(self, url, extra=None, path=None):
        e = {"PATH": path or (self.bin + os.pathsep + "/usr/bin:/bin"), "HOME": self.root,
             "TEAMSTER_HOST": "h1", "TEAMSTER_BASEDIR": self.base, "TEAMSTER_HOOK_SERVER_URL": url}
        e.update(extra or {})
        return e

    def log_lines(self):
        p = os.path.join(self.base, "var", "hook-errors.log")
        if not os.path.exists(p):
            return []
        with open(p) as f:
            return [json.loads(l) for l in f if l.strip()]

    def old(self, payload, extra=None, path=None, cwd=None):
        text = payload if isinstance(payload, str) else json.dumps(payload)
        p = os.path.join(self.root, "old-posts.jsonl")
        if os.path.exists(p):
            os.remove(p)
        # The old script backgrounds one curl per post and exits; those curls stay
        # in its process group, so wait for the group to empty rather than a fixed
        # time, or a loaded host reads the posts before they have all landed.
        proc = subprocess.Popen(["bash", OLD], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True, start_new_session=True,
                                env=self.env("http://127.0.0.1:1/event", extra, path), cwd=cwd)
        stdout, _ = proc.communicate(text, timeout=15)
        deadline = time.time() + 15
        while True:
            try:
                os.killpg(proc.pid, 0)
            except ProcessLookupError:
                break
            if time.time() > deadline:
                self.fail("the old script's background posts did not finish within 15 s")
            time.sleep(0.05)
        posts = []
        if os.path.exists(p):
            with open(p) as f:
                posts = [json.loads(l) for l in f if l.strip()]
        return stdout, posts

    def new(self, payload, extra=None, path=None, cwd=None, hookd="ok", want=None, script=NEW):
        h = Hookd(hookd)
        self.addCleanup(h.close)
        text = payload if isinstance(payload, str) else json.dumps(payload)
        t0 = time.time()
        r = subprocess.run([sys.executable, script], input=text, text=True, capture_output=True,
                           timeout=15, env=self.env(h.url, extra, path), cwd=cwd)
        elapsed = time.time() - t0
        deadline = time.time() + 3
        while time.time() < deadline and (want is None or len(h.bodies) < want):
            time.sleep(0.05)
            if want is None and h.bodies:
                break
        time.sleep(0.2)
        return r.stdout, list(h.bodies), elapsed, r


class Differential(Base):
    def same(self, payload, extra=None, path_old=None, path_new=None):
        ostdout, oposts = self.old(payload, extra, path_old)
        nstdout, nposts, _, _ = self.new(payload, extra, path_new, want=len(oposts))
        # The old script's posts run concurrently, so their order is arbitrary;
        # the port posts in order, and its order is what callers assert on.
        key = lambda b: json.dumps(b, sort_keys=True)
        self.assertEqual(sorted(oposts, key=key), sorted(nposts, key=key), "posted bodies differ")
        self.assertEqual(ostdout, nstdout, "rendered line differs")
        return ostdout, nposts

    FULL = {"session_id": "s1", "cost": {"total_cost_usd": 1.5}, "context_window": {
        "context_window_size": 200000, "used_percentage": 12.5, "total_input_tokens": 25000,
        "current_usage": {"cache_read_input_tokens": 10, "cache_creation_input_tokens": 20, "output_tokens": 30}}}

    def test_full_main_payload(self):
        out, posts = self.same(self.FULL)
        self.assertEqual(len(posts), 1)
        self.assertEqual(out, "ctx 12.5%\n")

    def test_empty_context_window_is_still_main(self):
        # jq -e '.context_window' is true for {}; `if d.get(...)` would not be.
        out, posts = self.same({"session_id": "s1", "context_window": {}})
        self.assertEqual(len(posts), 1, "an empty context_window must still be reported")
        self.assertEqual(out, "ctx 0%\n")

    def test_null_and_false_slots_are_neither(self):
        for v in (None, False):
            out, posts = self.same({"session_id": "s1", "context_window": v})
            self.assertEqual((out, posts), ("", []))

    def test_null_false_zero_and_empty_string_fields(self):
        cw = {"context_window_size": None, "used_percentage": False, "total_input_tokens": 0,
              "current_usage": {"cache_read_input_tokens": "", "output_tokens": None}}
        _, posts = self.same({"session_id": "s1", "context_window": cw})
        b = posts[0]
        self.assertEqual((b["context_window_size"], b["used_percentage"], b["total_input_tokens"]), (0, 0, 0))
        self.assertEqual(json.loads(b["statusline_json"])["cache_read_input_tokens"], "",
                         '"" must survive // (it would not under Python `or`)')

    def test_floats_and_missing_cost(self):
        self.same({"session_id": "s1", "context_window": {"used_percentage": 12.0, "context_window_size": 1e3}})
        self.same({"session_id": "s1", "cost": None, "context_window": {"used_percentage": 100.00}})

    def test_session_id_from_env_and_numeric(self):
        self.same({"context_window": {"used_percentage": 1}}, extra={"TEAMSTER_SESSION_ID": "from-env"})
        _, posts = self.same({"session_id": 5, "context_window": {"used_percentage": 1}})
        self.assertEqual(posts[0]["session_id"], "5")

    def test_subagent_tasks(self):
        tasks = [{"name": "a", "contextWindowSize": 200, "tokenCount": 50, "model": "m", "status": "idle"},
                 {"name": "", "tokenCount": 1}, {"name": None}, {"name": "zero", "contextWindowSize": 0, "tokenCount": 5},
                 {"name": "over", "contextWindowSize": 100, "tokenCount": 150}, {"name": "third", "contextWindowSize": 3, "tokenCount": 1}]
        _, posts = self.same({"session_id": "s1", "tasks": tasks})
        self.assertEqual([p["agent_name"] for p in posts], ["@a", "@zero", "@over", "@third"])

    def test_empty_tasks_and_non_array_tasks_are_slot_but_post_nothing(self):
        for t in ([], {}, "x"):
            out, posts = self.same({"session_id": "s1", "tasks": t})
            self.assertEqual((out, posts), ("", []))

    def test_both_slots_main_wins_for_posting(self):
        self.same(dict(self.FULL, tasks=[{"name": "a"}]))

    def test_chain_quoted_arguments_are_not_unquoted(self):
        chain = '%s --fmt "a b"' % self.chain
        out, _ = self.same(self.FULL, extra={"TEAMSTER_STATUSLINE_CHAIN": chain})
        self.assertIn('argc=3 [--fmt] ["a] [b"]', out)

    def test_subagent_slot_uses_its_own_chain(self):
        out, _ = self.same({"session_id": "s1", "tasks": []},
                           extra={"TEAMSTER_STATUSLINE_CHAIN": "/nonexistent",
                                  "TEAMSTER_SUBAGENT_STATUSLINE_CHAIN": self.chain})
        self.assertIn("CHAIN argc=0", out)

    def test_empty_and_unparseable_input(self):
        self.assertEqual(self.same("")[0], "")
        self.assertEqual(self.same("not json")[0], "")

    # ---- cases where the two DIFFER on purpose; each asserts the new behaviour ----

    def test_DIFFERS_without_jq_the_old_script_is_mute_and_the_port_is_not(self):
        nojq = os.path.join(self.root, "nojq")
        os.makedirs(nojq)
        for t in ("bash", "cat", "hostname", "env", "sh"):
            src = shutil.which(t)
            if src:
                os.symlink(src, os.path.join(nojq, t))
        shutil.copy(os.path.join(self.bin, "curl"), os.path.join(nojq, "curl"))
        os.symlink(sys.executable, os.path.join(nojq, "python3"))
        ostdout, oposts = self.old(self.FULL, path=nojq)
        self.assertEqual((ostdout, oposts), ("", []), "this is the defect: no jq, no report, blank line")
        nstdout, nposts, _, _ = self.new(self.FULL, path=nojq, want=1)
        self.assertEqual(len(nposts), 1)
        self.assertEqual(nstdout, "ctx 12.5%\n")

    def test_DIFFERS_no_session_id_posts_nothing_but_now_says_so(self):
        _, oposts = self.old({"context_window": {"used_percentage": 1}})
        out, nposts, _, _ = self.new({"context_window": {"used_percentage": 1}})
        self.assertEqual((oposts, nposts), ([], []))
        self.assertEqual(out, "ctx 1%\n")
        self.assertEqual([l["error_type"] for l in self.log_lines()], ["statusline_no_session_id"])

    def test_DIFFERS_non_object_intermediate_logs_instead_of_failing_silently(self):
        payload = {"session_id": "s1", "cost": "oops", "context_window": {"used_percentage": 2}}
        _, oposts = self.old(payload)
        _, nposts, _, _ = self.new(payload)
        self.assertEqual((oposts, nposts), ([], []))
        self.assertEqual([l["error_type"] for l in self.log_lines()], ["statusline_bad_payload"])

    def test_DIFFERS_tasks_object_is_not_iterated(self):
        payload = {"session_id": "s1", "tasks": {"k": {"name": "viaobject"}}}
        _, oposts = self.old(payload)
        _, nposts, _, _ = self.new(payload)
        self.assertEqual([p["agent_name"] for p in oposts], ["@viaobject"], "jq iterates object values")
        self.assertEqual(nposts, [], "the port only reads the documented array")

    def test_DIFFERS_glob_in_chain_value_is_not_expanded(self):
        d = os.path.join(self.root, "g")
        os.makedirs(d)
        for n in ("f1", "f2"):
            open(os.path.join(d, n), "w").close()
        chain = "%s *" % self.chain
        oout, _ = self.old(self.FULL, extra={"TEAMSTER_STATUSLINE_CHAIN": chain}, cwd=d)
        nout, _, _, _ = self.new(self.FULL, extra={"TEAMSTER_STATUSLINE_CHAIN": chain}, cwd=d, want=1)
        self.assertIn("argc=2 [f1] [f2]", oout)
        self.assertIn("argc=1 [*]", nout)

    def test_DIFFERS_unrunnable_chain_is_logged(self):
        out, _, _, _ = self.new(self.FULL, extra={"TEAMSTER_STATUSLINE_CHAIN": "/nonexistent/x"}, want=1)
        self.assertEqual(out, "")
        self.assertIn("statusline_chain", [l["error_type"] for l in self.log_lines()])


class FailureInjection(Base):
    FULL = Differential.FULL

    def test_hookd_down_logs_and_still_renders(self):
        r = subprocess.run([sys.executable, NEW], input=json.dumps(self.FULL), text=True, capture_output=True,
                           timeout=15, env=self.env("http://127.0.0.1:1/event"))
        self.assertEqual(r.stdout, "ctx 12.5%\n")
        time.sleep(1.5)
        types = [l["error_type"] for l in self.log_lines()]
        self.assertEqual(types, ["statusline_post"], "a refused connection must leave exactly one line")

    def test_hookd_rejection_is_logged_with_status_not_swallowed(self):
        out, bodies, _, _ = self.new(self.FULL, hookd="reject", want=1)
        self.assertEqual(out, "ctx 12.5%\n")
        time.sleep(0.5)
        lines = self.log_lines()
        self.assertEqual([(l["error_type"], l.get("http_status")) for l in lines], [("statusline_http", 400)])
        self.assertIn("bad int64", lines[0]["error_msg"])

    def test_hung_hookd_neither_delays_the_render_nor_leaks_a_child(self):
        out, _, elapsed, _ = self.new(self.FULL, hookd="hang", want=1)
        self.assertEqual(out, "ctx 12.5%\n")
        self.assertLess(elapsed, 2.0, "the render must not wait for hookd")
        deadline = time.time() + 8
        while time.time() < deadline and not self.log_lines():
            time.sleep(0.2)
        self.assertEqual([l["error_type"] for l in self.log_lines()], ["statusline_post"],
                         "the POST timeout must fire and be logged")

    def test_repeated_failures_are_throttled_to_one_line(self):
        for _ in range(3):
            subprocess.run([sys.executable, NEW], input=json.dumps(self.FULL), text=True, capture_output=True,
                           timeout=15, env=self.env("http://127.0.0.1:1/event"))
            time.sleep(0.4)
        time.sleep(1)
        self.assertEqual(len(self.log_lines()), 1)

    def test_malformed_stdin_is_logged_and_the_chain_still_runs(self):
        h = Hookd()
        self.addCleanup(h.close)
        r = subprocess.run([sys.executable, NEW], input="{ not json", text=True, capture_output=True, timeout=15,
                           env=self.env(h.url, {"TEAMSTER_STATUSLINE_CHAIN": self.chain}))
        self.assertIn("CHAIN argc=0", r.stdout)
        self.assertEqual([l["error_type"] for l in self.log_lines()], ["statusline_bad_payload"])
        self.assertEqual(h.bodies, [])

    def _fail_once(self, payload, hookd_url="http://127.0.0.1:1/event"):
        subprocess.run([sys.executable, NEW], input=json.dumps(payload), text=True, capture_output=True,
                       timeout=15, env=self.env(hookd_url))
        time.sleep(0.8)

    def test_suppressed_failures_are_counted_on_the_next_line(self):
        self._fail_once(self.FULL)
        marker = [n for n in os.listdir(os.path.join(self.base, "var")) if n.startswith(".statusline-statusline_post-s1")]
        self.assertEqual(len(marker), 1, os.listdir(os.path.join(self.base, "var")))
        path = os.path.join(self.base, "var", marker[0])
        with open(path, "w") as f:
            json.dump({"last": time.time() - LOG_WINDOW - 5, "suppressed": 7}, f)
        self._fail_once(self.FULL)
        lines = self.log_lines()
        self.assertEqual(len(lines), 2)
        self.assertIn("at least 7 more since the last line", lines[1]["error_msg"])

    def test_a_marker_from_the_future_does_not_suppress_forever(self):
        """Has a reachable red: against a throttle built on `time.time() - mtime < window`
        a future time gives a negative delta, which is less than the window, so the type
        would be suppressed for the life of the host and this test would see one line.
        It sets the time inside the marker AND the file's mtime, so it does not depend on
        which mechanism a later change uses. Do not delete it as redundant."""
        self._fail_once(self.FULL)
        path = os.path.join(self.base, "var", [n for n in os.listdir(os.path.join(self.base, "var"))
                                               if n.startswith(".statusline-statusline_post")][0])
        with open(path, "w") as f:
            json.dump({"last": time.time() + 86400, "suppressed": 0}, f)
        future = time.time() + 86400
        os.utime(path, (future, future))  # and the file's own mtime, whatever the mechanism
        self._fail_once(self.FULL)
        self.assertEqual(len(self.log_lines()), 2, "a clock stepped back must not silence this error type")

    def test_two_sessions_failing_the_same_way_are_both_reported(self):
        self._fail_once(dict(self.FULL, session_id="sess-A"))
        self._fail_once(dict(self.FULL, session_id="sess-B"))
        self.assertEqual(len(self.log_lines()), 2, "the second session's failure was hidden by the first's")

    def test_unwritable_var_dir_still_renders_and_exits_zero(self):
        blocker = os.path.join(self.root, "afile")
        open(blocker, "w").close()
        h = Hookd()
        self.addCleanup(h.close)
        env = self.env(h.url)
        env["TEAMSTER_BASEDIR"] = os.path.join(blocker, "sub")
        r = subprocess.run([sys.executable, NEW], input="not json", text=True, capture_output=True, timeout=15, env=env)
        self.assertEqual(r.returncode, 0)
        r = subprocess.run([sys.executable, NEW], input=json.dumps(self.FULL), text=True, capture_output=True, timeout=15, env=env)
        self.assertEqual((r.returncode, r.stdout), (0, "ctx 12.5%\n"))

    def test_missing_teamster_module_is_still_recorded(self):
        # lib/hook/teamster.py is staged unconditionally, but if it ever is not, the
        # failure must not become an ImportError that defeats its own logging.
        lonely = os.path.join(self.root, "lonely", "lib", "scripts")
        os.makedirs(lonely)
        script = os.path.join(lonely, "teamster-statusline.py")
        shutil.copy(NEW, script)
        r = subprocess.run([sys.executable, script], input=json.dumps(self.FULL), text=True, capture_output=True,
                           timeout=15, env=self.env("http://127.0.0.1:1/event"))
        self.assertEqual(r.stdout, "ctx 12.5%\n")
        time.sleep(1.5)
        self.assertEqual([l["error_type"] for l in self.log_lines()], ["statusline_post"])

    def test_chain_output_is_not_delayed_by_a_posting_child(self):
        h = Hookd("hang")
        self.addCleanup(h.close)
        t0 = time.time()
        r = subprocess.run([sys.executable, NEW], input=json.dumps(self.FULL), text=True, capture_output=True, timeout=15,
                           env=self.env(h.url, {"TEAMSTER_STATUSLINE_CHAIN": self.chain}))
        self.assertLess(time.time() - t0, 2.0)
        self.assertIn("CHAIN argc=0", r.stdout)


    def test_env_session_id_keys_the_marker_when_the_payload_has_none(self):
        payload = {"context_window": {"used_percentage": 1}}
        env = self.env("http://127.0.0.1:1/event", {"TEAMSTER_SESSION_ID": "env-sess"})
        subprocess.run([sys.executable, NEW], input=json.dumps(payload), text=True, capture_output=True,
                       timeout=15, env=env)
        time.sleep(1.2)
        names = os.listdir(os.path.join(self.base, "var"))
        self.assertTrue(any(n.endswith("-env-sess.json") for n in names),
                        "marker was not keyed by the id the body is posted under: %r" % names)


if __name__ == "__main__":
    unittest.main()
