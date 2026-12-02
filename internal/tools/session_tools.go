package tools

// The small dsh built-ins: todo_write, present, working_directory,
// plugin_manager and the MCP resource tools.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/session"
)

// Todo is one todo_write item.
type Todo struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

func (s *Set) todoWrite(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Todos []Todo `json:"todos"`
	}
	if err := decode(mustSchema("todo_write"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	counts := map[string]int{}
	for _, todo := range args.Todos {
		counts[todo.Status]++
	}
	if counts["in_progress"] > 1 {
		return agent.ToolResult{}, argsError([]string{"at most one todo may be in_progress"})
	}
	text := fmt.Sprintf("Updated todo list: %d pending, %d in progress, %d completed.", counts["pending"], counts["in_progress"], counts["completed"])
	todos := args.Todos
	if todos == nil {
		todos = []Todo{}
	}
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]any{"todos": todos,
		"counts": map[string]int{"pending": counts["pending"], "inProgress": counts["in_progress"], "completed": counts["completed"]}})}, nil
}

func (s *Set) present(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Files []struct {
			Path        string `json:"path"`
			Description string `json:"description,omitempty"`
		} `json:"files"`
	}
	if err := decode(mustSchema("present"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	if len(args.Files) == 0 || len(args.Files) > 4 {
		return agent.ToolResult{}, argsError([]string{"present takes 1 to 4 files"})
	}
	info, err := s.session(ctx, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	lines := make([]string, len(args.Files))
	for i, file := range args.Files {
		path := file.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(s.cwdOf(call.SessionID, info), path)
		}
		stat, err := os.Stat(path)
		if err != nil {
			return agent.ToolResult{}, fsError(err, path)
		}
		if !stat.Mode().IsRegular() {
			return agent.ToolResult{}, toolError("FsError", "ENOTFILE", path+" is not a regular file")
		}
		args.Files[i].Path = path
		lines[i] = "Presented " + path
	}
	if s.cfg.Present != nil {
		if _, err := s.cfg.Present.Run(ctx, call); err != nil {
			return agent.ToolResult{}, err
		}
	}
	return agent.ToolResult{
		Content: textBlocks(strings.Join(lines, "\n")),
		Meta:    mustJSON(map[string]any{"files": args.Files}),
		Events: []session.Draft{{
			Type: session.TypeFilesPresented,
			Data: map[string]any{"turn": call.Turn, "files": args.Files},
		}},
	}, nil
}

func (s *Set) workingDirectory(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Cd string `json:"cd"`
	}
	if err := decode(mustSchema("working_directory"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	info, err := s.session(ctx, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	cwd := s.cwdOf(call.SessionID, info)
	if args.Cd != "" {
		target := args.Cd
		if !filepath.IsAbs(target) {
			target = filepath.Join(cwd, target)
		}
		target = filepath.Clean(target)
		stat, err := os.Stat(target)
		if err != nil {
			return agent.ToolResult{}, fsError(err, target)
		}
		if !stat.IsDir() {
			return agent.ToolResult{}, toolError("FsError", "ENOTDIR", target+" is not a directory")
		}
		s.mu.Lock()
		s.cwd[call.SessionID] = target
		s.mu.Unlock()
		cwd = target
	}
	return agent.ToolResult{Content: textBlocks(cwd), Meta: mustJSON(map[string]string{"cwd": cwd})}, nil
}

// pluginManager is plugin_manager: every action needs danger-full-access for
// the call, then the host's plugin service.
func (s *Set) pluginManager(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	if err := decode(mustSchema("plugin_manager"), call, nil); err != nil {
		return agent.ToolResult{}, err
	}
	if s.cfg.Plugins == nil {
		return agent.ToolResult{}, toolError("ToolContextUnavailableError", CodeUnavailable, "plugin management is not available in this host")
	}
	mode, _, err := s.presets.Effective(ctx, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	approve := func(ctx context.Context, reason string) (Outcome, error) { return s.ask(ctx, call, reason) }
	justification := "plugin_manager " + string(call.Arguments) + ". Profile changes persist across sessions; installed Host code runs outside the workspace sandbox."
	if _, err := Escalate(ctx, DangerFullAccess, mode, justification, "plugin management operation", approve); err != nil {
		return agent.ToolResult{}, err
	}
	return s.cfg.Plugins.Run(ctx, call)
}

// resourceTool is list_mcp_resources, list_mcp_resource_templates and
// read_mcp_resource over a session's connector servers.
func (s *Set) resourceTool(connector Connector) body {
	return func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
		var args struct {
			Server string `json:"server"`
			Cursor string `json:"cursor"`
			URI    string `json:"uri"`
		}
		if err := decode(mustSchema(call.Name), call, &args); err != nil {
			return agent.ToolResult{}, err
		}
		if !containsString(connector.ResourceServers, args.Server) || connector.Resources == nil {
			return agent.ToolResult{}, toolError("McpResourceError", "MCP_SERVER_NOT_FOUND",
				fmt.Sprintf("no MCP resource server %q; servers: %s", args.Server, strings.Join(connector.ResourceServers, ", ")))
		}
		method, params := "resources/list", map[string]string{}
		switch call.Name {
		case "list_mcp_resource_templates":
			method = "resources/templates/list"
		case "read_mcp_resource":
			method = "resources/read"
			params["uri"] = args.URI
		}
		if args.Cursor != "" {
			params["cursor"] = args.Cursor
		}
		result, err := connector.Resources(ctx, args.Server, method, params)
		if err != nil {
			return agent.ToolResult{}, err
		}
		// dsh-mcp-resources renderResourceResult: the server named, binary blobs described.
		out := agent.ToolResult{Content: textBlocks(connectors.ResourceText(args.Server, result))}
		if json.Valid(result) {
			out.Meta = result
		}
		return out, nil
	}
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
