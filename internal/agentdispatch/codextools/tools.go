// Package codextools exposes host session MCP servers to an isolated Codex
// thread as app-server dynamic tools.
package codextools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxNameLen  = 128
	initTimeout = 30 * time.Second
	typeKey     = "type"
	textKey     = "text"
)

// Result is the app-server response to one dynamic tool call.
type Result struct {
	Success      bool                `json:"success"`
	ContentItems []map[string]string `json:"contentItems"`
}

// hostTool routes one dynamic tool to its host session MCP server.
type hostTool struct {
	session *mcp.ClientSession
	name    string
}

// Set holds the connected host servers and their dynamic tools. The zero value
// is ready to connect.
type Set struct {
	sessions []*mcp.ClientSession
	tools    map[string]hostTool
}

// Close ends every opened session, including after a partial Connect failure.
func (s *Set) Close() {
	for _, session := range s.sessions {
		_ = session.Close()
	}
}

// Connect starts each server's wrapper with command and returns the dynamic
// tool specifications for thread/start. The caller must Close the set even
// when Connect fails.
func (s *Set) Connect(command func(server string) *exec.Cmd, servers []string) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), initTimeout)
	defer cancel()
	s.tools = make(map[string]hostTool)
	specs := []map[string]any{}
	for _, serverName := range servers {
		session, err := mcp.NewClient(&mcp.Implementation{Name: "agent-layer", Version: "1.0"}, nil).
			Connect(ctx, &mcp.CommandTransport{Command: command(serverName), TerminateDuration: time.Second}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			return nil, fmt.Errorf("connect Codex host MCP server %q: %w", serverName, err)
		}
		s.sessions = append(s.sessions, session)
		seenInServer := make(map[string]bool)
		for tool, err := range session.Tools(ctx, nil) {
			if err != nil {
				return nil, fmt.Errorf("list tools from Codex host MCP server %q: %w", serverName, err)
			}
			if tool.Name == "" || seenInServer[tool.Name] {
				return nil, fmt.Errorf("MCP server %q returned an empty or duplicate tool name %q", serverName, tool.Name)
			}
			seenInServer[tool.Name] = true
			name := dynamicName(serverName, tool.Name, s.tools)
			if _, duplicate := s.tools[name]; duplicate {
				return nil, fmt.Errorf("MCP server %q tool %q collided with dynamic tool alias %q", serverName, tool.Name, name)
			}
			schema := tool.InputSchema
			if schema == nil {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			s.tools[name] = hostTool{session: session, name: tool.Name}
			specs = append(specs, map[string]any{
				typeKey: "function", "name": name, "description": tool.Description, "inputSchema": schema,
			})
		}
	}
	return specs, nil
}

var invalidNameChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// Hash names that need escaping, truncation or disambiguation. Codex
// reserves the mcp__ prefix even for tools served outside its MCP client.
func dynamicName(serverName, toolName string, used map[string]hostTool) string {
	base := serverName + "__" + toolName
	_, taken := used[base]
	if strings.HasPrefix(strings.ToLower(base), "mcp__") {
		base = "session_" + base
	} else if !taken && len(base) <= maxNameLen && !invalidNameChar.MatchString(base) {
		return base
	}
	base = invalidNameChar.ReplaceAllString(base, "_")
	sum := sha256.Sum256([]byte(serverName + "\x00" + toolName))
	suffix := fmt.Sprintf("_%x", sum[:8])
	return base[:min(len(base), maxNameLen-len(suffix))] + suffix
}

// Call runs the named dynamic tool. Every failure, including an unknown name,
// is an unsuccessful Result for the model.
func (s *Set) Call(ctx context.Context, name string, arguments json.RawMessage) Result {
	tool, ok := s.tools[name]
	if !ok {
		return errorResult(fmt.Sprintf("tool %q is not exposed in this isolated session", name))
	}
	if len(arguments) == 0 || string(arguments) == "null" {
		arguments = json.RawMessage("{}")
	}
	res, err := tool.session.CallTool(ctx, &mcp.CallToolParams{Name: tool.name, Arguments: arguments})
	if err != nil {
		return errorResult(err.Error())
	}
	items := make([]map[string]string, 0, len(res.Content))
	for _, entry := range res.Content {
		switch item := entry.(type) {
		case *mcp.TextContent:
			items = append(items, textItem(item.Text))
		case *mcp.ImageContent:
			mime := cmp.Or(strings.TrimSpace(item.MIMEType), "application/octet-stream")
			url := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(item.Data)
			items = append(items, map[string]string{typeKey: "inputImage", "imageUrl": url})
		default:
			raw, err := json.Marshal(entry)
			if err != nil {
				return errorResult(err.Error())
			}
			items = append(items, textItem(string(raw)))
		}
	}
	if res.StructuredContent != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			return errorResult(err.Error())
		}
		// Servers usually repeat the structured result as text. Forward it
		// separately only when they did not.
		if !slices.ContainsFunc(items, func(item map[string]string) bool { return sameJSON(item[textKey], raw) }) {
			items = append(items, textItem(string(raw)))
		}
	}
	if len(items) == 0 && res.IsError {
		return errorResult("tool returned an error")
	}
	return Result{Success: !res.IsError, ContentItems: items}
}

func sameJSON(text string, raw []byte) bool {
	var a, b any
	return json.Unmarshal([]byte(text), &a) == nil && json.Unmarshal(raw, &b) == nil && reflect.DeepEqual(a, b)
}

func textItem(text string) map[string]string {
	return map[string]string{typeKey: "inputText", textKey: text}
}

func errorResult(message string) Result {
	return Result{ContentItems: []map[string]string{textItem(message)}}
}
