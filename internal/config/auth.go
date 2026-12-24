package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/envref"
)

// Auth method values accepted by per-agent [agents.<name>].auth_method.
const (
	AuthMethodSubscription = "subscription"
	AuthMethodAPIKey       = "api_key"
)

// Agent Layer environment variables supplying per-agent API keys when
// auth_method = "api_key".
const (
	EnvClaudeAPIKey      = "AL_CLAUDE_API_KEY"      // #nosec G101 -- environment variable name, not a credential.
	EnvCodexAPIKey       = "AL_CODEX_API_KEY"       // #nosec G101 -- environment variable name, not a credential.
	EnvAntigravityAPIKey = "AL_ANTIGRAVITY_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	EnvGrokAPIKey        = "AL_GROK_API_KEY"        // #nosec G101 -- environment variable name, not a credential.
	EnvMuseAPIKey        = "AL_MUSE_API_KEY"        // #nosec G101 -- environment variable name, not a credential.
)

var agentAPIKeyEnvVars = []string{
	EnvAntigravityAPIKey,
	EnvClaudeAPIKey,
	EnvCodexAPIKey,
	EnvGrokAPIKey,
	EnvMuseAPIKey,
}

var providerAPIKeyEnvVars = []string{
	"ANTHROPIC_API_KEY",
	"CODEX_API_KEY",
	"OPENAI_API_KEY",
	"GEMINI_API_KEY",
	"XAI_API_KEY",
	"GROK_CODE_XAI_API_KEY",
	"META_API_KEY",
}

// EffectiveAuthMethod normalizes an omitted auth_method to AuthMethodSubscription.
func EffectiveAuthMethod(raw string) string {
	if raw == AuthMethodAPIKey {
		return AuthMethodAPIKey
	}
	return AuthMethodSubscription
}

// AgentAuthMethod returns the effective auth_method for a supported agent.
func AgentAuthMethod(cfg Config, agent string) string {
	switch agent {
	case agentClaude:
		return EffectiveAuthMethod(cfg.Agents.Claude.AuthMethod)
	case agentCodex:
		return EffectiveAuthMethod(cfg.Agents.Codex.AuthMethod)
	case agentAntigravity:
		return EffectiveAuthMethod(cfg.Agents.Antigravity.AuthMethod)
	case agentGrok:
		return EffectiveAuthMethod(cfg.Agents.Grok.AuthMethod)
	case agentMuse:
		return EffectiveAuthMethod(cfg.Agents.Muse.AuthMethod)
	default:
		return AuthMethodSubscription
	}
}

// UsesAPIKeyAuth reports whether agent is configured with auth_method = "api_key".
func UsesAPIKeyAuth(cfg Config, agent string) bool {
	return AgentAuthMethod(cfg, agent) == AuthMethodAPIKey
}

// AgentAPIKeyEnvVar returns the documented AL_* environment variable for agent.
func AgentAPIKeyEnvVar(agent string) (string, bool) {
	switch agent {
	case agentClaude:
		return EnvClaudeAPIKey, true
	case agentCodex:
		return EnvCodexAPIKey, true
	case agentAntigravity:
		return EnvAntigravityAPIKey, true
	case agentGrok:
		return EnvGrokAPIKey, true
	case agentMuse:
		return EnvMuseAPIKey, true
	default:
		return "", false
	}
}

// AllAPIKeyEnvVars returns every AL_* and provider-native API key variable name.
func AllAPIKeyEnvVars() []string {
	out := make([]string, 0, len(agentAPIKeyEnvVars)+len(providerAPIKeyEnvVars))
	out = append(out, agentAPIKeyEnvVars...)
	out = append(out, providerAPIKeyEnvVars...)
	return out
}

// IsAgentAPIKeyEnvVar reports whether name is one of the documented AL_* agent
// API key environment variables.
func IsAgentAPIKeyEnvVar(name string) bool {
	return slices.Contains(agentAPIKeyEnvVars, name)
}

// ReferencedAPIKeyEnvVars returns the sorted unique AL_* agent API key
// environment variable names referenced via ${VAR} placeholders in values.
func ReferencedAPIKeyEnvVars(values ...string) []string {
	var found []string
	for _, value := range values {
		for _, name := range envref.Names(value) {
			if IsAgentAPIKeyEnvVar(name) && !slices.Contains(found, name) {
				found = append(found, name)
			}
		}
	}
	slices.Sort(found)
	return found
}

// WithoutAPIKeyEnvVars returns a copy of env with all AL_* and provider-native
// API key environment variables removed.
func WithoutAPIKeyEnvVars(env []string) []string {
	return WithoutAPIKeyEnvVarsExcept(env)
}

// WithoutAPIKeyEnvVarsExcept returns a copy of env with all AL_* and
// provider-native API key environment variables removed except those in keep.
func WithoutAPIKeyEnvVarsExcept(env []string, keep ...string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains(keep, key) {
			out = append(out, entry)
			continue
		}
		if slices.Contains(agentAPIKeyEnvVars, key) || slices.Contains(providerAPIKeyEnvVars, key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// CollectAPIKeySecrets returns all non-empty API key values present for the
// documented AL_* agent API key variables across env and projectEnv, plus any
// explicit extra secrets. Values are deduplicated and ordered longest-first so
// longer secrets are redacted before any shorter prefix.
func CollectAPIKeySecrets(env []string, projectEnv map[string]string, extra ...string) []string {
	seen := make(map[string]bool)
	var secrets []string
	add := func(raw string) {
		val := strings.TrimSpace(raw)
		if val == "" || seen[val] {
			return
		}
		seen[val] = true
		secrets = append(secrets, val)
	}
	for _, varName := range agentAPIKeyEnvVars {
		if val, present := lookupEnvValue(env, varName); present {
			add(val)
		}
		if val := projectEnv[varName]; val != "" {
			add(val)
		}
	}
	for _, val := range extra {
		add(val)
	}
	slices.SortFunc(secrets, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return secrets
}

// ContainsAnySecret reports whether text contains any non-empty secret value.
func ContainsAnySecret(text string, secrets []string) bool {
	if text == "" || len(secrets) == 0 {
		return false
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			return true
		}
	}
	return false
}

// RequiredAPIKeyEnvVars returns the sorted AL_* API key variable names required
// by enabled agents configured with auth_method = "api_key".
func RequiredAPIKeyEnvVars(cfg Config) []string {
	candidates := []struct {
		enabled    *bool
		authMethod string
		envVar     string
	}{
		{cfg.Agents.Antigravity.Enabled, cfg.Agents.Antigravity.AuthMethod, EnvAntigravityAPIKey},
		{cfg.Agents.Claude.Enabled, cfg.Agents.Claude.AuthMethod, EnvClaudeAPIKey},
		{cfg.Agents.Codex.Enabled, cfg.Agents.Codex.AuthMethod, EnvCodexAPIKey},
		{cfg.Agents.Grok.Enabled, cfg.Agents.Grok.AuthMethod, EnvGrokAPIKey},
		{cfg.Agents.Muse.Enabled, cfg.Agents.Muse.AuthMethod, EnvMuseAPIKey},
	}
	var required []string
	for _, c := range candidates {
		if IsAgentEnabled(c.enabled) && EffectiveAuthMethod(c.authMethod) == AuthMethodAPIKey {
			required = append(required, c.envVar)
		}
	}
	slices.Sort(required)
	return required
}

// ResolveAgentAPIKey resolves the API key for agent from env (taking precedence
// when non-empty) and projectEnv (.agent-layer/.env), matching Agent Layer's AL_
// secret resolution rules. It fails without echoing any secret value when the
// variable is missing, blank, or contains control characters.
func ResolveAgentAPIKey(agent string, env []string, projectEnv map[string]string) (string, error) {
	varName, ok := AgentAPIKeyEnvVar(agent)
	if !ok {
		return "", fmt.Errorf("agent %q does not support auth_method = %q", agent, AuthMethodAPIKey)
	}
	raw := ""
	if val, present := lookupEnvValue(env, varName); present && val != "" {
		raw = val
	} else if val := projectEnv[varName]; val != "" {
		raw = val
	}
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", fmt.Errorf(
			"%s is configured with agents.%s.auth_method = %q, but %s is missing or blank; set %s in your environment or .agent-layer/.env",
			agent, agent, AuthMethodAPIKey, varName, varName,
		)
	}
	if strings.ContainsAny(key, "\r\n\x00") {
		return "", fmt.Errorf(
			"%s is configured with agents.%s.auth_method = %q, but %s contains invalid newline or NUL characters",
			agent, agent, AuthMethodAPIKey, varName,
		)
	}
	return key, nil
}

// RedactSecrets replaces occurrences of non-empty secret values in text with
// "[REDACTED]".
func RedactSecrets(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text
}

func lookupEnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return entry[len(prefix):], true
		}
	}
	return "", false
}
