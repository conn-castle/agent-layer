// Package sessionruntime holds the session MCP runtime root shared by Agent
// Dispatch and the test binaries of its subpackages.
package sessionruntime

import "github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"

// Root is the runtime root for every dispatch in this process. Production code
// never reassigns it. Each TestMain replaces it before running tests or
// re-executed workers.
var Root = sessionmcp.DefaultRuntimeRoot()
