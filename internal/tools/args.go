package tools

// Argument validation (dsh-tools json-schema.ts checkValue): the JSON Schema
// subset dsh tools declare (type, oneOf, properties, required,
// additionalProperties, items, enum, const), with dsh's violation wording. A
// call whose arguments break the schema fails with INVALID_ARGS before its body
// runs, as defineTool's execute does.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
)

// Error codes of the tool layer (dsh-tools error-codes.ts and the plugins).
const (
	CodeInvalidArgs         = "INVALID_ARGS"
	CodeApprovalRejected    = "APPROVAL_REJECTED"
	CodeApprovalCancelled   = "APPROVAL_CANCELLED"
	CodeApprovalUnavailable = "APPROVAL_UNAVAILABLE"
	CodeUnavailable         = "TOOL_CONTEXT_UNAVAILABLE"
	CodePolicyDenied        = "TOOL_POLICY_DENIED"
)

type schemaNode struct {
	Type                 string                `json:"type"`
	OneOf                []schemaNode          `json:"oneOf"`
	Properties           map[string]schemaNode `json:"properties"`
	Required             []string              `json:"required"`
	AdditionalProperties json.RawMessage       `json:"additionalProperties"`
	Items                *schemaNode           `json:"items"`
	Enum                 []json.RawMessage     `json:"enum"`
	Const                json.RawMessage       `json:"const"`
}

func diagnosticPath(path string) string {
	if path == "" {
		return "arguments"
	}
	return path
}

func propertyPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// Validate checks args against a tool's parameter schema and returns dsh's
// violations; none means valid.
func Validate(parameters, args json.RawMessage) []string {
	var node schemaNode
	if err := json.Unmarshal(parameters, &node); err != nil {
		return []string{"the tool schema is not valid JSON: " + err.Error()}
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return []string{`"arguments" must be a lossless JSON object`}
	}
	return checkValue(node, value, "")
}

func checkValue(node schemaNode, value any, path string) []string {
	if len(node.OneOf) > 0 {
		matches := 0
		for _, branch := range node.OneOf {
			if len(checkValue(branch, value, path)) == 0 {
				matches++
			}
		}
		if matches == 1 {
			return nil
		}
		return []string{fmt.Sprintf(`"%s" must match exactly one oneOf branch (matched %d)`, diagnosticPath(path), matches)}
	}
	switch node.Type {
	case "":
		return nil
	case "object":
		object, ok := value.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf(`"%s" must be an object`, diagnosticPath(path))}
		}
		var out []string
		for _, key := range node.Required {
			if _, ok := object[key]; !ok {
				out = append(out, fmt.Sprintf(`missing required property "%s"`, propertyPath(path, key)))
			}
		}
		for _, key := range sortedKeys(node.Properties) {
			if v, ok := object[key]; ok {
				out = append(out, checkValue(node.Properties[key], v, propertyPath(path, key))...)
			}
		}
		if strings.TrimSpace(string(node.AdditionalProperties)) == "false" {
			for _, key := range sortedKeys(object) {
				if _, ok := node.Properties[key]; !ok {
					out = append(out, fmt.Sprintf(`"%s" is not a declared property (additionalProperties: false)`, propertyPath(path, key)))
				}
			}
		}
		return out
	case "array":
		list, ok := value.([]any)
		if !ok {
			return []string{fmt.Sprintf(`"%s" must be an array`, diagnosticPath(path))}
		}
		var out []string
		if node.Items != nil {
			for i, item := range list {
				out = append(out, checkValue(*node.Items, item, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
		return out
	case "string":
		if _, ok := value.(string); !ok {
			return []string{fmt.Sprintf(`"%s" must be a string`, diagnosticPath(path))}
		}
	case "number":
		if _, ok := value.(json.Number); !ok {
			return []string{fmt.Sprintf(`"%s" must be a number`, diagnosticPath(path))}
		}
	case "integer":
		n, ok := value.(json.Number)
		f, err := n.Float64()
		if !ok || err != nil || f != math.Trunc(f) {
			return []string{fmt.Sprintf(`"%s" must be an integer`, diagnosticPath(path))}
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return []string{fmt.Sprintf(`"%s" must be a boolean`, diagnosticPath(path))}
		}
	case "null":
		if value != nil {
			return []string{fmt.Sprintf(`"%s" must be null`, diagnosticPath(path))}
		}
	}
	return checkScalar(node, value, path)
}

func checkScalar(node schemaNode, value any, path string) []string {
	encoded, _ := json.Marshal(value)
	if len(node.Enum) > 0 {
		found := false
		for _, allowed := range node.Enum {
			if jsonEqual(allowed, encoded) {
				found = true
				break
			}
		}
		if !found {
			list, _ := json.Marshal(node.Enum)
			return []string{fmt.Sprintf(`"%s" must be one of %s`, diagnosticPath(path), list)}
		}
	}
	if len(node.Const) > 0 && !jsonEqual(node.Const, encoded) {
		return []string{fmt.Sprintf(`"%s" must be %s`, diagnosticPath(path), node.Const)}
	}
	return nil
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ex, _ := json.Marshal(x)
	ey, _ := json.Marshal(y)
	return bytes.Equal(ex, ey)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// argsError is dsh's ToolArgsError.
func argsError(violations []string) error {
	return &agent.ToolError{Name: "ToolArgsError", Code: CodeInvalidArgs, Message: "invalid arguments: " + strings.Join(violations, "; ")}
}

// errorCode is the dsh code an error carries, if any.
func errorCode(err error) string {
	var te *agent.ToolError
	if errors.As(err, &te) {
		return te.Code
	}
	return ""
}

// toolError is a failure with a dsh error identity.
func toolError(name, code, message string) error {
	return &agent.ToolError{Name: name, Code: code, Message: message}
}

// decode validates a call's arguments against its schema and decodes them.
func decode(schema Schema, call agent.ToolCall, into any) error {
	if violations := Validate(schema.Parameters, call.Arguments); len(violations) > 0 {
		return argsError(violations)
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(call.Arguments, into); err != nil {
		return argsError([]string{err.Error()})
	}
	return nil
}

// errorText is a failed result the model reads (dsh renders "Error: <message>").
func errorResult(message string, info *agent.ToolError) agent.ToolResult {
	if info != nil && info.Message == "" {
		copied := *info
		copied.Message = message
		info = &copied
	}
	return agent.ToolResult{Content: textBlocks("Error: " + message), IsError: true, Error: info}
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}
