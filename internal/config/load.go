package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/envfile"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// ErrConfigValidation is a sentinel that wraps config validation failures
// (as opposed to TOML syntax, filesystem, or other loading errors).
// Callers can use errors.Is(err, ErrConfigValidation) to distinguish
// validation problems from other LoadProjectConfig failure modes.
var ErrConfigValidation = errors.New("config validation failed")

// ErrConfigNeedsUpgrade is a sentinel wrapped alongside ErrConfigValidation
// when config contains a retired key requiring Agent Layer v1.0.0. Repair tools
// use errors.Is to direct users to that release before attempting edits.
var ErrConfigNeedsUpgrade = errors.New("config requires migration")

// LoadProjectConfig reads and validates the full Agent Layer config from disk.
func LoadProjectConfig(root string) (*ProjectConfig, error) {
	return LoadProjectConfigForWorkspace(root, root)
}

// LoadProjectConfigForWorkspace reads and validates the Agent Layer config from
// configRoot while anchoring workspace-scoped built-ins (AL_REPO_ROOT) to
// workspaceRoot.
func LoadProjectConfigForWorkspace(configRoot, workspaceRoot string) (*ProjectConfig, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	return LoadProjectConfigForWorkspaceFS(os.DirFS(configRoot), configRoot, workspaceRoot)
}

// LoadTemplateConfig returns the embedded default config template as a validated Config.
func LoadTemplateConfig() (*Config, error) {
	data, err := templates.Read("config.toml")
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigFailedReadTemplateFmt, err)
	}
	return ParseConfig(data, "template config.toml")
}

// LoadEnv reads .agent-layer/.env into a key-value map. A missing file is
// equivalent to an empty environment; malformed or unreadable files fail.
func LoadEnv(path string) (map[string]string, error) {
	data, err := fsutil.ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf(messages.ConfigFailedReadEnvFileFmt, path, err)
	}

	env, err := ParseEnv(data)
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigInvalidEnvFileFmt, path, err)
	}
	return env, nil
}

// ParseEnv parses .env content and filters keys to the AL_ namespace.
func ParseEnv(data []byte) (map[string]string, error) {
	env, err := envfile.Parse(string(data))
	if err != nil {
		return nil, err
	}
	return filterAgentLayerEnv(env), nil
}

// filterAgentLayerEnv restricts .env values to the AL_ namespace.
func filterAgentLayerEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return map[string]string{}
	}
	filtered := make(map[string]string, len(env))
	for key, value := range env {
		if envref.IsAgentLayerName(key) {
			filtered[key] = value
		}
	}
	return filtered
}

// DecodeConfigStrict decodes config TOML data with unknown fields rejected and
// without running semantic validation.
func DecodeConfigStrict(data []byte) (*Config, error) {
	var cfg Config
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ParseConfig parses and validates config TOML data from a source identifier.
// data is the TOML content; source is used in error messages.
func ParseConfig(data []byte, source string) (*Config, error) {
	raw := decodeRawConfig(data)
	if hasRetiredAliases(raw) {
		// Syntax and type errors take precedence, but a retired alias supersedes
		// unknown keys. Avoid building diagnostics for keys we won't report.
		if _, err := ParseConfigLenient(data, source); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w: "+messages.TransitionConfigFmt, ErrConfigValidation, ErrConfigNeedsUpgrade, source)
	}
	cfg, err := DecodeConfigStrict(data)
	if _, unknown := errors.AsType[*toml.StrictMissingError](err); err != nil && !unknown {
		return nil, fmt.Errorf(messages.ConfigInvalidConfigFmt, source, err)
	}
	if err != nil {
		if hasLegacyGemini(raw) {
			// Wrap ErrConfigNeedsUpgrade so repair tools redirect to `al upgrade`.
			// The message already embeds the `al upgrade` guidance, so the generic
			// ConfigValidationGuidance suffix (which suggests `al wizard` can fix
			// it) is omitted here — the wizard cannot rewrite this legacy key.
			return nil, fmt.Errorf("%w: %w: "+messages.ConfigLegacyGeminiUnsupportedFmt, ErrConfigValidation, ErrConfigNeedsUpgrade, source)
		}
		if hasLegacyDispatch(raw) {
			return nil, fmt.Errorf("%w: %w: "+messages.ConfigLegacyDispatchUnsupportedFmt, ErrConfigValidation, ErrConfigNeedsUpgrade, source)
		}
		return nil, fmt.Errorf("%w: "+messages.ConfigUnrecognizedKeysFmt+" "+messages.ConfigValidationGuidance, ErrConfigValidation, source, err)
	}
	if err := cfg.Validate(source); err != nil {
		if errors.Is(err, ErrConfigNeedsUpgrade) {
			return nil, fmt.Errorf("%w: %w", ErrConfigValidation, err)
		}
		return nil, fmt.Errorf("%w: %w "+messages.ConfigValidationGuidance, ErrConfigValidation, err)
	}
	return cfg, nil
}

const (
	legacyGemini       = "gemini"
	legacyClaudeVSCode = "claude-vscode"
)

var legacyDispatchAgents = []string{agentAntigravity, agentClaude, agentCodex}

// IsRetiredConfigKeyPath recognizes migration keys and their descendants.
// Doctor quotes the hyphenated alias in its displayed paths.
func IsRetiredConfigKeyPath(path string) bool {
	matches := func(key string) bool {
		return path == key || strings.HasPrefix(path, key+".") || strings.HasPrefix(path, key+"[")
	}
	if matches("agents."+legacyGemini) || matches("agents."+legacyClaudeVSCode) || matches(`agents["`+legacyClaudeVSCode+`"]`) {
		return true
	}
	for _, agent := range legacyDispatchAgents {
		if matches("agents." + agent + ".dispatch") {
			return true
		}
	}
	return false
}

// decodeRawConfig returns nil for undecodable input so legacy probes report
// no match; the typed decoder reports syntax and type errors.
func decodeRawConfig(data []byte) map[string]any {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil
	}
	return raw
}

// HasLegacyGeminiConfig reports whether `data` contains a legacy `[agents.gemini]`
// table or any subkey under it. Parses the raw TOML map so whitespace, tabs,
// comments, and TOML inline-table forms are all handled correctly — the previous
// space-strip substring scan missed tab-indented and comment-style configs.
func HasLegacyGeminiConfig(data []byte) bool {
	return hasLegacyGemini(decodeRawConfig(data))
}

func hasLegacyGemini(raw map[string]any) bool {
	agents, ok := raw["agents"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = agents[legacyGemini]
	return ok
}

// HasLegacyDispatchConfig reports whether data contains retired per-agent
// dispatch default tables that must be removed by al upgrade.
func HasLegacyDispatchConfig(data []byte) bool {
	return hasLegacyDispatch(decodeRawConfig(data))
}

func hasLegacyDispatch(raw map[string]any) bool {
	agents, ok := raw["agents"].(map[string]any)
	if !ok {
		return false
	}
	for _, agent := range legacyDispatchAgents {
		config, ok := agents[agent].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := config["dispatch"]; ok {
			return true
		}
	}
	return false
}

// ParseConfigLenient parses config TOML data without validation.
// Returns an error only on TOML syntax errors. Missing or invalid fields
// are not checked, making this suitable for repair tools (wizard, doctor)
// that need to read partially valid configs.
func ParseConfigLenient(data []byte, source string) (*Config, error) {
	var cfg Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf(messages.ConfigInvalidConfigFmt, source, err)
	}
	return &cfg, nil
}

// LoadConfigLenient reads .agent-layer/config.toml without validation.
// Returns an error only on filesystem or TOML syntax errors.
func LoadConfigLenient(path string) (*Config, error) {
	data, err := fsutil.ReadRegularFile(path)
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigMissingFileFmt, path, err)
	}
	return ParseConfigLenient(data, path)
}

// hasRetiredAliases recognizes aliases no longer converted by this CLI.
func hasRetiredAliases(raw map[string]any) bool {
	agents, _ := raw["agents"].(map[string]any)
	if _, ok := agents[legacyClaudeVSCode]; ok {
		return true
	}
	mcp, _ := raw["mcp"].(map[string]any)
	servers, _ := mcp["servers"].([]any)
	for _, server := range servers {
		table, _ := server.(map[string]any)
		clients, _ := table["clients"].([]any)
		for _, client := range clients {
			if client == legacyGemini {
				return true
			}
		}
	}
	return false
}
