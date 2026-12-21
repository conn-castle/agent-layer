package agentdispatch

// IsolatedBridgeCommand is the hidden `al` entrypoint that runs inside the
// Bubblewrap sandbox, where it relays the sandbox's loopback proxy address to
// the host's CONNECT proxy socket and runs the target CLI.
const IsolatedBridgeCommand = "__isolated-dispatch-bridge"
