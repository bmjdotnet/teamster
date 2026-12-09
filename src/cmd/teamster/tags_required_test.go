package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/wms"
)

func TestApplyTagRequired(t *testing.T) {
	s, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "topic", Category: "context", Values: []string{"a"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	required := func() bool {
		keys, _ := s.TagKeys(ctx)
		for _, k := range keys {
			if k.Key == "topic" {
				return k.Required
			}
		}
		t.Fatal("topic missing")
		return false
	}

	if err := applyTagRequired(ctx, s, "topic", true); err != nil || !required() {
		t.Fatalf("on: err=%v required=%v, want nil/true", err, required())
	}
	if err := applyTagRequired(ctx, s, "topic", false); err != nil || required() {
		t.Fatalf("off: err=%v required=%v, want nil/false", err, required())
	}
	if err := applyTagRequired(ctx, s, "no-such-key", true); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown key = %v, want ErrNotFound", err)
	}
	// Engine-managed keys: clearing required is refused by the store; setting it ON
	// is allowed (the way back for an operator who cleared it earlier).
	if err := applyTagRequired(ctx, s, "work-type", false); err == nil || !strings.Contains(err.Error(), "engine-managed key") {
		t.Errorf("work-type off = %v, want an engine-managed refusal", err)
	}
	if err := applyTagRequired(ctx, s, "work-type", true); err != nil {
		t.Errorf("work-type on = %v, want nil", err)
	}
}

func TestRunTagsRequired_BadArgs(t *testing.T) {
	for _, args := range [][]string{{}, {"k"}, {"k", "maybe"}, {"k", "on", "extra"}} {
		if rc := runTagsRequired(args); rc != 2 {
			t.Errorf("runTagsRequired(%v) = %d, want 2", args, rc)
		}
	}
}
