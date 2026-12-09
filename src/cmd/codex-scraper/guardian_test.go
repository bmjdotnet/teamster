package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	gRoot = "01a24536-c272-76e2-9989-e213e93950b0"
	gSub  = "01a2453f-6544-7f50-87e3-d62e084e4ea8"
	gG1   = "01a2453d-1c57-7e01-b9d8-9616f9d4a7e6"
	gG2   = "01a2453f-65cf-7363-83a6-1809b062eb4c"
)

func guardianMetaLine(id, sessionID, parent string) string {
	b, _ := json.Marshal(map[string]any{
		"timestamp": "2026-12-05T08:06:02.726Z",
		"type":      "session_meta",
		"payload": map[string]any{
			"id": id, "session_id": sessionID, "parent_thread_id": parent,
			"cwd": "/w", "originator": "codex-tui", "cli_version": "0.174.0",
			"thread_source": "guardian_review",
		},
	})
	return string(b)
}

func writeParents(t *testing.T, dir, model string) {
	t.Helper()
	root := []string{sessionMetaLine(gRoot, "/w", "codex-tui", "0.174.0")}
	if model != "" {
		root = append(root, turnContextLine(model), tokenCountLine(1000, 100, 400, 10))
	}
	writeLines(t, filepath.Join(dir, "rollout-b-"+gRoot+".jsonl"), root)
	writeLines(t, filepath.Join(dir, "rollout-c-"+gSub+".jsonl"), []string{
		subagentSessionMetaLine(gSub, gRoot, gRoot, "/w", "codex-tui", "0.174.0", "worker", "Poincare"),
		turnContextLine("gpt-6.2-sol"), tokenCountLine(500, 50, 100, 5),
	})
}

func writeGuardian(t *testing.T, dir, prefix, gid, parent string) string {
	t.Helper()
	p := filepath.Join(dir, prefix+gid+".jsonl")
	writeLines(t, p, []string{
		guardianMetaLine(gid, gRoot, parent),
		turnContextLine("codex-auto-review"),
		tokenUsageRecordLine(23213, 125, 6016, 63),
	})
	return p
}

func rowsFor(cap *captureServer, gid string) []telemetryRow {
	var out []telemetryRow
	for _, r := range cap.rows {
		if strings.HasPrefix(r.MessageID, "codex:"+gid+":") {
			out = append(out, r)
		}
	}
	return out
}

func pollDir(t *testing.T, s *scraper, dir string) {
	t.Helper()
	s.roots = []string{dir}
	if s.cursorPath == "" {
		s.cursorPath = filepath.Join(t.TempDir(), "cursors.json")
	}
	if err := s.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestGuardian_BooksUnderParentNameAndModel(t *testing.T) {
	s, cap, up := newTestScraper(t)
	dir := t.TempDir()
	writeParents(t, dir, "gpt-6.2-astra")
	writeGuardian(t, dir, "rollout-d-", gG1, gRoot)
	writeGuardian(t, dir, "rollout-e-", gG2, gSub)
	pollDir(t, s, dir)

	g1, g2 := rowsFor(cap, gG1), rowsFor(cap, gG2)
	if len(g1) != 1 || len(g2) != 1 {
		t.Fatalf("rows g1=%d g2=%d, want 1 each", len(g1), len(g2))
	}
	if g1[0].AgentName != "" || g1[0].Model != "gpt-6.2-astra" || g1[0].SessionID != gRoot {
		t.Errorf("g1 = %+v", g1[0])
	}
	if g2[0].AgentName != "@Poincare" || g2[0].Model != "gpt-6.2-sol" || g2[0].SessionID != gRoot {
		t.Errorf("g2 = %+v", g2[0])
	}
	if g1[0].CostUSD <= 0 || g2[0].CostUSD <= 0 {
		t.Errorf("guardian rows not priced: %v %v", g1[0].CostUSD, g2[0].CostUSD)
	}
	for _, c := range up.idents {
		if c.AgentID == gG1 || c.AgentID == gG2 {
			t.Errorf("guardian registered a session: %+v", c)
		}
	}
	for _, c := range up.calls {
		if c.AgentName == "@"+gG1[len(gG1)-8:] {
			t.Errorf("guardian session row written: %+v", c)
		}
	}
}

func TestGuardian_ParentNotYetSeenWaitsThenBooksOnce(t *testing.T) {
	s, cap, _ := newTestScraper(t)
	dir := t.TempDir()
	gp := writeGuardian(t, dir, "rollout-a-", gG1, gRoot) // sorts before the parent
	pollDir(t, s, dir)
	pollDir(t, s, dir)
	if n := len(rowsFor(cap, gG1)); n != 0 {
		t.Fatalf("booked %d rows before the parent was known", n)
	}
	cur := s.cursors[gp]
	if cur.Seq != 0 || !s.guardianWarned[gG1] {
		t.Errorf("cursor seq=%d warned=%v", cur.Seq, s.guardianWarned[gG1])
	}
	writeParents(t, dir, "gpt-6.2-astra")
	pollDir(t, s, dir)
	rows := rowsFor(cap, gG1)
	if len(rows) != 1 || rows[0].AgentName != "" || rows[0].Model != "gpt-6.2-astra" {
		t.Fatalf("rows = %+v", rows)
	}
	pollDir(t, s, dir)
	if n := len(rowsFor(cap, gG1)); n != 1 {
		t.Errorf("rebooked: %d rows", n)
	}
}

func TestGuardian_ParentWithoutModelWaits(t *testing.T) {
	s, cap, _ := newTestScraper(t)
	dir := t.TempDir()
	writeParents(t, dir, "")
	writeGuardian(t, dir, "rollout-d-", gG1, gRoot)
	pollDir(t, s, dir)
	if n := len(rowsFor(cap, gG1)); n != 0 {
		t.Errorf("booked %d rows with no parent model", n)
	}
}

func TestGuardian_WaitSurvivesRestart(t *testing.T) {
	s, cap, _ := newTestScraper(t)
	dir := t.TempDir()
	s.cursorPath = filepath.Join(dir, "cursors.json")
	sess := filepath.Join(dir, "sessions")
	if err := os.Mkdir(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	writeGuardian(t, sess, "rollout-a-", gG1, gRoot)
	pollDir(t, s, sess)
	writeParents(t, sess, "gpt-6.2-astra")
	s2, _, _ := newTestScraper(t)
	s2.cursorPath = s.cursorPath
	s2.client, s2.telemetryURL = s.client, s.telemetryURL
	if err := s2.loadCursors(); err != nil {
		t.Fatal(err)
	}
	pollDir(t, s2, sess)
	if n := len(rowsFor(cap, gG1)); n != 1 {
		t.Errorf("rows after restart = %d, want 1", n)
	}
}

func TestGuardian_LegacyCursorMigratedOnce(t *testing.T) {
	s, cap, _ := newTestScraper(t)
	dir := t.TempDir()
	writeParents(t, dir, "gpt-6.2-astra")
	gp := writeGuardian(t, dir, "rollout-d-", gG1, gRoot)
	pollDir(t, s, dir)
	cur := s.cursors[gp]
	cur.Guardian, cur.IdentityV2, cur.ParentThreadID = false, false, ""
	cur.AgentName, cur.Model = "@"+gG1[:8], ""
	f, _ := os.OpenFile(gp, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(tokenUsageRecordLine(1000, 10, 100, 1) + "\n")
	f.Close()
	pollDir(t, s, dir)
	rows := rowsFor(cap, gG1)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	last := rows[1]
	if last.AgentName != "" || last.Model != "gpt-6.2-astra" || !cur.Guardian || !cur.IdentityV2 {
		t.Errorf("migrated row = %+v guardian=%v v2=%v", last, cur.Guardian, cur.IdentityV2)
	}
}

func TestMigrateIdentity_NamelessSubagentReRegisters(t *testing.T) {
	s, cap, up := newTestScraper(t)
	dir := t.TempDir()
	writeParents(t, dir, "gpt-6.2-astra")
	p := filepath.Join(dir, "rollout-n-01a2453f-0000-7000-8000-00000000abcd.jsonl")
	const nid = "01a2453f-0000-7000-8000-00000000abcd"
	writeLines(t, p, []string{
		subagentSessionMetaLine(nid, gRoot, gRoot, "/w", "codex-tui", "0.174.0", "", ""),
		turnContextLine("gpt-6.2-sol"), tokenCountLine(10, 1, 0, 0),
	})
	pollDir(t, s, dir)
	cur := s.cursors[p]
	cur.IdentityV2, cur.AgentName, cur.PendingRegistration = false, "@"+nid[:8], false
	n := len(up.calls)
	pollDir(t, s, dir)
	if cur.AgentName != "@0000abcd"[:1]+nid[len(nid)-8:] {
		t.Fatalf("name = %q", cur.AgentName)
	}
	if len(up.calls) <= n || up.calls[len(up.calls)-1].AgentName != cur.AgentName {
		t.Errorf("no /session post for the renamed thread: %d calls, was %d", len(up.calls), n)
	}
	_ = cap
}

func TestGuardian_ParentLookupPrefersFurtherReadCursor(t *testing.T) {
	s, _, _ := newTestScraper(t)
	s.cursors["a"] = &cursorEntry{ThreadID: gRoot, Model: "old", Offset: 5}
	s.cursors["b"] = &cursorEntry{ThreadID: gRoot, Model: "new", Offset: 50}
	for i := 0; i < 20; i++ {
		_, m, ok := s.guardianBooking(&cursorEntry{ThreadID: gG1, ParentThreadID: gRoot, Guardian: true})
		if !ok || m != "new" {
			t.Fatalf("model = %q ok=%v", m, ok)
		}
	}
}
