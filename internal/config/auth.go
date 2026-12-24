package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// Supported values for agents.<name>.auth_method.
const (
	AuthMethodSubscription = "subscription"
	AuthMethodAPIKey       = "api_key"
)

type agentAuth struct {
	name    string
	enabled *bool
	method  *string
}

func (a AgentsConfig) authSettings() []agentAuth {
	return []agentAuth{
		{agentAntigravity, a.Antigravity.Enabled, a.Antigravity.AuthMethod},
		{agentClaude, a.Claude.Enabled, a.Claude.AuthMethod},
		{agentCodex, a.Codex.Enabled, a.Codex.AuthMethod},
		{agentGrok, a.Grok.Enabled, a.Grok.AuthMethod},
		{agentMuse, a.Muse.Enabled, a.Muse.AuthMethod},
	}
}

// UsesAPIKeyAuth reports whether the agent is configured for API billing.
func UsesAPIKeyAuth(cfg Config, agent string) bool {
	for _, a := range cfg.Agents.authSettings() {
		if a.name == agent {
			return a.method != nil && *a.method == AuthMethodAPIKey
		}
	}
	return false
}

// AgentAPIKeyEnvVar returns the project key variable for an agent.
func AgentAPIKeyEnvVar(agent string) string {
	return "AL_" + strings.ToUpper(agent) + "_API_KEY"
}

// RequiredAPIKeyEnvVars lists the keys needed by enabled agents for doctor
// and the built-in dispatch server.
func RequiredAPIKeyEnvVars(cfg Config) []string {
	var required []string
	for _, a := range cfg.Agents.authSettings() {
		if IsAgentEnabled(a.enabled) && a.method != nil && *a.method == AuthMethodAPIKey {
			required = append(required, AgentAPIKeyEnvVar(a.name))
		}
	}
	return required
}

// LoadAgentAuthMethod reads and validates only agents.<agent>.auth_method from
// path without failing on unrelated config sections. Missing files default to
// subscription auth; unreadable or malformed TOML fails closed.
func LoadAgentAuthMethod(path, agent string) (string, error) {
	data, err := fsutil.ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AuthMethodSubscription, nil
		}
		return "", fmt.Errorf("failed to read config file %s: %w", path, err)
	}
	var doc struct {
		Agents map[string]map[string]any `toml:"agents"`
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf(messages.ConfigInvalidConfigFmt, path, err)
	}
	raw, ok := doc.Agents[agent]["auth_method"]
	if !ok {
		return AuthMethodSubscription, nil
	}
	method, ok := raw.(string)
	if !ok || (method != AuthMethodSubscription && method != AuthMethodAPIKey) {
		return "", fmt.Errorf(messages.ConfigAgentAuthMethodInvalidFmt, path, agent, fmt.Sprint(raw))
	}
	return method, nil
}

// ResolveAPIKey resolves an agent's configured AL_<AGENT>_API_KEY from env and
// projectEnv, preferring a non-empty caller value over .env.
func ResolveAPIKey(agent string, env []string, projectEnv map[string]string) (string, error) {
	name := AgentAPIKeyEnvVar(agent)
	raw, _ := lookupEnviron(env, name)
	key := strings.TrimSpace(cmp.Or(raw, projectEnv[name]))
	if key == "" {
		return "", fmt.Errorf("agents.%s.auth_method = %q requires %s; set it in your environment or .agent-layer/.env", agent, AuthMethodAPIKey, name)
	}
	if strings.ContainsAny(key, "\r\n\x00") {
		return "", fmt.Errorf("agents.%s.auth_method = %q: %s contains a newline or NUL", agent, AuthMethodAPIKey, name)
	}
	return key, nil
}

// APIKey returns an empty key only for subscription launches. As for other
// AL_ secrets, a non-empty caller value takes precedence over .env.
func (p *ProjectConfig) APIKey(agent string, env []string) (string, error) {
	if !UsesAPIKeyAuth(p.Config, agent) {
		return "", nil
	}
	return ResolveAPIKey(agent, env, p.Env)
}

var agentAPIKeyEnvVars = func() []string {
	agents := (AgentsConfig{}).authSettings()
	names := make([]string, len(agents))
	for i, a := range agents {
		names[i] = AgentAPIKeyEnvVar(a.name)
	}
	return names
}()

var providerAPIKeyEnvVars = []string{
	"ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY",
	"XAI_API_KEY", "GROK_CODE_XAI_API_KEY", "META_API_KEY",
}

// IsAgentAPIKeyEnvVar recognizes project billing variables.
func IsAgentAPIKeyEnvVar(name string) bool {
	return slices.Contains(agentAPIKeyEnvVars, name)
}

// ReferencedAPIKeyEnvVars returns the agent key placeholders used in values.
func ReferencedAPIKeyEnvVars(values ...string) []string {
	var found []string
	for _, value := range values {
		for _, name := range envref.Names(value) {
			if IsAgentAPIKeyEnvVar(name) {
				found = append(found, name)
			}
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// WithoutAPIKeyEnvVars strips billing keys except those explicitly kept for a provider.
func WithoutAPIKeyEnvVars(env []string, keep ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !slices.Contains(keep, key) && (IsAgentAPIKeyEnvVar(key) || slices.Contains(providerAPIKeyEnvVars, key)) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// WithoutAgentAPIKeyEnvVars strips AL_<AGENT>_API_KEY variables while leaving
// provider-native variables untouched.
func WithoutAgentAPIKeyEnvVars(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if IsAgentAPIKeyEnvVar(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// CollectAPIKeySecrets includes both sources even when one overrides the other,
// expanded with URL- and quote-escaped redaction forms. Redact longer forms
// first when one is a prefix of another.
func CollectAPIKeySecrets(env []string, projectEnv map[string]string, extra ...string) []string {
	var secrets []string
	add := func(raw string) {
		key := strings.TrimSpace(raw)
		if key == "" {
			return
		}
		for _, form := range envref.RedactionForms(key) {
			if !slices.Contains(secrets, form) {
				secrets = append(secrets, form)
			}
		}
	}
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && IsAgentAPIKeyEnvVar(name) {
			add(value)
		}
	}
	for _, name := range agentAPIKeyEnvVars {
		add(projectEnv[name])
	}
	for _, value := range extra {
		add(value)
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	return secrets
}

// ContainsAnySecret checks provider identifiers before they are persisted.
func ContainsAnySecret(text string, secrets []string) bool {
	for _, key := range secrets {
		if key == "" {
			continue
		}
		for _, form := range envref.RedactionForms(key) {
			if strings.Contains(text, form) {
				return true
			}
		}
	}
	return false
}

// RedactSecrets removes raw and escaped billing secrets from provider output.
func RedactSecrets(text string, secrets ...string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	placeholders := make(map[string]string, len(secrets))
	for _, key := range secrets {
		if key == "" {
			continue
		}
		for _, form := range envref.RedactionForms(key) {
			placeholders[form] = "[REDACTED]"
		}
	}
	return envref.Redact(text, placeholders)
}
