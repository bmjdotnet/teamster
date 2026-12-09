package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/wms"
)

// SQLite coverage for the tag-key retire/resurrect/delete contract; mirrors the
// mysql tag_admin_test.go cases (sqlite had no tag_admin tests before).

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	s, err := New(":memory:")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const oid = "out-tagadmin"
	if err := s.CreateOutcome(context.Background(), &wms.Outcome{ID: oid, Title: "o", Status: wms.StatusActive}); err != nil {
		t.Fatalf("seed outcome: %v", err)
	}
	return s, oid
}

func boundValues(t *testing.T, s *Store, entityType, entityID, key string) []string {
	t.Helper()
	tags, err := s.GetEntityTags(context.Background(), entityType, entityID)
	if err != nil {
		t.Fatalf("GetEntityTags: %v", err)
	}
	var out []string
	for _, tg := range tags {
		if tg.TagKey == key {
			out = append(out, tg.TagValue)
		}
	}
	return out
}

func TestDeleteTagKey_CascadesBindings(t *testing.T) {
	s, oid := newTestStore(t)
	ctx := context.Background()
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "scratch", Category: "context", Values: []string{"a", "b"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.TagEntity(ctx, "outcome", oid, "scratch", "a", "manual", ""); err != nil {
		t.Fatalf("TagEntity: %v", err)
	}
	if n, err := s.TagBindingCount(ctx, "scratch"); err != nil || n != 1 {
		t.Fatalf("TagBindingCount = %d, %v; want 1", n, err)
	}
	n, err := s.DeleteTagKey(ctx, "scratch")
	if err != nil || n != 2 {
		t.Fatalf("DeleteTagKey = %d, %v; want 2 rows", n, err)
	}
	if got := boundValues(t, s, "outcome", oid, "scratch"); len(got) != 0 {
		t.Errorf("binding survived DeleteTagKey (FK cascade not active?): %v", got)
	}
}

// keyRetiredState returns TagKeys' Retired flag for key (and whether it exists).
func keyRetiredState(t *testing.T, s *Store, key string) (retired, found bool) {
	t.Helper()
	keys, err := s.TagKeys(context.Background())
	if err != nil {
		t.Fatalf("TagKeys: %v", err)
	}
	for _, k := range keys {
		if k.Key == key {
			return k.Retired, true
		}
	}
	return false, false
}

// Key-level retire sets retired=1 on every row (sentinel included), keeps
// bindings, surfaces through TagKeys.Retired, and UnretireTag restores it —
// clearing individually-retired values too (documented consequence).
func TestRetireTag_SetsRetiredAndUnretireRestores(t *testing.T) {
	s, oid := newTestStore(t)
	ctx := context.Background()

	if err := s.DefineTag(ctx, wms.TagSpec{Key: "gizmo", Category: "context", Values: []string{"a", "b"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.TagEntity(ctx, "outcome", oid, "gizmo", "a", "manual", ""); err != nil {
		t.Fatalf("TagEntity: %v", err)
	}
	if err := s.RetireTagValue(ctx, "gizmo", "b"); err != nil {
		t.Fatalf("RetireTagValue: %v", err)
	}
	if r, _ := keyRetiredState(t, s, "gizmo"); r {
		t.Fatalf("key reported retired while value a is live")
	}

	if err := s.RetireTag(ctx, "gizmo"); err != nil {
		t.Fatalf("RetireTag: %v", err)
	}
	if r, ok := keyRetiredState(t, s, "gizmo"); !ok || !r {
		t.Errorf("after RetireTag: found=%v retired=%v, want true/true", ok, r)
	}
	vals, err := s.TagValues(ctx, "gizmo")
	if err != nil {
		t.Fatalf("TagValues: %v", err)
	}
	for _, v := range vals {
		if !v.Retired || v.IsSeed {
			t.Errorf("value %s retired=%v isSeed=%v, want true/false", v.Value, v.Retired, v.IsSeed)
		}
	}
	if got := boundValues(t, s, "outcome", oid, "gizmo"); len(got) != 1 {
		t.Errorf("bindings after RetireTag = %v, want preserved", got)
	}
	found, err := s.SearchTags(ctx, "gizmo", "")
	if err != nil {
		t.Fatalf("SearchTags: %v", err)
	}
	if len(found) != 0 {
		t.Errorf("SearchTags returned %d rows for a retired key, want 0", len(found))
	}

	if err := s.UnretireTag(ctx, "gizmo"); err != nil {
		t.Fatalf("UnretireTag: %v", err)
	}
	if r, _ := keyRetiredState(t, s, "gizmo"); r {
		t.Errorf("key still retired after UnretireTag")
	}
	vals, _ = s.TagValues(ctx, "gizmo")
	for _, v := range vals {
		if v.Retired || !v.IsSeed {
			t.Errorf("value %s retired=%v isSeed=%v after unretire, want false/true (individually-retired b is cleared)", v.Value, v.Retired, v.IsSeed)
		}
	}
	if got := boundValues(t, s, "outcome", oid, "gizmo"); len(got) != 1 {
		t.Errorf("bindings after UnretireTag = %v, want preserved", got)
	}
}

func TestUnretireTag_Guards(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	if err := s.UnretireTag(ctx, "phase"); err == nil {
		t.Errorf("UnretireTag(phase) should refuse a system-managed key")
	}
	if err := s.UnretireTag(ctx, "no-such-key"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UnretireTag(missing) = %v, want ErrNotFound", err)
	}
	if err := s.UnretireTag(ctx, ""); err == nil {
		t.Errorf("UnretireTag(\"\") should error")
	}
}

// AddTagValue on a fully retired key must join it retired, or the key silently
// un-retires.
func TestAddTagValue_RetiredKeyStaysRetired(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "gadgetry", Category: "context", Values: []string{"a"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.RetireTag(ctx, "gadgetry"); err != nil {
		t.Fatalf("RetireTag: %v", err)
	}
	if err := s.AddTagValue(ctx, "gadgetry", "b", ""); err != nil {
		t.Fatalf("AddTagValue: %v", err)
	}
	if r, _ := keyRetiredState(t, s, "gadgetry"); !r {
		t.Errorf("AddTagValue un-retired the key")
	}
	// Live key: new value stays live.
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "livekey", Category: "context", Values: []string{"a"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.AddTagValue(ctx, "livekey", "b", ""); err != nil {
		t.Fatalf("AddTagValue: %v", err)
	}
	if r, _ := keyRetiredState(t, s, "livekey"); r {
		t.Errorf("live key reported retired after AddTagValue")
	}
}

func TestDeleteTagKey_RefusesSystemManaged(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	for _, k := range []string{"phase", "work-type", "resolution", "lifecycle"} {
		if _, err := s.DeleteTagKey(ctx, k); err == nil {
			t.Errorf("DeleteTagKey(%s) should refuse a system-managed key", k)
		}
	}
	if vals, _ := s.TagValues(ctx, "phase"); len(vals) == 0 {
		t.Errorf("phase rows were deleted")
	}
}

func retiredOf(t *testing.T, s *Store, key, value string) bool {
	t.Helper()
	vals, err := s.TagValues(context.Background(), key)
	if err != nil {
		t.Fatalf("TagValues: %v", err)
	}
	for _, v := range vals {
		if v.Value == value {
			return v.Retired
		}
	}
	t.Fatalf("value %s:%s not found", key, value)
	return false
}

// Binding a retired key with a NEW value must not un-retire it (create-on-apply
// mints the value row retired); binding itself still succeeds. A brand-new key
// (no rows -> MIN is NULL) still works, and re-tagging an existing value never
// alters its retired flag in either direction.
func TestTagEntity_CreateOnApplyInheritsKeyRetired(t *testing.T) {
	s, oid := newTestStore(t)
	ctx := context.Background()

	if err := s.DefineTag(ctx, wms.TagSpec{Key: "oldkey", Category: "context", Values: []string{"a"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.RetireTag(ctx, "oldkey"); err != nil {
		t.Fatalf("RetireTag: %v", err)
	}
	if err := s.TagEntity(ctx, "outcome", oid, "oldkey", "fresh", "manual", ""); err != nil {
		t.Fatalf("TagEntity retired key new value: %v", err)
	}
	if r, _ := keyRetiredState(t, s, "oldkey"); !r {
		t.Errorf("tagging a retired key with a new value un-retired the key")
	}
	if got := boundValues(t, s, "outcome", oid, "oldkey"); len(got) != 1 || got[0] != "fresh" {
		t.Errorf("binding = %v, want [fresh]", got)
	}

	// Brand-new key: no rows, must not error and must be live.
	if err := s.TagEntity(ctx, "outcome", oid, "brandnew", "x", "manual", ""); err != nil {
		t.Fatalf("TagEntity brand-new key: %v", err)
	}
	if r, ok := keyRetiredState(t, s, "brandnew"); !ok || r {
		t.Errorf("brand-new key found=%v retired=%v, want true/false", ok, r)
	}

	// Re-tagging existing values leaves their flags alone, both directions.
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "mixed", Category: "context", Cardinality: "multi", Values: []string{"live", "dead"}}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.RetireTagValue(ctx, "mixed", "dead"); err != nil {
		t.Fatalf("RetireTagValue: %v", err)
	}
	for _, v := range []string{"live", "dead"} {
		if err := s.TagEntity(ctx, "outcome", oid, "mixed", v, "manual", ""); err != nil {
			t.Fatalf("TagEntity mixed:%s: %v", v, err)
		}
	}
	if retiredOf(t, s, "mixed", "live") {
		t.Errorf("re-tagging live value retired it")
	}
	if !retiredOf(t, s, "mixed", "dead") {
		t.Errorf("re-tagging retired value un-retired it")
	}
}

// Sticky retire: every writer into tags stamps new rows with the key's retired
// state, so re-declaring a retired key (DefineTag, the install-time
// ReconcileVocabulary, product/integration seeding) never un-retires it.
func TestRetiredKeyStaysRetired_AcrossVocabularyWriters(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	mk := func(key string, values ...string) {
		t.Helper()
		if err := s.DefineTag(ctx, wms.TagSpec{Key: key, Category: "context", Values: values}); err != nil {
			t.Fatalf("DefineTag %s: %v", key, err)
		}
		if err := s.RetireTag(ctx, key); err != nil {
			t.Fatalf("RetireTag %s: %v", key, err)
		}
	}
	assertRetired := func(key, how string) {
		t.Helper()
		if r, ok := keyRetiredState(t, s, key); !ok || !r {
			t.Errorf("%s: key %s found=%v retired=%v, want true/true", how, key, ok, r)
		}
	}

	mk("k1", "v1")
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "k1", Category: "context", Values: []string{"v1", "v2"}}); err != nil {
		t.Fatalf("DefineTag extra value: %v", err)
	}
	assertRetired("k1", "DefineTag with a new value")

	mk("k2", "v1")
	if err := s.ReconcileVocabulary(ctx, []wms.TagSpec{{Key: "k2", Category: "context", Values: []string{"v1", "v2"}}}); err != nil {
		t.Fatalf("ReconcileVocabulary: %v", err)
	}
	assertRetired("k2", "ReconcileVocabulary")

	mk("k3", "v1") // explicit values => no '' sentinel row
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "k3", Category: "context"}); err != nil {
		t.Fatalf("DefineTag no values: %v", err)
	}
	assertRetired("k3", "DefineTag without values (sentinel stub)")

	if err := s.DefineTag(ctx, wms.TagSpec{Key: "product", Category: "context", Cardinality: "single", Values: []string{"p0"}}); err != nil {
		t.Fatalf("DefineTag product: %v", err)
	}
	if err := s.SetTagRequired(ctx, "product", false); err != nil { // seeded required; retire refuses required keys
		t.Fatalf("SetTagRequired product: %v", err)
	}
	if err := s.RetireTag(ctx, "product"); err != nil {
		t.Fatalf("RetireTag product: %v", err)
	}
	if err := s.SeedProductValues(ctx, []string{"newprod"}); err != nil {
		t.Fatalf("SeedProductValues: %v", err)
	}
	assertRetired("product", "SeedProductValues")

	mk("integ", "v1")
	if err := s.SeedIntegrationKeys(ctx, []store.IntegrationKey{{Key: "integ", Description: "d"}}); err != nil {
		t.Fatalf("SeedIntegrationKeys: %v", err)
	}
	assertRetired("integ", "SeedIntegrationKeys")

	// A live key is unaffected: new declared values stay live.
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "livek", Category: "context", Values: []string{"a"}}); err != nil {
		t.Fatalf("DefineTag livek: %v", err)
	}
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "livek", Category: "context", Values: []string{"a", "b"}}); err != nil {
		t.Fatalf("DefineTag livek 2: %v", err)
	}
	if r, _ := keyRetiredState(t, s, "livek"); r {
		t.Errorf("live key reported retired after DefineTag")
	}
}

// RetireTag refuses a required key in the store (not just the TUI): retiring one
// silently drops it from ListRequiredTagKeys and the classifier gate.
func TestRetireTag_RefusesRequiredKey(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	yes := true
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "reqkey", Category: "context", Values: []string{"a"}, Required: &yes}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	err := s.RetireTag(ctx, "reqkey")
	if err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("RetireTag(required key) = %v, want a 'required' refusal", err)
	}
	if r, _ := keyRetiredState(t, s, "reqkey"); r {
		t.Errorf("required key was retired despite the refusal")
	}
	if err := s.SetTagRequired(ctx, "reqkey", false); err != nil {
		t.Fatalf("SetTagRequired: %v", err)
	}
	if err := s.RetireTag(ctx, "reqkey"); err != nil {
		t.Errorf("RetireTag after clearing required: %v", err)
	}
}

// UnretireTag touches only retired rows: on a live, never-retired non-seed key
// it is a no-op (it must not promote the key to seed).
func TestUnretireTag_LiveKeyIsNoOp(t *testing.T) {
	s, oid := newTestStore(t)
	ctx := context.Background()
	if err := s.TagEntity(ctx, "outcome", oid, "adhoc", "x", "manual", ""); err != nil {
		t.Fatalf("TagEntity: %v", err)
	}
	if err := s.UnretireTag(ctx, "adhoc"); err != nil {
		t.Fatalf("UnretireTag(live): %v", err)
	}
	vals, _ := s.TagValues(ctx, "adhoc")
	if len(vals) != 1 || vals[0].IsSeed || vals[0].Retired {
		t.Errorf("live non-seed key after UnretireTag: %+v, want untouched (isSeed=false retired=false)", vals)
	}
}

// Clearing required on an engine-managed key (systemManagedKeys) is refused; setting it ON is allowed so
// an earlier clear can be undone. Non-lifecycle keys toggle freely.
func TestSetTagRequired_EngineManagedKeyOffRefusedOnAllowed(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	reqOf := func(key string) bool {
		keys, _ := s.TagKeys(ctx)
		for _, k := range keys {
			if k.Key == key {
				return k.Required
			}
		}
		t.Fatalf("%s missing", key)
		return false
	}
	if err := s.SetTagRequired(ctx, "work-type", false); err == nil || !strings.Contains(err.Error(), "engine-managed key") {
		t.Fatalf("SetTagRequired(work-type,false) = %v, want an engine-managed refusal", err)
	}
	if !reqOf("work-type") {
		t.Errorf("work-type required changed despite the refusal")
	}
	if err := s.SetTagRequired(ctx, "work-type", true); err != nil {
		t.Errorf("SetTagRequired(work-type,true) = %v, want nil", err)
	}
	// Recovery path: a lifecycle key whose required was cleared out of band can be set back ON.
	if _, err := s.db.ExecContext(ctx, `UPDATE tags SET required = 0 WHERE tag_key = 'phase'`); err != nil {
		t.Fatalf("clear phase required: %v", err)
	}
	if err := s.SetTagRequired(ctx, "phase", true); err != nil || !reqOf("phase") {
		t.Errorf("recovery ON: err=%v required=%v, want nil/true", err, reqOf("phase"))
	}
}

// The guard is by key NAME, not category: a user-defined lifecycle-category key
// outside systemManagedKeys can have required cleared (same as via DefineTag),
// so there is no stuck state and the two write paths agree.
func TestSetTagRequired_UserLifecycleCategoryKeyClearable(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	yes := true
	if err := s.DefineTag(ctx, wms.TagSpec{Key: "mystage", Category: "lifecycle", Values: []string{"a"}, Required: &yes}); err != nil {
		t.Fatalf("DefineTag: %v", err)
	}
	if err := s.SetTagRequired(ctx, "mystage", false); err != nil {
		t.Errorf("SetTagRequired(mystage,false) = %v, want nil (not engine-managed)", err)
	}
	keys, _ := s.TagKeys(ctx)
	for _, k := range keys {
		if k.Key == "mystage" && k.Required {
			t.Errorf("mystage still required after SetTagRequired(false)")
		}
	}
}
