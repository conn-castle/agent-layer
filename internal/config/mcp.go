package config

import (
	"runtime"
	"slices"
)

// supportedMCPServerOSes lists the GOOS values shipped in Agent Layer releases.
var supportedMCPServerOSes = []string{"darwin", "linux"}

// AppliesToClient reports whether the server is enabled for the given client.
func (s MCPServer) AppliesToClient(client string) bool {
	return len(s.Clients) == 0 || slices.Contains(s.Clients, client)
}

// AppliesToOS reports whether the server selects the given operating system.
func (s MCPServer) AppliesToOS(goos string) bool {
	return len(s.OS) == 0 || slices.Contains(s.OS, goos)
}

// EnabledOnHost reports whether the server is enabled and selects this host OS.
func (s MCPServer) EnabledOnHost() bool {
	return IsAgentEnabled(s.Enabled) && s.AppliesToOS(runtime.GOOS)
}
