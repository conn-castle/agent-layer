// Package isolatedbridge is the container side of isolated dispatch: the hidden
// `al` command that stages the provider home, forwards sockets and supervises
// the provider over yamux. The host runner owns launch policy and Docker, and
// uses this package only for the wire contract in wire.go and the Child relay.
package isolatedbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"time"

	"github.com/hashicorp/yamux"
)

// Command is the hidden `al` subcommand invoked inside isolated Docker
// containers as the yamux bridge entrypoint and MCP socket relay.
const Command = "__dispatch-isolated-bridge"

// Arguments selecting the command's other modes.
const (
	MCPSocketFlag    = "--mcp-socket"
	MuseMCPAllowFlag = "--muse-mcp-allow"
)

// Container paths provided by the image and the host's mounts.
const (
	BinaryPath   = "/opt/al/bin/al"
	HomeDir      = "/home/agent"
	WorkspaceDir = "/workspace"
	SessionDir   = "/run/al-session"
	MCPDir       = "/run/al-isolated/mcp"
	ConfigDir    = "/run/al-isolated/config"
	// HomeSeedSubdir of the read-only config mount is copied into the
	// ephemeral home, where Docker cannot bind-mount files with writable parents.
	HomeSeedSubdir = "home"
)

// Protocol values and limits that both ends apply.
const (
	StreamKindProxy = "proxy"
	StreamKindMCP   = "mcp"
	// OutputDrained follows the Ack on the control stream once all provider
	// output has been delivered.
	OutputDrained    = "output-drained"
	HandshakeTimeout = 30 * time.Second
	DrainGrace       = 2 * time.Second
)

// Handshake is the host's only message on the control stream, which it then
// half-closes.
type Handshake struct {
	CredentialRelPath string   `json:"credential_rel_path,omitempty"`
	CredentialBytes   []byte   `json:"credential_bytes,omitempty"`
	SessionSubdir     string   `json:"session_subdir,omitempty"`
	ProviderPath      string   `json:"provider_path"`
	ProviderArgs      []string `json:"provider_args,omitempty"`
	ExtraEnv          []string `json:"extra_env,omitempty"`
	AllowedMCPServers []string `json:"allowed_mcp_servers,omitempty"`
}

// Ack is the bridge's newline-terminated reply to the Handshake.
type Ack struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// StreamHeader is the newline-terminated first line of each stream the bridge
// opens to the host.
type StreamHeader struct {
	Kind   string `json:"kind"`
	Server string `json:"server,omitempty"`
}

// Stdio joins the two pipe ends that carry the mux.
type Stdio struct {
	io.ReadCloser
	io.WriteCloser
}

// Close closes both ends.
func (c *Stdio) Close() error {
	return errors.Join(c.ReadCloser.Close(), c.WriteCloser.Close())
}

// NewMuxConfig returns the yamux settings both ends use.
func NewMuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	// The single provider stream stays half-closed for the entire provider run
	// after prompt delivery; disabling yamux's half-close timeout avoids an RST.
	cfg.StreamCloseTimeout = 0
	cfg.LogOutput = io.Discard
	return cfg
}

// MCPSocketPath is where the bridge listens for one session MCP server.
func MCPSocketPath(mcpDir, serverName string) string {
	sum := sha256.Sum256([]byte(serverName))
	return filepath.Join(mcpDir, hex.EncodeToString(sum[:])[:32]+".sock")
}
