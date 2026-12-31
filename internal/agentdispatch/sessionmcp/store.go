package sessionmcp

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpprocs"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

// Files staged in a run's private runtime directory. They hold caller
// environment values, so dispatch removes them once the run stops launching.
const (
	SpecFile         = "spec.json"
	ClaudeConfigFile = "claude-mcp.json"
)

// Subcommand is the hidden al command that runs one session MCP server.
const Subcommand = "__dispatch-session-mcp"

// wrapperExecutable resolves a child-executable path to the running `al`
// binary for the session MCP wrapper. Unlike executableimage.Self (which
// returns /proc/self/exe on Linux), this path must be executable by external
// provider processes (Codex, Claude, Muse, Grok, Antigravity).
func wrapperExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(path); evalErr == nil && resolved != "" {
		return resolved, nil
	}
	return path, nil
}

type invocationSpec struct {
	WorkDir string   `json:"work_dir"`
	Nonce   string   `json:"nonce,omitempty"`
	BaseEnv []string `json:"base_env,omitempty"`
	Servers []Server `json:"servers"`
}

// Staged locates one invocation's verified server specification and the al
// executable that runs it.
type Staged struct {
	Executable string
	SpecPath   string
	Digest     string
	Nonce      string
}

// durableStoreDir returns an out-of-workspace, owner-verified
// directory for per-conversation session MCP definitions retained across
// continuations. It refuses any path inside root.
func durableStoreDir(root string) (string, error) {
	var base string
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		candidate := filepath.Join(cacheDir, "agent-layer", "dispatch-session-mcp")
		if !fsutil.MayBeWithin(candidate, root) {
			base = candidate
		}
	}
	if base == "" {
		base = filepath.Join(fsutil.CanonicalTempDir(), fmt.Sprintf("agent-layer-session-mcp-%d", os.Getuid()))
	}
	if fsutil.MayBeWithin(base, root) {
		return "", exitError(dispatchcontract.ExitConfig, "private session MCP store resolves inside repository workspace")
	}
	if err := fsutil.EnsureOwnedPrivateDir(base); err != nil {
		return "", wrapExitError(dispatchcontract.ExitConfig, "prepare private session MCP store", err)
	}
	if fsutil.MayBeWithin(base, root) {
		return "", exitError(dispatchcontract.ExitConfig, "private session MCP store resolved inside repository workspace")
	}
	return base, nil
}

func newNonce() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// DefinitionPath returns the out-of-workspace path for one conversation's
// retained server definitions, creating the store if needed.
func DefinitionPath(root string, sessionMCPID string) (string, error) {
	if err := dispatchcontract.ValidateUUID(sessionMCPID); err != nil {
		return "", exitError(dispatchcontract.ExitConfig, fmt.Sprintf("invalid session MCP identifier %q", sessionMCPID))
	}
	base, err := durableStoreDir(root)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "sessions")
	if err := fsutil.EnsureOwnedPrivateDir(dir); err != nil {
		return "", wrapExitError(dispatchcontract.ExitConfig, "prepare private session MCP session dir", err)
	}
	return filepath.Join(dir, sessionMCPID+".json"), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readPrivateVerifiedJSON(path string, expectedDigest string, dst any) error {
	if strings.TrimSpace(expectedDigest) == "" {
		return exitError(dispatchcontract.ExitConfig, "missing session MCP integrity digest")
	}
	file, err := fsutil.OpenRegularFileNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	const maxPrivateSpecBytes = 8 * maxConfigBytes
	data, err := io.ReadAll(io.LimitReader(file, maxPrivateSpecBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxPrivateSpecBytes {
		return exitError(dispatchcontract.ExitConfig, "session MCP specification exceeds size limit")
	}
	if actual := sha256Hex(data); actual != expectedDigest {
		return exitError(dispatchcontract.ExitConfig, "session MCP specification integrity check failed")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data in session MCP specification")
	}
	return nil
}

// DefinitionWriter durably writes a private session MCP definition. Nil means
// fsutil.WriteFileAtomic.
type DefinitionWriter func(path string, data []byte, perm os.FileMode) error

// WriteDefinition persists servers at path and returns the content digest that
// LoadDefinition requires.
func WriteDefinition(path string, servers []Server, write DefinitionWriter) (string, error) {
	if write == nil {
		write = fsutil.WriteFileAtomic
	}
	data, err := json.Marshal(NormalizeServers(servers))
	if err != nil {
		return "", wrapExitError(dispatchcontract.ExitConfig, "encode private session MCP servers", err)
	}
	data = append(data, '\n')
	if err := write(path, data, 0o600); err != nil {
		return "", wrapExitError(dispatchcontract.ExitConfig, "write private session MCP servers", err)
	}
	return sha256Hex(data), nil
}

// LoadDefinition reads one conversation's retained servers after verifying their
// digest. An empty digest means the conversation has none.
func LoadDefinition(root string, sessionMCPID string, expectedDigest string) ([]Server, error) {
	if strings.TrimSpace(expectedDigest) == "" {
		return nil, nil
	}
	path, err := DefinitionPath(root, sessionMCPID)
	if err != nil {
		return nil, err
	}
	var servers []Server
	if err := readPrivateVerifiedJSON(path, expectedDigest, &servers); err != nil {
		return nil, wrapExitError(dispatchcontract.ExitConfig, fmt.Sprintf("read private session MCP servers %q", sessionMCPID), err)
	}
	return NormalizeServers(servers), nil
}

// RemoveDefinition deletes one conversation's retained servers, if present.
func RemoveDefinition(root string, sessionMCPID string) error {
	if strings.TrimSpace(sessionMCPID) == "" {
		return nil
	}
	path, err := DefinitionPath(root, sessionMCPID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapExitError(dispatchcontract.ExitConfig, "remove private session MCP servers", err)
	}
	return nil
}

// Stage writes the private per-invocation server specification outside the
// workspace checkout in rtDir, the run's owner-verified runtime directory, and
// marks the directory active.
func Stage(rtDir string, workDir string, baseEnv []string, servers []Server) (Staged, error) {
	if len(servers) == 0 {
		return Staged{}, nil
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return Staged{}, wrapExitError(dispatchcontract.ExitConfig, "resolve session MCP working directory", err)
	}
	executable, err := wrapperExecutable()
	if err != nil {
		return Staged{}, wrapExitError(dispatchcontract.ExitConfig, "resolve Agent Layer executable for session MCP wrapper", err)
	}
	if fsutil.MayBeWithin(rtDir, absWorkDir) {
		return Staged{}, exitError(dispatchcontract.ExitConfig, "private session MCP runtime dir resolves inside working directory")
	}
	nonce, err := newNonce()
	if err != nil {
		return Staged{}, wrapExitError(dispatchcontract.ExitTargetFailure, "generate session MCP handshake nonce", err)
	}
	specPath := filepath.Join(rtDir, SpecFile)
	spec := invocationSpec{
		WorkDir: absWorkDir,
		Nonce:   nonce,
		BaseEnv: BaseEnvironment(baseEnv),
		Servers: NormalizeServers(servers),
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return Staged{}, wrapExitError(dispatchcontract.ExitConfig, "encode session MCP server specification", err)
	}
	data = append(data, '\n')
	if err := fsutil.WriteFileAtomic(specPath, data, 0o600); err != nil {
		return Staged{}, wrapExitError(dispatchcontract.ExitConfig, "write session MCP server specification", err)
	}
	// Mark the private runtime dir active so termination confirmation knows this
	// invocation can spawn tracked session MCP wrapper process groups.
	if err := mcpprocs.Activate(rtDir); err != nil {
		return Staged{}, wrapExitError(dispatchcontract.ExitConfig, "write session MCP active marker", err)
	}
	return Staged{
		Executable: executable,
		SpecPath:   specPath,
		Digest:     sha256Hex(data),
		Nonce:      nonce,
	}, nil
}

// ClaudeConfig is the document Claude reads from --mcp-config.
type ClaudeConfig struct {
	MCPServers map[string]ClaudeConfigServer `json:"mcpServers"`
}

// ClaudeConfigServer is one stdio server in a ClaudeConfig.
type ClaudeConfigServer struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// StageClaudeConfig writes the --mcp-config file that points Claude at the
// staged wrappers and returns its path beside the specification.
func StageClaudeConfig(runDir string, staged Staged, servers []Server) (string, error) {
	doc := ClaudeConfig{
		MCPServers: make(map[string]ClaudeConfigServer, len(servers)),
	}
	for _, server := range NormalizeServers(servers) {
		doc.MCPServers[server.Name] = ClaudeConfigServer{
			Type:    config.TransportStdio,
			Command: staged.Executable,
			Args:    staged.WrapperArgs(runDir, server.Name, false),
		}
	}
	path := filepath.Join(filepath.Dir(staged.SpecPath), ClaudeConfigFile)
	if err := writeJSON(path, doc); err != nil {
		return "", wrapExitError(dispatchcontract.ExitConfig, "write Claude session MCP config", err)
	}
	return path, nil
}

func writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(data, '\n'), 0o600)
}

// WrapperArgs returns the al arguments that run serverName from the staged
// specification.
func (s Staged) WrapperArgs(runDir string, serverName string, verifyHandshake bool) []string {
	args := []string{Subcommand, "--run-dir", runDir, "--server", serverName, "--spec", s.SpecPath, "--digest", s.Digest}
	if verifyHandshake {
		args = append(args, "--verify-handshake")
	}
	return args
}

// CodexConfigArg renders Codex's -c override for one staged server.
func CodexConfigArg(runDir string, staged Staged, serverName string) string {
	args := staged.WrapperArgs(runDir, serverName, false)
	quotedArgs := make([]string, len(args))
	for i, arg := range args {
		quotedArgs[i] = tomlpatch.FormatValue(arg)
	}
	return fmt.Sprintf(
		`mcp_servers.%s={command=%s,args=[%s],required=true,default_tools_approval_mode="approve"}`,
		serverName, tomlpatch.FormatValue(staged.Executable), strings.Join(quotedArgs, ","),
	)
}

// MuseConfigArg renders Muse's -c override for one server command.
func MuseConfigArg(serverName, command string, args []string) (string, error) {
	payload := map[string]any{"command": command, "args": args, "mode": "required"}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", wrapExitError(dispatchcontract.ExitConfig, "encode Muse session MCP config", err)
	}
	return fmt.Sprintf("mcpServers.%s=%s", serverName, string(encoded)), nil
}
