// Package sessionruntime shares the session MCP runtime root across dispatch packages.
package sessionruntime

import "github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"

// Root is overridden by TestMain before running tests or re-executed workers.
var Root = sessionmcp.DefaultRuntimeRoot()
