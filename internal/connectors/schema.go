package connectors

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// BridgeSchema is connector-tools.js connectorSchema: the input schema a local
// agent CLI sees for a connector tool over the loopback team server. Local
// references (#/...) are expanded in place and const becomes a one-value enum;
// what the shared CLI transport cannot express (unions, recursive or outside
// references, a reference with constraints of its own) is refused, so a CLI is
// never offered a different set of arguments than the server accepts. The
// errors are the JS host's own words.
func BridgeSchema(input json.RawMessage) (json.RawMessage, error) {
	var root any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, errors.New("参数声明无效")
	}
	object, ok := root.(map[string]any)
	if !ok || object["type"] != "object" {
		return nil, errors.New("参数的根类型须为对象")
	}
	e := expander{root: root}
	out, err := e.expand(root, map[string]bool{})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, errors.New("参数声明无效")
	}
	return raw, nil
}

var (
	definitionKeys = map[string]bool{"$defs": true, "definitions": true}
	mapKeys        = map[string]bool{"properties": true, "patternProperties": true, "dependentSchemas": true}
	singleKeys     = map[string]bool{"items": true, "additionalProperties": true, "contains": true, "propertyNames": true,
		"not": true, "if": true, "then": true, "else": true, "unevaluatedProperties": true, "unevaluatedItems": true, "additionalItems": true}
	unionKeys = map[string]bool{"oneOf": true, "anyOf": true, "allOf": true, "$dynamicRef": true, "$recursiveRef": true, "$id": true}
	refKeys   = map[string]bool{"$ref": true, "description": true, "title": true, "$defs": true, "definitions": true}
)

type expander struct {
	root  any
	nodes int
}

func (e *expander) expand(schema any, ancestors map[string]bool) (any, error) {
	e.nodes++
	if e.nodes > 8192 {
		return nil, errors.New("展开的参数结构过大")
	}
	if b, ok := schema.(bool); ok {
		return b, nil
	}
	node, ok := schema.(map[string]any)
	if !ok {
		return nil, errors.New("参数声明无效")
	}
	if raw, has := node["$ref"]; has {
		ref, isString := raw.(string)
		if !isString || !strings.HasPrefix(ref, "#/") || ancestors[ref] {
			return nil, errors.New("无法展开外部或递归参数引用")
		}
		for key := range node {
			if !refKeys[key] {
				return nil, errors.New("无法完整展开带附加约束的参数引用")
			}
		}
		target := e.root
		for _, part := range strings.Split(ref[2:], "/") {
			key := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			object, isObject := target.(map[string]any)
			if !isObject {
				return nil, errors.New("参数引用不存在")
			}
			next, found := object[key]
			if !found {
				return nil, errors.New("参数引用不存在")
			}
			target = next
		}
		inner := map[string]bool{ref: true}
		for key := range ancestors {
			inner[key] = true
		}
		resolved, err := e.expand(target, inner)
		if err != nil {
			return nil, err
		}
		if description, has := node["description"]; has && description != "" && description != nil && description != false {
			if object, isObject := resolved.(map[string]any); isObject {
				copied := make(map[string]any, len(object)+1)
				for key, value := range object {
					copied[key] = value
				}
				copied["description"] = description
				return copied, nil
			}
		}
		return resolved, nil
	}
	out := map[string]any{}
	for key, value := range node {
		switch {
		case definitionKeys[key]:
			continue
		case unionKeys[key]:
			return nil, errors.New("当前 CLI 桥无法完整表示参数约束 " + key)
		case mapKeys[key]:
			members, _ := value.(map[string]any)
			expanded := make(map[string]any, len(members))
			for name, sub := range members {
				result, err := e.expand(sub, ancestors)
				if err != nil {
					return nil, err
				}
				expanded[name] = result
			}
			out[key] = expanded
		case key == "dependencies":
			members, _ := value.(map[string]any)
			expanded := make(map[string]any, len(members))
			for name, sub := range members {
				if list, isList := sub.([]any); isList {
					expanded[name] = list
					continue
				}
				result, err := e.expand(sub, ancestors)
				if err != nil {
					return nil, err
				}
				expanded[name] = result
			}
			out[key] = expanded
		case key == "prefixItems" || (key == "items" && isList(value)):
			list, _ := value.([]any)
			expanded := make([]any, 0, len(list))
			for _, item := range list {
				result, err := e.expand(item, ancestors)
				if err != nil {
					return nil, err
				}
				expanded = append(expanded, result)
			}
			out[key] = expanded
		case singleKeys[key]:
			result, err := e.expand(value, ancestors)
			if err != nil {
				return nil, err
			}
			out[key] = result
		case key != "const":
			out[key] = value
		}
	}
	if value, has := node["const"]; has {
		if _, both := node["enum"]; both {
			return nil, errors.New("无法完整表示同时使用 const 和 enum 的参数")
		}
		out["enum"] = []any{value}
	}
	return out, nil
}

func isList(value any) bool {
	_, ok := value.([]any)
	return ok
}

// maxPublicName and invalidName are DeepSeek's function-name contract.
const maxPublicName = 64

var invalidName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// PublicToolName is dsh-mcp-client publicToolName: mcp__<server>__<tool>, with
// characters outside [A-Za-z0-9_-] replaced and the name cut to 64 characters;
// a name changed that way ends with 12 hex characters of the identity's SHA-256,
// so two tools never share one.
func PublicToolName(server, raw string) string {
	joined := "mcp__" + server + "__" + raw
	// JS replaces each UTF-16 unit: a character outside the BMP becomes two.
	normalized := invalidName.ReplaceAllStringFunc(joined, func(match string) string {
		if r := []rune(match); len(r) == 1 && r[0] > 0xFFFF {
			return "__"
		}
		return "_"
	})
	if normalized == joined && len(normalized) <= maxPublicName {
		return normalized
	}
	sum := sha256.Sum256([]byte(server + "\x00" + raw))
	hash := hex.EncodeToString(sum[:])[:12]
	cut := normalized
	if len(cut) > maxPublicName-12-1 {
		cut = cut[:maxPublicName-12-1]
	}
	return cut + "_" + hash
}

// ServerNamePattern is the server names (connector ids) the client accepts.
var ServerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
