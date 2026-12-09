#!/usr/bin/env python3
"""teamster-statusline.py: forwards Claude Code statusLine / subagentStatusLine JSON
to hookd's POST /context for exact, plan-aware context-window sizing, then chains to
any previously configured statusLine command so the operator's own display is
unaffected. Pure stdlib; replaces teamster-statusline.sh, which needed jq and curl and
dropped the report silently when either was missing.

One file serves both slots; it tells them apart by payload shape (context_window vs
tasks). TEAMSTER_STATUSLINE_CHAIN / TEAMSTER_SUBAGENT_STATUSLINE_CHAIN carry the
operator's prior command for each slot.

Contract: never block and never blank the line, and never fail silently. Every failure
is appended to <basedir>/var/hook-errors.log (the hook client's sink) and the line is
still rendered. The POST runs in a detached grandchild, so the render never waits for
hookd; stderr is /dev/null there, so the log file is the ONLY place a failure shows.

jq semantics that a plain Python translation gets wrong, kept in two helpers:
  - `x // d` replaces null, false and missing, but NOT 0, "", [] or {}  -> dflt()
  - `jq -e .x` is false only for null/false, so {} is TRUE                -> present()
"""
import json
import os
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

_HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(_HERE, "..", "hook"))
try:
    from teamster import _basedir, _log_error, _remote_config, _remote_str
except ImportError:
    def _remote_config():
        return {}

    def _remote_str(cfg, key):
        return ""

    # lib/hook/teamster.py is staged unconditionally; if it is ever missing the
    # failure must still be recorded, in the same file and format.
    def _basedir():
        return os.environ.get("TEAMSTER_BASEDIR") or os.path.join(os.path.expanduser("~"), "teamster")

    def _log_error(host, url, error_type, error_msg, http_status=0):
        try:
            d = os.path.join(_basedir(), "var")
            os.makedirs(d, exist_ok=True)
            entry = {"ts": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "host": host,
                     "url": url, "error_type": error_type, "error_msg": error_msg}
            if http_status:
                entry["http_status"] = http_status
            with open(os.path.join(d, "hook-errors.log"), "a") as f:
                f.write(json.dumps(entry) + "\n")
        except Exception:
            pass

POST_TIMEOUT_S = 3
DETACHED_FLAG = "--post-detached"
LOG_THROTTLE_S = 300


def present(v):
    """jq's truthiness for -e: everything except null and false."""
    return not (v is None or v is False)


def dflt(o, k, d):
    """jq's `.k // d`: d when the value is null, false or missing; 0, "" and {} are kept.
    Indexing a non-object RAISES, as jq errors there: the caller (main) catches it, logs
    statusline_bad_payload and posts nothing, which is honest where defaulting to 0 would
    send a wrong report. The line is still rendered; "never blank the line" holds."""
    if o is None:
        v = None
    elif isinstance(o, dict):
        v = o.get(k)
    else:
        raise TypeError("cannot index %s with %r" % (type(o).__name__, k))
    return d if (v is None or v is False) else v


def dig(o, *keys):
    """jq's `.a.b.c`: null through null, an error through a non-object."""
    for k in keys:
        if o is None:
            return None
        if not isinstance(o, dict):
            raise TypeError("cannot index %s with %r" % (type(o).__name__, k))
        o = o.get(k)
    return o


def tostr(v):
    """jq's tostring: strings as they are, everything else as compact JSON."""
    if isinstance(v, str):
        return v
    return json.dumps(v, separators=(",", ":"))


def compact(v):
    return json.dumps(v, separators=(",", ":"))


class Sink:
    """Failure log with a throttle. The statusline is a new process every refresh, so a
    steady-state problem (hookd down, a payload without a session id) would otherwise
    log every tick. One line per (error type, session) per LOG_THROTTLE_S; the first
    occurrence is always written, and the next line says how many were suppressed so
    the RATE survives (one transient and a failure on half the ticks look different).
    State is a small JSON marker per key, replaced atomically because sessions race.

    The suppressed count is a FLOOR, not a metric: the read-increment-write is not
    locked, and two ticks of one session can overlap if a slow chain outlives the 10 s
    refresh, in which case an increment is lost. The line still appears; do not build
    anything on the number being exact.

    Two types deliberately bypass per-session keying: statusline_bad_payload fires on
    unparseable stdin before any session id can exist (a host-level condition, so one
    shared marker is right), and statusline_crash is logged directly, never throttled,
    because a crash should always be recorded."""

    def __init__(self, host, url):
        self.host, self.url, self.sid = host, url, ""

    def _marker(self, key):
        # Assumption: the only id shape that reaches here is Claude Code's 36-character
        # UUID (hex and hyphens), so this sanitising is a no-op and the cap never truncates.
        # If a longer shape ever arrives two sessions could share a marker and suppress each
        # other's errors of one type for a window; survivable, and the id stays readable
        # in the filename because an operator greps this directory.
        sid = "".join(c for c in self.sid if c.isalnum() or c in "-_")[:64]
        return os.path.join(_basedir(), "var", ".statusline-%s-%s.json" % (key, sid))

    def _due(self, key):
        """(due, suppressed_since_last_line). Never raises."""
        try:
            path = self._marker(key)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            now = time.time()
            last, suppressed = None, 0
            try:
                with open(path) as f:
                    m = json.load(f)
                last, suppressed = float(m["last"]), int(m["suppressed"])
            except (OSError, ValueError, KeyError, TypeError):
                pass
            # A negative delta (clock stepped back, skewed filesystem) must read as due,
            # or the type would stay suppressed until the clock caught up.
            if last is not None and 0 <= now - last < LOG_THROTTLE_S:
                self._write(path, {"last": last, "suppressed": suppressed + 1})
                return False, 0
            self._write(path, {"last": now, "suppressed": 0})
            if last is None:
                self._prune(os.path.dirname(path), now)
            return True, suppressed
        except Exception:
            return True, 0

    @staticmethod
    def _write(path, obj):
        tmp = "%s.%d.tmp" % (path, os.getpid())
        with open(tmp, "w") as f:
            json.dump(obj, f)
        os.replace(tmp, path)

    @staticmethod
    def _prune(d, now):
        """Markers older than a day are dropped, so var/ does not fill. It runs only when a
        NEW marker is created on purpose: markers are created only on error, so a host that
        creates none has stopped erroring, and not pruning is then exactly not growing; the
        next error anywhere sweeps every type and session. The prefix match also removes the
        older ".statusline-<type>.last" files, so that migration litter clears itself.
        The prune reads st_mtime ON PURPOSE and the throttle never does: a janitor must be
        able to delete files it cannot parse (the old ".last" format, anything corrupt),
        and for those no `last` field exists, so mtime is the only signal. A future-dated
        marker delays its own deletion, possibly indefinitely (until the clock passes
        mtime + a day); that is one ~100-byte file. Never move mtime into the throttle path."""
        try:
            for e in os.scandir(d):
                if e.name.startswith(".statusline-") and now - e.stat().st_mtime > 86400:
                    os.unlink(e.path)
        except OSError:
            pass

    def error(self, error_type, msg, status=0):
        due, suppressed = self._due(error_type)
        if due:
            if suppressed:
                msg = "%s (at least %d more since the last line)" % (msg, suppressed)
            _log_error(self.host, self.url, error_type, msg, status)


def post_all(sink, url, bodies):
    for body in bodies:
        try:
            req = urllib.request.Request(
                url, data=body.encode("utf-8"), method="POST",
                headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=POST_TIMEOUT_S) as resp:
                resp.read(0)
        except urllib.error.HTTPError as e:
            try:
                detail = e.read(200).decode("utf-8", "replace")
            except Exception:
                detail = ""
            sink.error("statusline_http", "POST /context rejected: %s" % detail, e.code)
        except Exception as e:
            sink.error("statusline_post", "%s: %s" % (type(e).__name__, e))


def _post_detached_win(sink, url, bodies):
    """No fork on Windows: hand the bodies to a detached copy of this script over stdin."""
    flags = (getattr(subprocess, "DETACHED_PROCESS", 0x8) | getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0x200)
             | getattr(subprocess, "CREATE_NO_WINDOW", 0x8000000))
    child = subprocess.Popen(
        [sys.executable, os.path.abspath(__file__), DETACHED_FLAG],
        stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        close_fds=True, creationflags=flags)
    child.stdin.write(json.dumps({"host": sink.host, "url": url, "sid": sink.sid, "bodies": bodies}).encode("utf-8"))
    child.stdin.close()


def run_detached_child():
    job = json.loads(sys.stdin.buffer.read().decode("utf-8"))
    sink = Sink(job["host"], job["url"])
    sink.sid = job.get("sid", "")
    post_all(sink, job["url"], job["bodies"])


def post_detached(sink, url, bodies):
    """Double fork so the render never waits and no zombie outlives a slow chain."""
    if not bodies:
        return
    if sys.platform == "win32":
        try:
            _post_detached_win(sink, url, bodies)
        except Exception as e:
            sink.error("statusline_post", "detach: %s: %s" % (type(e).__name__, e))
            post_all(sink, url, bodies)
        return
    try:
        pid = os.fork()
    except (AttributeError, OSError):
        post_all(sink, url, bodies)
        return
    if pid:
        try:
            os.waitpid(pid, 0)
        except OSError:
            pass
        return
    try:
        os.setsid()
        if os.fork():
            os._exit(0)
        devnull = os.open(os.devnull, os.O_RDWR)
        for fd in (0, 1, 2):
            os.dup2(devnull, fd)
        post_all(sink, url, bodies)
    except BaseException as e:
        try:
            sink.error("statusline_post", "%s: %s" % (type(e).__name__, e))
        finally:
            os._exit(1)
    os._exit(0)


def main_body(p, sid, agent, host):
    cw = dig(p, "context_window")
    cu = dig(cw, "current_usage")
    return {
        "session_id": sid,
        "agent_name": agent,
        "host": host,
        "context_window_size": dflt(cw, "context_window_size", 0),
        "used_percentage": dflt(cw, "used_percentage", 0),
        "total_input_tokens": dflt(cw, "total_input_tokens", 0),
        "session_cost_usd": dflt(dig(p, "cost"), "total_cost_usd", 0),
        "statusline_json": compact({
            "cache_read_input_tokens": dflt(cu, "cache_read_input_tokens", 0),
            "cache_creation_input_tokens": dflt(cu, "cache_creation_input_tokens", 0),
            "output_tokens": dflt(cu, "output_tokens", 0),
        }),
    }


def task_bodies(p, sid, host):
    tasks = p.get("tasks")
    if not isinstance(tasks, list):
        return []
    out = []
    for t in tasks:
        if not isinstance(t, dict):
            continue
        name = dflt(t, "name", "")
        if name == "" or not isinstance(name, str):
            continue
        size = dflt(t, "contextWindowSize", 0)
        tokens = dflt(t, "tokenCount", 0)
        pct = 0
        if size > 0:
            pct = 100 * tokens / size
            if isinstance(pct, float) and pct.is_integer():
                pct = int(pct)
        out.append({
            "session_id": sid,
            "agent_name": "@" + name,
            "host": host,
            "context_window_size": size,
            "used_percentage": pct,
            "total_input_tokens": tokens,
            "model": dflt(t, "model", ""),
            "statusline_json": compact({"status": dflt(t, "status", "")}),
        })
    return out


def split_chain(chain):
    """Whitespace split, no quote processing, no globbing, on POSIX. On Windows a quoted
    program path ("C:\\Program Files\\x.exe" arg) must stay one word, so use shlex in
    non-POSIX mode and drop the surrounding quotes it keeps."""
    if sys.platform != "win32":
        return chain.split()
    import shlex
    import shutil
    argv = [w[1:-1] if len(w) >= 2 and w[0] == w[-1] and w[0] in "\"'" else w
            for w in shlex.split(chain, posix=False)]
    if argv:
        argv[0] = shutil.which(argv[0]) or argv[0]
    return argv


def main():
    if len(sys.argv) > 1 and sys.argv[1] == DETACHED_FLAG:
        run_detached_child()
        return
    raw_b = sys.stdin.buffer.read()
    if not raw_b.strip():
        return
    text = raw_b.decode("utf-8", "replace").rstrip("\n")

    remote = _remote_config()
    host = (os.environ.get("TEAMSTER_HOST") or _remote_str(remote, "host")
            or socket.gethostname().split(".")[0] or "unknown")
    hookd = (os.environ.get("TEAMSTER_HOOK_SERVER_URL") or _remote_str(remote, "hub_url")
             or "http://localhost:9125/event")
    base = hookd[:-len("/event")] if hookd.endswith("/event") else hookd
    url = base + "/context"
    sink = Sink(host, url)

    payload = None
    try:
        payload = json.loads(text)
        if not isinstance(payload, dict):
            sink.error("statusline_bad_payload", "payload is %s, not an object" % type(payload).__name__)
            payload = None
    except ValueError as e:
        sink.error("statusline_bad_payload", "stdin is not JSON: %s" % e)

    if payload is not None:
        # The same resolved id the body will carry, so the marker and the report agree.
        sink.sid = os.environ.get("TEAMSTER_SESSION_ID") or tostr(dflt(payload, "session_id", ""))
    is_main = payload is not None and present(payload.get("context_window"))
    is_sub = payload is not None and present(payload.get("tasks"))

    bodies = []
    if payload is not None and (is_main or is_sub):
        sid = os.environ.get("TEAMSTER_SESSION_ID") or tostr(dflt(payload, "session_id", ""))
        agent = os.environ.get("TEAMSTER_AGENT_NAME", "")
        if not sid:
            sink.error("statusline_no_session_id",
                       "payload has %s but no session_id; nothing was reported" %
                       ("context_window" if is_main else "tasks"))
        else:
            try:
                if is_main:
                    bodies = [compact(main_body(payload, sid, agent, host))]
                else:
                    bodies = [compact(b) for b in task_bodies(payload, sid, host)]
            except Exception as e:
                sink.error("statusline_bad_payload", "%s: %s" % (type(e).__name__, e))
    post_detached(sink, url, bodies)

    chain = os.environ.get("TEAMSTER_SUBAGENT_STATUSLINE_CHAIN" if is_sub else "TEAMSTER_STATUSLINE_CHAIN", "")
    if chain:
        # Whitespace split, no quote processing, no globbing: what `$ORIG_CMD` did.
        try:
            sys.stdout.flush()
            subprocess.run(split_chain(chain), input=raw_b.rstrip(b"\n") + b"\n")
        except Exception as e:
            sink.error("statusline_chain", "%s: %s" % (type(e).__name__, e))
        return

    if is_main:
        try:
            print("ctx %s%%" % tostr(dflt(dig(payload, "context_window"), "used_percentage", 0)))
        except Exception as e:
            sink.error("statusline_render", "%s: %s" % (type(e).__name__, e))


if __name__ == "__main__":
    try:
        main()
    except BaseException as e:
        try:
            _log_error(os.environ.get("TEAMSTER_HOST", ""), "", "statusline_crash", "%s: %s" % (type(e).__name__, e))
        except Exception:
            pass
    sys.exit(0)
