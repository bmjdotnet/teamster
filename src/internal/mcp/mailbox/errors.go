package mailbox

import (
	"encoding/json"
	"errors"

	mb "github.com/bmjdotnet/teamster/internal/mailbox"
)

// CallError represents a JSON-RPC error for a tools/call.
type CallError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
}

func (e *CallError) Error() string { return e.Message }

// Result is the MCP tools/call success result.
type Result struct {
	Content []map[string]interface{} `json:"content"`
}

// TextResult wraps a text string in the MCP content envelope.
func TextResult(text string) Result {
	return Result{Content: []map[string]interface{}{{"type": "text", "text": text}}}
}

// JSONResult wraps a marshaled value in the MCP content envelope.
func JSONResult(v interface{}) Result {
	data, _ := json.Marshal(v)
	return TextResult(string(data))
}

func FormatError(e *CallError) map[string]interface{} {
	result := map[string]interface{}{"code": e.Code, "message": e.Message}
	if e.Reason != "" {
		result["reason"] = e.Reason
	}
	return result
}

func validationErr(msg string) *CallError {
	return &CallError{Code: -32602, Message: msg, Reason: "VALIDATION_ERROR"}
}

func forbiddenErr(msg string) *CallError {
	return &CallError{Code: -32003, Message: msg, Reason: "FORBIDDEN"}
}

func notFoundErr(msg string) *CallError {
	return &CallError{Code: -32000, Message: msg, Reason: "NOT_FOUND"}
}

func internalErr(msg string) *CallError {
	return &CallError{Code: -32000, Message: msg}
}

func classifyStoreErr(err error) *CallError {
	if errors.Is(err, mb.ErrValidation) {
		return validationErr(err.Error())
	}
	if errors.Is(err, mb.ErrNotFound) {
		return notFoundErr(err.Error())
	}
	return internalErr(err.Error())
}
