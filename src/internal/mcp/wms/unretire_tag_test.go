package wms

import (
	"context"
	"strings"
	"testing"
)

// wms_retireTag / wms_unretireTag round trip through the MCP handler: retire
// hides the key from SearchTags, unretire restores it, and the guards
// (system-managed key, unknown key) come back as call errors.
func TestUnretireTag_RoundTripAndGuards(t *testing.T) {
	store, _ := newStewardStore(t)
	ctx := context.Background()
	if _, ce := call(t, store, ToolDefineTag, map[string]interface{}{
		"tagKey": "gizmo", "values": []interface{}{"a"},
	}); ce != nil {
		t.Fatalf("defineTag: %v", ce)
	}
	if _, ce := call(t, store, ToolRetireTag, map[string]interface{}{"tagKey": "gizmo"}); ce != nil {
		t.Fatalf("retireTag: %v", ce)
	}
	if found, _ := store.SearchTags(ctx, "gizmo", ""); len(found) != 0 {
		t.Fatalf("retired key still searchable: %v", found)
	}
	if _, ce := call(t, store, ToolUnretireTag, map[string]interface{}{"tagKey": "gizmo"}); ce != nil {
		t.Fatalf("unretireTag: %v", ce)
	}
	if found, _ := store.SearchTags(ctx, "gizmo", ""); len(found) != 1 {
		t.Errorf("restored key searchable rows = %d, want 1", len(found))
	}
	if _, ce := call(t, store, ToolUnretireTag, map[string]interface{}{"tagKey": "phase"}); ce == nil || !strings.Contains(ce.Message, "system-managed") {
		t.Errorf("unretireTag(phase) = %v, want system-managed refusal", ce)
	}
	if _, ce := call(t, store, ToolUnretireTag, map[string]interface{}{"tagKey": "no-such-key"}); ce == nil {
		t.Errorf("unretireTag(unknown key) should error, not silently succeed")
	}
}
