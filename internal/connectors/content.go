package connectors

import (
	"encoding/json"
	"fmt"
	"strings"
)

// contentBlock is the part of an MCP content block the projection reads.
type contentBlock struct {
	Type     string  `json:"type"`
	Text     *string `json:"text"`
	MimeType string  `json:"mimeType"`
	Name     *string `json:"name"`
	URI      *string `json:"uri"`
}

// ResultText is dsh-mcp-client extractText: a result's content as the model reads
// it. Text blocks join with newlines; a resource link names itself; images,
// audio and embedded resources become placeholders (their raw data stays with
// programmatic callers); no visible content says so.
func ResultText(content []json.RawMessage, tool string) string {
	var lines []string
	for _, raw := range content {
		var block contentBlock
		if err := json.Unmarshal(raw, &block); err != nil || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
			lines = append(lines, "[unsupported MCP content block: expected an object]")
			continue
		}
		switch block.Type {
		case "text":
			if block.Text != nil {
				lines = append(lines, *block.Text)
			}
		case "image":
			media := block.MimeType
			if media == "" {
				media = "unknown media type"
			}
			lines = append(lines, "[image unavailable: "+media+"; this result was not admitted to durable model context; raw image data remains available to programmatic callers]")
		case "resource_link":
			if block.Name == nil || block.URI == nil {
				lines = append(lines, "[resource link unavailable: the MCP block is missing its name or URI]")
			} else {
				lines = append(lines, fmt.Sprintf("Resource link: %s (%s)", *block.Name, *block.URI))
			}
		case "audio":
			media := block.MimeType
			if media == "" {
				media = "unknown media type"
			}
			lines = append(lines, "[audio result unsupported: "+media+"; raw audio data remains available to programmatic callers]")
		case "resource":
			lines = append(lines, "[embedded resource unsupported; raw resource data remains available to programmatic callers]")
		default:
			lines = append(lines, "[unsupported MCP content type: "+block.Type+"]")
		}
	}
	if len(lines) == 0 {
		return "(" + tool + " returned no model-visible content)"
	}
	return strings.Join(lines, "\n")
}

// ResourceText is dsh-mcp-resources renderResourceResult: the server named, then
// the result as JSON with each binary blob described instead of included.
func ResourceText(server string, result json.RawMessage) string {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(result)))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return "MCP server: " + server + "\n" + string(result)
	}
	rendered, err := json.Marshal(describeBlobs(value))
	if err != nil {
		return "MCP server: " + server + "\n" + string(result)
	}
	return "MCP server: " + server + "\n" + string(rendered)
}

func describeBlobs(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if blob, ok := item.(string); ok && key == "blob" {
				out[key] = fmt.Sprintf("[binary resource: %d base64 characters; available to programmatic callers]", len(blob))
				continue
			}
			out[key] = describeBlobs(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = describeBlobs(item)
		}
		return out
	}
	return value
}
