//go:build linux

package musepolicy

import (
	"encoding/json"
	"fmt"
	"io"
)

// AllowMCPServers answers one Muse permission request, allowing only tools in
// the native namespaces of the given MCP server IDs.
func AllowMCPServers(ids []string, input io.Reader, output io.Writer) error {
	prefixes, err := MCPPrefixesForIDs(ids)
	if err != nil {
		return err
	}
	var event struct {
		Event string `json:"hook_event_name"`
		Tool  string `json:"tool_name"`
	}
	if err := json.NewDecoder(input).Decode(&event); err != nil {
		return fmt.Errorf("decode Muse permission request: %w", err)
	}
	response := map[string]any{}
	if event.Event == permissionRequest && matchesAllowedMCPTool(event.Tool, prefixes) {
		response = allowDecision()
	}
	return json.NewEncoder(output).Encode(response)
}
