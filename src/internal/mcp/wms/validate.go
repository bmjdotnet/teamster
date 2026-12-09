package wms

import (
	"fmt"
	"sort"
	"strings"
)

// validateRequired enforces the "required" array each tool declares in its own
// inputSchema, so a missing or misnamed argument is rejected at the dispatch
// boundary instead of being coerced to "" by strArg and reaching the store. The
// rules are read from ToolDefs on every call, so a new tool is covered the day
// it is added. Unknown tool names are left to HandleToolCall's default case.
//
// A required string property is missing when absent, null, not a string, or
// whitespace-only (matching strArg's TrimSpace). A required property of any
// other declared type is missing only when absent or null.
func validateRequired(name string, args map[string]interface{}) *CallError {
	def := toolDef(name)
	if def == nil {
		return nil
	}
	schema, _ := def["inputSchema"].(map[string]interface{})
	props, _ := schema["properties"].(map[string]interface{})

	var missing []string
	for _, key := range requiredKeys(schema) {
		if !argPresent(args[key], props[key]) {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	msg := fmt.Sprintf("%s: missing required parameter(s): %s", canonicalToolName(name), strings.Join(missing, ", "))
	var unknown []string
	for k := range args {
		if _, ok := props[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		declared := make([]string, 0, len(props))
		for k := range props {
			declared = append(declared, k)
		}
		sort.Strings(declared)
		msg += fmt.Sprintf("; unrecognized argument(s): %s (declared parameters: %s)",
			strings.Join(unknown, ", "), strings.Join(declared, ", "))
	}
	return &CallError{Code: -32602, Message: msg}
}

// canonicalToolName maps the legacy dotted alias (wms.claimWorkUnit) onto the
// underscore name ToolDefs registers.
func canonicalToolName(name string) string {
	if rest, ok := strings.CutPrefix(name, "wms."); ok {
		return "wms_" + rest
	}
	return name
}

func toolDef(name string) map[string]interface{} {
	name = canonicalToolName(name)
	for _, d := range ToolDefs {
		if d["name"] == name {
			return d
		}
	}
	return nil
}

func requiredKeys(schema map[string]interface{}) []string {
	switch r := schema["required"].(type) {
	case []string:
		return r
	case []interface{}:
		keys := make([]string, 0, len(r))
		for _, v := range r {
			if s, ok := v.(string); ok {
				keys = append(keys, s)
			}
		}
		return keys
	}
	return nil
}

func argPresent(v interface{}, prop interface{}) bool {
	if v == nil {
		return false
	}
	if p, _ := prop.(map[string]interface{}); p != nil && p["type"] == "string" {
		s, ok := v.(string)
		return ok && strings.TrimSpace(s) != ""
	}
	return true
}
