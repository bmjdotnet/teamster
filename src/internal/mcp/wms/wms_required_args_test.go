package wms

import (
	"encoding/json"
	"strings"
	"testing"
)

// callWithNilStore dispatches a tool call against a nil store/engine. A call
// that reaches a handler dereferences the nil store and panics; the recover
// turns that into a reported "handler ran" so the test can name the tool.
func callWithNilStore(t *testing.T, name string, args map[string]interface{}) (called bool, cerr *CallError) {
	t.Helper()
	raw, err := json.Marshal(map[string]interface{}{"name": name, "arguments": args})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			called = true
		}
	}()
	_, cerr = HandleToolCall(nil, nil, raw)
	return false, cerr
}

// TestToolDefs_RequiredArgsEnforced derives its tool list from ToolDefs, so a
// newly added tool that declares a required arg is covered automatically. For
// every declared required arg it checks, for both name forms, that a missing,
// empty, whitespace-only, null, or non-string value is rejected with an error
// naming the tool and the argument, before any handler runs.
func TestToolDefs_RequiredArgsEnforced(t *testing.T) {
	checked := 0
	for _, def := range ToolDefs {
		name := def["name"].(string)
		schema := def["inputSchema"].(map[string]interface{})
		rawReq, present := schema["required"]
		req, isStrings := rawReq.([]string)
		if present && !isStrings {
			t.Errorf("%s: inputSchema required is %T, must be []string, the one form every ToolDefs entry uses", name, rawReq)
			continue
		}
		props, _ := schema["properties"].(map[string]interface{})
		for _, key := range req {
			prop, _ := props[key].(map[string]interface{})
			if prop["type"] != "string" {
				t.Errorf("%s: required arg %q has type %v; validateRequired treats only string-typed args as empty-when-blank, so a non-string required arg would accept any non-null value; extend the rule before declaring one", name, key, prop["type"])
				continue
			}
			for _, toolName := range []string{name, "wms." + strings.TrimPrefix(name, "wms_")} {
				bad := map[string]interface{}{
					"missing":    nil,
					"empty":      "",
					"whitespace": "  \t",
					"null":       json.RawMessage("null"),
					"non-string": 42,
				}
				for label, val := range bad {
					args := map[string]interface{}{}
					for _, other := range req {
						args[other] = "x"
					}
					if label != "missing" {
						args[key] = val
					} else {
						delete(args, key)
					}
					called, cerr := callWithNilStore(t, toolName, args)
					checked++
					if called {
						t.Errorf("%s: handler ran with required %q %s", toolName, key, label)
						continue
					}
					if cerr == nil {
						t.Errorf("%s: no error with required %q %s", toolName, key, label)
						continue
					}
					if cerr.Code != -32602 || !strings.Contains(cerr.Message, "missing required parameter(s): ") || !strings.Contains(cerr.Message, name) || !namesParam(cerr.Message, key) {
						t.Errorf("%s: required %q %s: error %d %q must be -32602 and name tool and arg", toolName, key, label, cerr.Code, cerr.Message)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no required args found in ToolDefs; test derived nothing")
	}
}

// TestValidateRequired_ValidCallPasses is the positive control: a call with
// all required args present must get past the guard. wms_classifyEntity with
// a nil store returns a stub without touching the store.
func TestValidateRequired_ValidCallPasses(t *testing.T) {
	called, cerr := callWithNilStore(t, "wms_classifyEntity", map[string]interface{}{"entityType": "outcome", "entityID": "x"})
	if called || cerr != nil {
		t.Fatalf("valid call rejected or panicked: called=%v err=%v", called, cerr)
	}
}

// namesParam reports whether msg's missing-parameter list names key as a
// whole entry, so "id" is not satisfied by "entityID".
func namesParam(msg, key string) bool {
	_, list, ok := strings.Cut(msg, "missing required parameter(s): ")
	if !ok {
		return false
	}
	list, _, _ = strings.Cut(list, ";")
	for _, k := range strings.Split(list, ", ") {
		if k == key {
			return true
		}
	}
	return false
}
