//go:build linux

package musepolicy

import (
	"encoding/json"
	"io"
)

// AllowMCPServers answers one Muse permission request, allowing only tools in
// the native namespaces of the given MCP server IDs.
func AllowMCPServers(ids []string, input io.Reader, output io.Writer) error {
	prefixes, err := MCPPrefixesForIDs(ids)
	if err != nil {
		return err
	}
	event, err := decodePermissionRequest(input)
	if err != nil {
		return err
	}
	response := map[string]any{}
	if event.Event == permissionRequest && matchesAllowedMCPTool(event.Tool, prefixes) {
		response = allowDecision()
	}
	return json.NewEncoder(output).Encode(response)
}
