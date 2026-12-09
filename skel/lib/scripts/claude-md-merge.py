#!/usr/bin/env python3
"""claude-md-merge: keep teamster's managed protocol block current in a
remote's ~/.claude/CLAUDE.md, exactly as the hub installer's mergeClaudeMD
(src/cmd/teamster-install/main.go) does on the hub.

Usage: claude-md-merge.py <claude-md-block.json> <path/to/CLAUDE.md>

The bundle is rendered by the hub installer's Go code (claudeMDBundle) and
carries the block, its sentinels, and the legacy-section hashes, so this file
holds no protocol text of its own. Each function below ports the Go function
of the same name; TestPythonClaudeMDMergeMatchesGo runs both on the same
inputs and requires byte-identical output. Pure stdlib: remotes have no Go.

Text outside the managed block is never modified. Legacy pre-sentinel
sections whose text matches a shipped revision (including what older
remote-setup.sh appended) are replaced by the block; hand-edited ones are
left alone and the block says it is authoritative over them.
"""
import hashlib
import json
import os
import shutil
import sys
import tempfile
import time


def split_after(s):
    """Go strings.SplitAfter(s, "\\n")."""
    out, start = [], 0
    while True:
        i = s.find("\n", start)
        if i < 0:
            out.append(s[start:])
            return out
        out.append(s[start:i + 1])
        start = i + 1


def fence_mask(lines):
    inside, is_open = [False] * len(lines), False
    for i, l in enumerate(lines):
        if l.startswith("```"):
            inside[i] = True
            is_open = not is_open
            continue
        inside[i] = is_open
    return inside, not is_open


class Merger:
    def __init__(self, bundle):
        self.b = bundle
        self.hashes = set(bundle["legacy_hashes"])
        self.headings = set(bundle["legacy_headings"])
        if self.managed_block() != bundle["block"]:
            raise ValueError("claude-md-block.json is inconsistent: block != rendered pieces")

    def managed_block(self, superseded=()):
        b = self.b["begin"] + "\n"
        if superseded:
            b += self.b["note_prefix"] + ", ".join("`%s`" % h for h in superseded) + self.b["note_suffix"]
        return b + self.b["protocol"] + "\n" + self.b["end"] + "\n"

    def find_managed_block(self, content):
        lines = split_after(content)
        inside, _ = fence_mask(lines)
        begins = ends = 0
        begin_at = end_at = -1
        pos = 0
        for i, line in enumerate(lines):
            t = line.strip()
            if not inside[i]:
                if t.startswith(self.b["begin_prefix"]):
                    begins += 1
                    begin_at = pos
                elif t == self.b["end"]:
                    ends += 1
                    end_at = pos + len(line)
            pos += len(line)
        if begins == 0 and ends == 0:
            return 0, 0, False, False
        if begins != 1 or ends != 1 or end_at <= begin_at:
            return 0, 0, False, True
        return begin_at, end_at, True, False

    def section_spans(self, lines):
        inside, _ = fence_mask(lines)

        def is_heading(i):
            return not inside[i] and lines[i].startswith("## ")

        out, i = [], 0
        while i < len(lines):
            if not is_heading(i):
                i += 1
                continue
            title = lines[i].rstrip("\r\n")
            if title not in self.headings:
                i += 1
                continue
            j = i + 1
            while j < len(lines) and not is_heading(j):
                j += 1
            out.append((title, i, j))
            i = j
        return out

    @staticmethod
    def section_hash(span):
        span = span.replace("\r\n", "\n").strip()
        return hashlib.sha256(span.encode("utf-8")).hexdigest()

    def scan(self, content):
        """Returns (lines, adopt, unmatched_titles)."""
        lines = split_after(content)
        adopt, unmatched = [], []
        for title, frm, to in self.section_spans(lines):
            limit = to
            if limit - frm > self.b["max_legacy_section_lines"]:
                limit = frm + self.b["max_legacy_section_lines"]
            matched = -1
            for e in range(limit, frm, -1):
                if lines[e - 1].strip() == "":
                    continue
                if self.section_hash("".join(lines[frm:e])) in self.hashes:
                    matched = e
                    break
            if matched < 0:
                unmatched.append(title)
                continue
            while matched < to and lines[matched].strip() == "":
                matched += 1
            adopt.append((frm, matched))
        return lines, adopt, unmatched

    def fence_hides_block(self, content):
        lines = split_after(content)
        inside, _ = fence_mask(lines)
        hidden_begin = hidden_heading = False
        for i, l in enumerate(lines):
            if not inside[i]:
                continue
            if l.strip().startswith(self.b["begin_prefix"]):
                hidden_begin = True
            if l.rstrip("\r\n") in self.headings:
                hidden_heading = True
        return hidden_begin and hidden_heading

    def merge(self, existing):
        """Returns (content, warnings); content None means leave the file alone."""
        if self.fence_hides_block(existing):
            return None, ["a ``` code fence surrounds what looks like the teamster block; not refreshed"]
        start, end, found, malformed = self.find_managed_block(existing)
        if malformed:
            return None, ["unbalanced teamster sentinels; leaving it untouched"]
        if found:
            pre_lines, pre_adopt, pre_un = self.scan(existing[:start])
            post_lines, post_adopt, post_un = self.scan(existing[end:])
            superseded = dedupe(pre_un + post_un)
            block = self.managed_block(superseded)
            if not existing[:end].endswith("\n") and block.endswith("\n"):
                block = block[:-1]
            content = remove_ranges(pre_lines, pre_adopt) + block + remove_ranges(post_lines, post_adopt)
        else:
            lines, adopt, unmatched = self.scan(existing)
            superseded = dedupe(unmatched)
            block = self.managed_block(superseded)
            if not adopt and existing.strip() == "":
                content = block
            elif not adopt:
                content = existing.rstrip("\n") + "\n\n" + block
            else:
                content = remove_and_place(lines, adopt, block, bool(superseded))
        warnings = []
        if superseded:
            warnings.append("teamster-headed sections match no shipped revision (hand-edited?) and were left "
                            "untouched; the managed block says it is authoritative over: " + ", ".join(superseded))
        if content == existing:
            return None, warnings
        _, _, ok, bad = self.find_managed_block(content)
        if not ok or bad:
            return None, warnings + ["the result would not contain a block teamster could find again "
                                     "(a code fence or stray sentinel hides it); not refreshed"]
        return content, warnings


def dedupe(items):
    seen, out = set(), []
    for v in items:
        if v not in seen:
            seen.add(v)
            out.append(v)
    return out


def remove_ranges(lines, ranges):
    out, cur = [], 0
    for a, b in ranges:
        out.append("".join(lines[cur:a]))
        cur = b
    out.append("".join(lines[cur:]))
    return "".join(out)


def remove_and_place(lines, adopt, block, at_eof):
    out = []
    state = {"after": False}

    def emit(chunk):
        if not chunk:
            return
        if state["after"] and chunk[0].strip() != "":
            out.append("\n")
        state["after"] = False
        out.append("".join(chunk))

    cur = 0
    for k, (a, b) in enumerate(adopt):
        emit(lines[cur:a])
        if k == 0 and not at_eof:
            out.append(block)
            state["after"] = True
        cur = b
    emit(lines[cur:])
    s = "".join(out)
    if at_eof:
        if s.strip() == "":
            return block
        return s.rstrip("\n") + "\n\n" + block
    return s


def backup(path):
    """installbackup.Backup: .pre-teamster once, plus a timestamped .bak."""
    if not os.path.exists(path):
        return
    pre = path + ".pre-teamster"
    if not os.path.exists(pre):
        shutil.copy2(path, pre)
    shutil.copy2(path, path + "." + time.strftime("%Y%m%dT%H%M%SZ", time.gmtime()) + ".bak")


def write_atomic(path, data):
    """writeFileAtomic: same-dir temp + rename, keeping a symlinked path."""
    target = os.path.realpath(path) if os.path.exists(path) else path
    mode = 0o644
    if os.path.exists(target):
        mode = os.stat(target).st_mode & 0o777
    fd, tmp = tempfile.mkstemp(prefix=".CLAUDE.md.teamster-", dir=os.path.dirname(target) or ".")
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, mode)
        os.replace(tmp, target)
    except BaseException:
        if os.path.exists(tmp):
            os.unlink(tmp)
        raise


def main(argv):
    if len(argv) != 3:
        print("usage: claude-md-merge.py <claude-md-block.json> <CLAUDE.md>", file=sys.stderr)
        return 2
    with open(argv[1], encoding="utf-8") as f:
        merger = Merger(json.load(f))
    path = argv[2]
    try:
        with open(path, encoding="utf-8", newline="") as f:
            existing = f.read()
    except FileNotFoundError:
        existing = ""
    content, warnings = merger.merge(existing)
    for w in warnings:
        print("Warning: %s: %s" % (path, w))
    if content is None:
        print("  CLAUDE.md protocol block already current" if not warnings else "  CLAUDE.md left unchanged")
        return 0
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    try:
        backup(path)
    except OSError as e:
        print("Warning: could not back up %s (%s); the teamster protocol there was not refreshed "
              "and will be retried on the next install." % (path, e))
        return 0
    write_atomic(path, content)
    print("  CLAUDE.md protocol block written")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
