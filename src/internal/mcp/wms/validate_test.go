package wms

import (
	"encoding/json"
	"strings"
	"testing"
)

// These tests drive validateRequired through HandleToolCall with a nil store:
// the guard runs before any store call, so a call that is correctly rejected
// never touches it. A call that wrongly reaches the store dereferences the nil
// interface; callNoStore turns that panic into a failure naming the tool.

func callNoStore(t *testing.T, name string, args map[string]interface{}) (res Result, ce *CallError, reachedStore bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]interface{}{"name": name, "arguments": args})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			reachedStore = true
		}
	}()
	res, ce = HandleToolCall(nil, nil, raw)
	return res, ce, false
}

func requiredOf(def map[string]interface{}) []string {
	return requiredKeys(def["inputSchema"].(map[string]interface{}))
}

func propsOf(def map[string]interface{}) map[string]interface{} {
	return def["inputSchema"].(map[string]interface{})["properties"].(map[string]interface{})
}

// TestRequiredArgs_EveryToolRejectsEmptyCall: every registered tool that
// declares required params rejects an argument-less call with -32602 naming
// each missing param, under both the wms_ name and the legacy wms. alias.
func TestRequiredArgs_EveryToolRejectsEmptyCall(t *testing.T) {
	covered := 0
	for _, def := range ToolDefs {
		name := def["name"].(string)
		req := requiredOf(def)
		if len(req) == 0 {
			continue
		}
		covered++
		aliases := []string{name, "wms." + strings.TrimPrefix(name, "wms_")}
		for _, n := range aliases {
			for label, args := range map[string]map[string]interface{}{"nil": nil, "empty": {}} {
				_, ce, reached := callNoStore(t, n, args)
				if reached {
					t.Errorf("%s (%s args): reached the store without validating required params", n, label)
					continue
				}
				if ce == nil || ce.Code != -32602 {
					t.Errorf("%s (%s args): got %v, want CallError -32602", n, label, ce)
					continue
				}
				for _, k := range req {
					if !strings.Contains(ce.Message, k) {
						t.Errorf("%s (%s args): message %q does not name missing param %q", n, label, ce.Message, k)
					}
				}
			}
		}
	}
	if covered < 30 {
		t.Fatalf("only %d tools declare required params; expected the registry to be walked", covered)
	}
}

// TestRequiredArgs_SchemaIsWellFormed: every required key has a declared
// property, so the string/non-string decision in argPresent is always driven
// by a real type. Also pins today's inventory: every required field is a string.
func TestRequiredArgs_SchemaIsWellFormed(t *testing.T) {
	for _, def := range ToolDefs {
		props := propsOf(def)
		for _, k := range requiredOf(def) {
			p, ok := props[k].(map[string]interface{})
			if !ok {
				t.Errorf("%s: required %q has no declared property", def["name"], k)
				continue
			}
			if p["type"] != "string" {
				t.Errorf("%s: required %q has type %v; the inventory in FINDINGS-validation.md assumed string — re-audit", def["name"], k, p["type"])
			}
		}
	}
}

// TestRequiredArgs_BlankValuesAreMissing: whitespace-only, null, and a
// non-string value for a string param all count as missing.
func TestRequiredArgs_BlankValuesAreMissing(t *testing.T) {
	for _, v := range []interface{}{"", "   ", "\t\n", nil, 42, true, []interface{}{"x"}} {
		_, ce, reached := callNoStore(t, ToolClaimWorkUnit, map[string]interface{}{"id": v})
		if reached || ce == nil || ce.Code != -32602 || !strings.Contains(ce.Message, "id") {
			t.Errorf("id=%#v: reached=%v err=%v, want -32602 naming id", v, reached, ce)
		}
	}
}

// TestRequiredArgs_NonStringRequiredPresentWhenNonNull covers the non-string
// branch directly: no tool declares one today (see SchemaIsWellFormed), so
// this synthesizes a schema to keep the branch honest.
func TestRequiredArgs_NonStringRequiredPresentWhenNonNull(t *testing.T) {
	synthetic := map[string]interface{}{
		"name": "wms_syntheticTest",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"n": map[string]interface{}{"type": "integer"},
				"b": map[string]interface{}{"type": "boolean"},
				"a": map[string]interface{}{"type": "array"},
			},
			"required": []string{"n", "b", "a"},
		},
	}
	// Mutates the package-level ToolDefs; safe only while no test in this
	// package calls t.Parallel().
	ToolDefs = append(ToolDefs, synthetic)
	defer func() { ToolDefs = ToolDefs[:len(ToolDefs)-1] }()

	if ce := validateRequired("wms_syntheticTest", map[string]interface{}{"n": 0, "b": false, "a": []interface{}{}}); ce != nil {
		t.Errorf("zero/false/empty-array are present values, got %v", ce)
	}
	ce := validateRequired("wms_syntheticTest", map[string]interface{}{"n": nil})
	if ce == nil || ce.Code != -32602 {
		t.Fatalf("got %v, want -32602", ce)
	}
	for _, k := range []string{"n", "b", "a"} {
		if !strings.Contains(ce.Message, k) {
			t.Errorf("message %q does not name %q", ce.Message, k)
		}
	}
}

// Regression: wms_claimWorkUnit {} used to answer "work unit ” not claimable
// — status is done" by claiming the ghost id=” row.
func TestRequiredArgs_Regression_ClaimWithNoArgs(t *testing.T) {
	_, ce, reached := callNoStore(t, ToolClaimWorkUnit, map[string]interface{}{})
	if reached {
		t.Fatal("wms_claimWorkUnit {} reached the store")
	}
	if ce == nil || ce.Code != -32602 || !strings.Contains(ce.Message, "missing required parameter(s): id") {
		t.Fatalf("got %v, want -32602 naming id", ce)
	}
}

// Regression: wms_updateOutcomeStatus {"outcomeID": ...} used to answer
// "not found: outcome  (GetOutcome)"; the error must now name both the missing
// param and the misnamed key.
func TestRequiredArgs_Regression_UpdateOutcomeStatusMisnamedKey(t *testing.T) {
	_, ce, reached := callNoStore(t, ToolUpdateOutcomeStatus, map[string]interface{}{
		"outcomeID": "tag-editor-key-retire-delete", "status": "review",
	})
	if reached {
		t.Fatal("wms_updateOutcomeStatus with outcomeID reached the store")
	}
	if ce == nil || ce.Code != -32602 {
		t.Fatalf("got %v, want -32602", ce)
	}
	for _, want := range []string{"missing required parameter(s): id", "unrecognized argument(s): outcomeID", "declared parameters: id, notes, resolution, status"} {
		if !strings.Contains(ce.Message, want) {
			t.Errorf("message %q lacks %q", ce.Message, want)
		}
	}
}

// Misnamed key on claim: workUnitID is the mistake three callers made.
func TestRequiredArgs_MisnamedKeyIsNamed(t *testing.T) {
	_, ce, _ := callNoStore(t, ToolClaimWorkUnit, map[string]interface{}{"workUnitID": "x"})
	if ce == nil || !strings.Contains(ce.Message, "unrecognized argument(s): workUnitID") {
		t.Fatalf("got %v, want it to name workUnitID", ce)
	}
	_, ce, _ = callNoStore(t, ToolClaimWorkUnit, map[string]interface{}{})
	if ce == nil || strings.Contains(ce.Message, "unrecognized") {
		t.Fatalf("no undeclared keys passed, but message says %v", ce)
	}
}

// TestRequiredArgs_ValidCallsPassTheGuard: for every tool, arguments that
// satisfy the schema pass validateRequired, with or without extra undeclared
// keys (which were accepted before and still are when nothing is missing), and
// through HandleToolCall's unknown-tool path unknown names are not rejected by
// the guard.
func TestRequiredArgs_ValidCallsPassTheGuard(t *testing.T) {
	for _, def := range ToolDefs {
		name := def["name"].(string)
		args := map[string]interface{}{}
		for _, k := range requiredOf(def) {
			args[k] = "v"
		}
		if ce := validateRequired(name, args); ce != nil {
			t.Errorf("%s: valid args rejected: %v", name, ce)
		}
		args["someUndeclaredKey"] = 1
		if ce := validateRequired(name, args); ce != nil {
			t.Errorf("%s: extra undeclared key rejected although nothing is missing: %v", name, ce)
		}
	}
	if ce := validateRequired("wms_noSuchTool", nil); ce != nil {
		t.Errorf("unknown tool must fall through to the dispatch default, got %v", ce)
	}
}

// TestRequiredArgs_ValidCallReachesStore: a valid call is untouched by the
// guard and still runs end to end against a real store.
func TestRequiredArgs_ValidCallReachesStore(t *testing.T) {
	store, oid := newStewardStore(t)
	const wuID = "wu-validate-positive"
	if _, ce := call(t, store, ToolCreateWorkUnit, map[string]interface{}{
		"id": wuID, "title": "positive path", "outcomeID": oid,
	}); ce != nil {
		t.Fatalf("createWorkUnit: %v", ce)
	}
	resp, ce := claimWorkUnit(t, store, wuID, "@agent-a")
	if ce != nil {
		t.Fatalf("claimWorkUnit: %v", ce)
	}
	if resp["id"] != wuID {
		t.Errorf("claimed id = %v, want %q", resp["id"], wuID)
	}
}
