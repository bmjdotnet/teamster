package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/render"
)

// TestTailFollower_SurvivesCopytruncate exercises WP11's own AC3 sequence
// (cp f f.1 && : > f), applied to feed's follow loop: a line delivered
// before the truncate, the file shrunk in place, then new lines appended.
// Without checkRotation, readNextLine's ReadAt past the new, smaller EOF
// returns n==0 forever and both startTail and runPureTail go silent.
func TestTailFollower_SurvivesCopytruncate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte("line-one\nline-two\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	tf := newTailFollower(f, path)
	var offset int64

	line, err := tf.next(&offset)
	if err != nil || line != "line-one" {
		t.Fatalf("first next() = (%q, %v), want (line-one, nil)", line, err)
	}
	line, err = tf.next(&offset)
	if err != nil || line != "line-two" {
		t.Fatalf("second next() = (%q, %v), want (line-two, nil)", line, err)
	}

	if err := os.WriteFile(path+".1", []byte("line-one\nline-two\n"), 0o644); err != nil {
		t.Fatalf("copy aside: %v", err)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := os.WriteFile(path, []byte("line-three\n"), 0o644); err != nil {
		t.Fatalf("write post-truncate: %v", err)
	}

	line, err = tf.next(&offset)
	if err != nil || line != "line-three" {
		t.Fatalf("post-truncate next() = (%q, %v), want (line-three, nil) — a line written after the truncation must still be delivered", line, err)
	}
	if offset != int64(len("line-three\n")) {
		t.Errorf("offset after post-truncate read = %d, want %d", offset, len("line-three\n"))
	}
}

// TestTailFollower_SurvivesRenameRotation covers the replacement shape: the
// path gets a brand-new inode (rename-then-create) rather than an in-place
// shrink. checkRotation must detect it via the path, not the stale open fd.
func TestTailFollower_SurvivesRenameRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(path, []byte("old-line\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	tf := newTailFollower(f, path)
	var offset int64
	line, err := tf.next(&offset)
	if err != nil || line != "old-line" {
		t.Fatalf("first next() = (%q, %v), want (old-line, nil)", line, err)
	}

	if err := os.Rename(path, filepath.Join(dir, "events.jsonl.1")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := os.WriteFile(path, []byte("new-line\n"), 0o644); err != nil {
		t.Fatalf("write new file: %v", err)
	}

	line, err = tf.next(&offset)
	if err != nil || line != "new-line" {
		t.Fatalf("post-rotation next() = (%q, %v), want (new-line, nil)", line, err)
	}
}

// TestTailFollower_NoRotationIsNoOp is the control: an ordinary append must
// never trigger a reset.
func TestTailFollower_NoRotationIsNoOp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte("line-one\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	tf := newTailFollower(f, path)
	var offset int64
	if _, err := tf.next(&offset); err != nil {
		t.Fatalf("expected first line to read, got error: %v", err)
	}
	afterFirst := offset

	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("reopen for append: %v", err)
	}
	if _, err := fh.WriteString("line-two\n"); err != nil {
		t.Fatalf("append: %v", err)
	}
	fh.Close()

	newOffset, rotated := tf.checkRotation(offset)
	if rotated {
		t.Fatalf("checkRotation fired on an ordinary append, offset %d -> %d", offset, newOffset)
	}
	if newOffset != afterFirst {
		t.Errorf("checkRotation changed offset on a no-op check: %d -> %d", afterFirst, newOffset)
	}
}

const evilJSONL = `{"ts":"2026-11-23T10:00:00Z","session":"s1","session_full":"s1","session_root":"s1","tag":"READ","display":"a\u001b]0;pwn\u0007b\u009bc","agent_name":"@x\u001b[2J","team":"t\u001b"}` + "\n"

func evilFile(t *testing.T) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(p, []byte(evilJSONL), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func cleanRecord(t *testing.T, where string, r render.Record) {
	t.Helper()
	for _, s := range []string{r.Display, r.AgentName, r.Team} {
		for _, c := range s {
			if c == 0x1b || c == 0x07 || (c >= 0x80 && c <= 0x9f) {
				t.Fatalf("%s: control rune %U survived in %q", where, c, s)
			}
		}
	}
	if r.Display != "a]0;pwnb"+"c" && r.Display == "" {
		t.Fatalf("%s: record lost", where)
	}
}

func TestFeedHistoryRecordsAreSanitised(t *testing.T) {
	recs, err := collectHistory(evilFile(t), 10, "")
	if err != nil || len(recs) != 1 {
		t.Fatalf("recs=%v err=%v", recs, err)
	}
	cleanRecord(t, "collectHistory", recs[0])
}

func TestFeedTailRecordsAreSanitised(t *testing.T) {
	f := evilFile(t)
	ch := startTail(f, f.Name(), 0, "")
	select {
	case r := <-ch:
		cleanRecord(t, "startTail", r)
	case <-time.After(3 * time.Second):
		t.Fatal("no record from the tail")
	}
}
