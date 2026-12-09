#!/usr/bin/env python3
"""codex-rollout-context: report Codex thread context-window fill to hookd by
tailing rollout JSONL files, for hosts where codex-context-subscriber's
app-server socket is unavailable (stock Windows CPython has no AF_UNIX; Codex
Desktop and IDE-hosted sessions never had a socket).

Every Codex session writes $CODEX_HOME/sessions/YYYY/MM/DD/rollout-*.jsonl.
Each event_msg:token_count carries info.last_token_usage.total_tokens and
info.model_context_window; fill = last.total_tokens / model_context_window,
the same pair the app-server's thread/tokenUsage/updated notification gives.
token_usage_record lines carry no window and are ignored here (codex-scraper
ledgers them for cost).

Reports through the same hub path as codex-context-subscriber: POST /context
(identical body: runtime=codex, context_source=codex_appserver) and POST
/session (identity + heartbeat), so the hub side is unchanged. Identity rules
match codex-scraper and the subscriber: session_id is the parent thread's id
for a subagent, agent_name is "@" + nickname|role|id[:8].

Long-running, single instance (lock file), rotating pythonw log. Bounded: a
poll interval, only recently modified files are tracked, a new file is read
from its identity line plus a short tail, and later polls read only appended
bytes, capped per poll. Sends only when the reading changes. Pure stdlib.
Never blocks: HTTP timeouts are short and every error is logged and swallowed.
"""
from __future__ import annotations

import argparse
import getpass
import json
import logging
import logging.handlers
import os
import re
import signal
import socket
import sys
import threading
import time
import urllib.request

__version__ = "dev"
_HTTP_TIMEOUT = 2
_POLL_S = 5.0
_DISCOVER_S = 30.0
_RECENT_S = 2 * 3600
_TAIL_BYTES = 1024 * 1024
_MAX_META_BYTES = 4 * 1024 * 1024
_MAX_READ_PER_POLL = 4 * 1024 * 1024
_SESSION_HEARTBEAT_S = 60.0
_POST_BACKOFF_MAX = 60.0
_CONTEXT_SOURCE = "codex_appserver"
_IDENTITY_WS = " \t\n\r\f\v"
_IDENTITY_WS_RUN = re.compile("[" + re.escape(_IDENTITY_WS) + "]+")
_USAGE_KEYS = (
    ("total_tokens", "totalTokens"),
    ("input_tokens", "inputTokens"),
    ("cached_input_tokens", "cachedInputTokens"),
    ("output_tokens", "outputTokens"),
    ("reasoning_output_tokens", "reasoningOutputTokens"),
)


def _script_tree() -> str:
    here = os.path.dirname(os.path.abspath(__file__))
    for cand in (os.path.join(here, "..", ".."), os.path.join(here, "..")):
        if os.path.isfile(os.path.join(cand, "lib", "hook", "teamster.py")):
            return os.path.abspath(cand)
    return ""


def _basedir() -> str:
    return (os.environ.get("TEAMSTER_BASEDIR") or _script_tree()
            or os.path.join(os.path.expanduser("~"), "teamster"))


def _remote_config() -> dict:
    try:
        with open(os.path.join(_basedir(), "etc", "teamster-remote.json"), "rb") as f:
            cfg = json.loads(f.read(65536).decode("utf-8-sig"))
        return cfg if isinstance(cfg, dict) else {}
    except (OSError, ValueError):
        return {}


def _remote_str(cfg: dict, key: str) -> str:
    v = cfg.get(key)
    return v.strip() if isinstance(v, str) else ""


def _codex_home() -> str:
    return os.environ.get("CODEX_HOME") or os.path.join(os.path.expanduser("~"), ".codex")


def _hub_base_url() -> str:
    hook_url = (os.environ.get("TEAMSTER_HOOK_SERVER_URL")
                or _remote_str(_remote_config(), "hub_url")
                or "http://localhost:9125/event")
    if hook_url.endswith("/event"):
        hook_url = hook_url[:-len("/event")]
    return hook_url


def _context_url() -> str:
    return os.environ.get("TEAMSTER_CONTEXT_URL", "") or _hub_base_url() + "/context"


def _session_url(context_url: str) -> str:
    if context_url.endswith("/context"):
        return context_url[:-len("/context")] + "/session"
    return _hub_base_url() + "/session"


def _host() -> str:
    host = os.environ.get("TEAMSTER_HOST", "") or _remote_str(_remote_config(), "host")
    if not host:
        try:
            host = socket.gethostname().split(".")[0]
        except Exception:
            host = "localhost"
    return host


def _username() -> str:
    username = os.environ.get("TEAMSTER_USER", "")
    if not username:
        try:
            username = getpass.getuser()
        except Exception:
            username = ""
    return username


def _lock_file(f):
    """Try a non-blocking exclusive lock on open file f. True if acquired,
    False if another process holds it, None if no lock primitive exists."""
    if sys.platform == "win32":
        try:
            import msvcrt
        except ImportError:
            return None
        try:
            f.seek(0)
            msvcrt.locking(f.fileno(), msvcrt.LK_NBLCK, 1)
        except OSError:
            return False
        return True
    try:
        import fcntl
    except ImportError:
        return None
    try:
        fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        return False
    return True


def _acquire_single_instance(path: str):
    """Hold an exclusive lock on `path` for the process lifetime (the OS drops it
    on exit or crash). Returns the open file, None if another process holds it,
    or an unlocked devnull handle when locking is impossible (fail open: run
    unguarded rather than not at all)."""
    try:
        os.makedirs(os.path.dirname(path), exist_ok=True)
        f = open(path, "a+b")
    except OSError:
        return open(os.devnull)
    got = _lock_file(f)
    if got is False:
        f.close()
        return None
    return f


def _attach_file_log(path: str, rotate: bool) -> None:
    """pythonw.exe has no stderr: send the root logger to a file instead.
    Rotate only while holding the single-instance lock, so a second process can
    never rename the file under a live peer; otherwise plain append."""
    try:
        os.makedirs(os.path.dirname(path), exist_ok=True)
        if rotate:
            handler = logging.handlers.RotatingFileHandler(
                path, maxBytes=5 * 1024 * 1024, backupCount=2, encoding="utf-8")
        else:
            handler = logging.FileHandler(path, encoding="utf-8")
        handler.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(message)s"))
        root = logging.getLogger()
        root.addHandler(handler)
        root.setLevel(logging.INFO)
    except Exception:
        pass


def _int(v) -> int:
    try:
        return int(v)
    except (TypeError, ValueError):
        return 0


_GUARDIAN_SOURCE = "guardian_review"


def _is_guardian(thread_source) -> bool:
    """A Codex approval-review thread: exact, case-sensitive, untrimmed match,
    independent of parent_thread_id (shared with codex-scraper)."""
    return thread_source == _GUARDIAN_SOURCE


def _subagent_name(nick, role, tid) -> str:
    name = ((nick if isinstance(nick, str) else "").strip(_IDENTITY_WS) or
            (role if isinstance(role, str) else "").strip(_IDENTITY_WS) or tid[-8:])
    return "@" + _IDENTITY_WS_RUN.sub("-", name)


def _camel_usage(usage) -> dict:
    usage = usage if isinstance(usage, dict) else {}
    return {camel: _int(usage.get(snake)) for snake, camel in _USAGE_KEYS}


class _Rollout:
    """Read state and last reading for one rollout file."""

    def __init__(self, path: str):
        self.path = path
        self.reset()
        self.last_post_session = float("-inf")
        self.nowindow_warned = False
        self.failed_logged = False

    def reset(self) -> None:
        self.offset = 0
        self.initialised = False
        self.skipping = False
        self.ident = None
        self.thread_id = ""
        self.session_id = ""
        self.agent_name = ""
        self.relationship = "lead"
        self.guardian = False
        self.cwd = ""
        self.originator = ""
        self.cli_version = ""
        self.model = ""
        self.turn_id = ""
        self.total: dict = {}
        self.last: dict = {}
        self.window = 0
        self.sent = None
        self.sent_model = ""
        self.session_sent = False

    def apply(self, env: dict) -> None:
        typ = env.get("type", "")
        payload = env.get("payload")
        if not isinstance(payload, dict):
            return
        if typ == "session_meta":
            tid = payload.get("id") or ""
            if not tid:
                return
            self.thread_id = tid
            self.session_id = payload.get("session_id") or tid
            self.guardian = _is_guardian(payload.get("thread_source"))
            if payload.get("parent_thread_id") or payload.get("thread_source") == "subagent":
                self.relationship = "subagent"
                self.agent_name = _subagent_name(
                    payload.get("agent_nickname"), payload.get("agent_role"), tid)
            else:
                self.relationship = "lead"
                self.agent_name = ""
            self.cwd = payload.get("cwd") or ""
            self.originator = payload.get("originator") or ""
            self.cli_version = payload.get("cli_version") or ""
            self.session_sent = False
        elif typ == "turn_context":
            model = payload.get("model") or ""
            if model and model != "codex-auto-review":
                self.model = model
            self.turn_id = payload.get("turn_id") or self.turn_id
        elif typ == "event_msg" and payload.get("type") == "token_count":
            info = payload.get("info")
            if not isinstance(info, dict):
                return
            self.total = _camel_usage(info.get("total_token_usage"))
            self.last = _camel_usage(info.get("last_token_usage"))
            self.window = _int(info.get("model_context_window"))

    def reading(self):
        return (self.last.get("totalTokens", 0), self.window) if self.last else None


class Tailer:
    def __init__(self, *, roots, context_url: str, session_url: str, host: str,
                 username: str, dry_run: bool = False, printer=print,
                 stop: threading.Event | None = None):
        self.roots = list(roots)
        self.context_url = context_url
        self.session_url = session_url
        self.host = host
        self.username = username
        self.dry_run = dry_run
        self.printer = printer
        self.stop = stop or threading.Event()
        self.files: dict[str, _Rollout] = {}
        self.posted = 0
        self._fail_streak = 0
        self._post_blocked_until = 0.0
        self._last_discover = float("-inf")

    # -- discovery ----------------------------------------------------------

    def _scan(self, root: str, now: float, seen: set) -> None:
        stack = [root]
        while stack:
            try:
                it = os.scandir(stack.pop())
            except OSError:
                continue
            with it:
                for entry in it:
                    try:
                        if entry.is_dir(follow_symlinks=False):
                            stack.append(entry.path)
                        elif (entry.name.startswith("rollout-") and entry.name.endswith(".jsonl")
                              and now - entry.stat().st_mtime <= _RECENT_S):
                            seen.add(entry.path)
                    except OSError:
                        continue

    def discover(self, now: float | None = None) -> None:
        now = time.time() if now is None else now
        seen: set = set()
        for root in self.roots:
            self._scan(root, now, seen)
        for path in seen:
            if path not in self.files:
                self.files[path] = _Rollout(path)
        for path in list(self.files):
            if path not in seen:
                del self.files[path]

    # -- reading ------------------------------------------------------------

    def _init_file(self, ro: _Rollout, f, size: int) -> bool:
        head = f.readline(_MAX_META_BYTES)
        if not head.endswith(b"\n"):
            return False
        try:
            ro.apply(json.loads(head))
        except ValueError:
            return False
        if not ro.thread_id:
            return False
        start = max(len(head), size - _TAIL_BYTES)
        if start > len(head):
            f.seek(start)
            skipped = f.readline()
            if not skipped.endswith(b"\n"):
                ro.offset = size
                ro.initialised = True
                return True
            start += len(skipped)
        ro.offset = start
        ro.initialised = True
        return True

    def poll_file(self, ro: _Rollout, now_mono: float) -> bool:
        """Read newly appended bytes; True when the file grew."""
        try:
            st = os.stat(ro.path)
        except OSError:
            return False
        size = st.st_size
        ident = (st.st_dev, st.st_ino)
        if size < ro.offset or (ro.ident is not None and ident != ro.ident):
            ro.reset()
        ro.ident = ident
        if ro.initialised and size <= ro.offset:
            return False
        grew = False
        try:
            with open(ro.path, "rb") as f:
                if not ro.initialised:
                    if not self._init_file(ro, f, size):
                        return False
                    grew = True
                if size <= ro.offset:
                    return grew
                f.seek(ro.offset)
                chunk = f.read(min(size - ro.offset, _MAX_READ_PER_POLL))
        except OSError as exc:
            logging.warning("read failed path=%s: %s", ro.path, exc)
            return False
        if ro.skipping:
            nl = chunk.find(b"\n")
            if nl < 0:
                ro.offset += len(chunk)
                return True
            ro.offset += nl + 1
            chunk = chunk[nl + 1:]
            ro.skipping = False
            if not chunk:
                return True
        end = chunk.rfind(b"\n")
        if end < 0:
            if len(chunk) >= _MAX_READ_PER_POLL:
                ro.offset += len(chunk)
                ro.skipping = True
                return True
            return grew
        for line in chunk[:end].split(b"\n"):
            line = line.strip()
            if not line:
                continue
            try:
                env = json.loads(line)
            except ValueError:
                continue
            if isinstance(env, dict):
                ro.apply(env)
        ro.offset += end + 1
        return True

    # -- bodies (identical to codex-context-subscriber's) -------------------

    def context_body(self, ro: _Rollout):
        used, window = ro.reading() or (0, 0)
        if window <= 0:
            if not ro.nowindow_warned:
                ro.nowindow_warned = True
                logging.warning("skip thread=%s: no model_context_window", ro.thread_id)
            return None
        pct = min(100.0, max(0.0, round(100 * used / window, 1)))
        params = {"threadId": ro.thread_id, "turnId": ro.turn_id, "tokenUsage": {
            "total": ro.total, "last": ro.last, "modelContextWindow": window}}
        body = {
            "session_id": ro.session_id,
            "agent_name": ro.agent_name,
            "host": self.host,
            "context_window_size": window,
            "used_percentage": pct,
            "total_input_tokens": used,
            "runtime": "codex",
            "context_source": _CONTEXT_SOURCE,
            "statusline_json": json.dumps(params),
        }
        if ro.model:
            body["model"] = ro.model
        return body

    def session_body(self, ro: _Rollout) -> dict:
        return {
            "session_id": ro.session_id,
            "agent_name": ro.agent_name,
            "host": self.host,
            "username": self.username,
            "runtime": "codex",
            "cwd": ro.cwd,
            "model": ro.model,
            "originator": ro.originator,
            "cli_version": ro.cli_version,
            "relationship": ro.relationship,
            "agent_id": ro.thread_id,
        }

    # -- posting ------------------------------------------------------------

    def _post(self, url: str, body: dict) -> bool:
        if self.dry_run:
            self.printer(json.dumps(body))
            self.posted += 1
            return True
        try:
            req = urllib.request.Request(
                url, data=json.dumps(body).encode(), method="POST",
                headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=_HTTP_TIMEOUT) as resp:
                resp.read()
            self.posted += 1
            self._fail_streak = 0
            return True
        except Exception as exc:
            self._fail_streak += 1
            delay = min(_POST_BACKOFF_MAX, _POLL_S * (2 ** min(self._fail_streak, 5)))
            self._post_blocked_until = time.monotonic() + delay
            logging.error("POST %s failed session_id=%s: %s", url, body.get("session_id"), exc)
            return False

    def report(self, ro: _Rollout, grew: bool, now_mono: float) -> None:
        if not ro.thread_id or ro.guardian or now_mono < self._post_blocked_until:
            return
        need_session = (not ro.session_sent or ro.model != ro.sent_model or
                        (grew and now_mono - ro.last_post_session >= _SESSION_HEARTBEAT_S))
        if need_session:
            if not self._post(self.session_url, self.session_body(ro)):
                return
            ro.session_sent = True
            ro.sent_model = ro.model
            ro.last_post_session = now_mono
        reading = ro.reading()
        if reading is None or reading == ro.sent:
            return
        body = self.context_body(ro)
        if body is None:
            return
        if self._post(self.context_url, body):
            ro.sent = reading
            logging.info("posted session_id=%s agent=%r pct=%s", body["session_id"],
                         body["agent_name"], body["used_percentage"])

    # -- loop ---------------------------------------------------------------

    def run_once(self) -> None:
        now_mono = time.monotonic()
        if now_mono - self._last_discover >= _DISCOVER_S:
            self.discover()
            self._last_discover = now_mono
        for ro in list(self.files.values()):
            try:
                grew = self.poll_file(ro, now_mono)
                self.report(ro, grew, now_mono)
            except Exception as exc:
                if not ro.failed_logged:
                    ro.failed_logged = True
                    logging.error("skipping file after error path=%s: %r", ro.path, exc)

    def run(self) -> int:
        while not self.stop.is_set():
            self.run_once()
            self.stop.wait(_POLL_S)
        return 0


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(
        description="codex-rollout-context: forward Codex context fill to hookd /context "
                    "by tailing rollout files")
    parser.add_argument("--once", action="store_true",
                        help="read recent rollouts once, forward their readings, exit")
    parser.add_argument("--dry-run", action="store_true",
                        help="print payloads instead of POSTing")
    args = parser.parse_args(argv)

    stop = threading.Event()
    try:
        signal.signal(signal.SIGTERM, lambda *_: stop.set())
        signal.signal(signal.SIGINT, lambda *_: stop.set())
        if hasattr(signal, "SIGBREAK"):
            signal.signal(signal.SIGBREAK, lambda *_: stop.set())
    except (ValueError, OSError):
        pass

    lock = None
    if not (args.once or args.dry_run):
        lock = _acquire_single_instance(
            os.path.join(_basedir(), "var", "codex-rollout-context.lock"))
        if lock is None:
            if sys.stderr is not None:
                logging.basicConfig(level=logging.INFO, stream=sys.stderr)
                logging.info("another codex-rollout-context holds the lock, exiting")
            return 0

    if sys.stderr is None:
        _attach_file_log(os.path.join(_basedir(), "var", "codex-rollout-context.log"),
                         rotate=lock is not None)
    else:
        logging.basicConfig(level=logging.INFO, stream=sys.stderr,
                            format="%(asctime)s %(levelname)s codex-rollout-context %(message)s")

    context_url = _context_url()
    tailer = Tailer(
        roots=[os.path.join(_codex_home(), "sessions")], context_url=context_url,
        session_url=_session_url(context_url), host=_host(), username=_username(),
        dry_run=args.dry_run, stop=stop)
    logging.info("starting roots=%s context_url=%s session_url=%s dry_run=%s once=%s",
                 tailer.roots, tailer.context_url, tailer.session_url, args.dry_run, args.once)
    try:
        if args.once:
            tailer.run_once()
            return 0
        return tailer.run()
    except Exception:
        logging.exception("fatal")
        return 1
    finally:
        if lock is not None:
            lock.close()


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:
        sys.exit(1)
