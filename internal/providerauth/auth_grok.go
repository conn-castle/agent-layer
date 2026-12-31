package providerauth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/jsontime"
	"github.com/conn-castle/agent-layer/internal/providerenv"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// GrokBase is the official Grok subscription endpoint.
const GrokBase = "https://cli-chat-proxy.grok.com/v1"

// grokSession is one session in Grok's stored login record.
type grokSession struct {
	Key       string          `json:"key"`
	Mode      string          `json:"auth_mode"`
	User      string          `json:"user_id"`
	Principal string          `json:"principal_id"`
	Team      string          `json:"team_id"`
	Refresh   string          `json:"refresh_token"`
	Expires   json.RawMessage `json:"expires_at"`
	Issuer    string          `json:"oidc_issuer"`
	Client    string          `json:"oidc_client_id"`
}

// GrokAuthPaths returns the settings home and login entry selected by Grok.
// Leave the final entry unresolved so discovery can observe symlinks.
func GrokAuthPaths(env []string, workDir string) (home, file string) {
	home = providerenv.EffectiveGrokHome(env, workDir)
	s := credentialSource{env: env, workDir: workDir}
	file = s.value(providerenv.GrokAuthPathEnv)
	switch {
	case file == "" && home != "":
		file = home + string(os.PathSeparator) + authFilename
	case file != "" && !filepath.IsAbs(file):
		dir, name := filepath.Split(file)
		file = s.absolute(textFrom(dir, ".")) + string(os.PathSeparator) + name
	}
	return home, file
}

// grokCredential also returns the stored session, nil for inline GROK_AUTH.
func grokCredential(s credentialSource, strict bool) (Credential, *grokSession, Failure) {
	if s.file != "" {
		return grokFileCredential(s.file, "", strict)
	}
	home, path := GrokAuthPaths(s.env, s.workDir)
	if home == "" {
		return Credential{}, nil, unsupportedAuth(reasonCredentialPath)
	}
	settings, fail := grokSettings(home)
	if fail.Status != "" {
		return Credential{}, nil, fail
	}
	options := table(settings, "grok_com_config")
	endpoints := table(settings, "endpoints")
	authConfig := table(settings, "auth")
	if s.has("GROK_DEPLOYMENT_KEY") || setting(endpoints, "deployment_key") != "" ||
		customEndpoint(textFrom(s.value("GROK_CLI_CHAT_PROXY_BASE_URL"), setting(endpoints, "cli_chat_proxy_base_url")), GrokBase) {
		return Credential{}, nil, unsupportedAuth(reasonCustomEndpoint)
	}
	if textFrom(s.value("GROK_MODELS_BASE_URL"), setting(endpoints, "models_base_url")) != "" ||
		customEndpoint(textFrom(s.value("GROK_XAI_API_BASE_URL"), setting(endpoints, "xai_api_base_url")), "https://api.x.ai/v1") {
		return Credential{}, nil, nonSubscription("custom_model_endpoint")
	}
	if textFrom(s.value("GROK_AUTH_PROVIDER_COMMAND"), setting(authConfig, "auth_provider_command"), setting(options, "auth_provider_command")) != "" {
		return Credential{}, nil, unsupportedAuth(reasonCustomAuth)
	}
	oidc := table(options, "oidc")
	issuer := textFrom(s.value("GROK_OIDC_ISSUER"), setting(oidc, "issuer"), grokIssuer)
	if strings.TrimRight(issuer, "/") != grokIssuer {
		return Credential{}, nil, unsupportedAuth("enterprise_oidc")
	}
	modelAuth := grokModelAuth(settings)
	model := textFrom(s.model, setting(table(settings, "models"), "default"))
	if mode := modelAuth[model]; mode != "" {
		if mode == StatusNonSubscription {
			return Credential{}, nil, nonSubscription("model_api_key")
		}
		return Credential{}, nil, unsupportedAuth("model_custom_auth")
	}
	client := textFrom(s.value("GROK_OIDC_CLIENT_ID"), setting(oidc, "client_id"))
	var auth Credential
	var stored *grokSession
	if inline := s.value(providerenv.GrokAuthEnv); inline != "" {
		var data grokSession
		if json.Unmarshal([]byte(inline), &data) != nil || client != "" && data.Client != client {
			return Credential{}, nil, unsupportedAuth(reasonCustomAuth)
		}
		auth, fail = parseGrokSession(data)
	} else {
		// Renew the real store under its directory lock even through a symlink.
		path = providerhome.ResolvePath(path)
		auth, stored, fail = grokFileCredential(path, client, strict)
		auth.native = s.native(filepath.Dir(path), providerenv.GrokAuthPathEnv, path)
	}
	// The installed CLI uses an active session ahead of an API-key fallback.
	if fail.Reason == reasonMissingCredential && s.has(providerenv.GrokAPIKeyEnv, providerenv.GrokCodeAPIKeyEnv) {
		return Credential{}, nil, nonSubscription(ReasonAPIKey)
	}
	auth.ModelAuth = modelAuth
	return auth, stored, fail
}

func grokSettings(home string) (map[string]any, Failure) {
	var result map[string]any
	for _, name := range []string{"managed_config.toml", nativeConfig, "requirements.toml"} {
		var layer map[string]any
		if fail := settingsFile(home+string(os.PathSeparator)+name, &layer); fail.Status != "" {
			return nil, fail
		}
		result = mergeSettings(result, layer)
	}
	return result, Failure{}
}

func grokModelAuth(settings map[string]any) map[string]string {
	models := table(settings, "model")
	modes := make(map[string]string)
	for id := range models {
		model := table(models, id)
		switch {
		case setting(model, "auth_provider") != "" || setting(model, "model_provider") != "":
			modes[id] = StatusUnsupported
		case setting(model, ReasonAPIKey) != "" || model["env_key"] != nil ||
			setting(model, "base_url") != "" || setting(model, "api_base_url") != "" || model["extra_headers"] != nil || model["env_http_headers"] != nil:
			modes[id] = StatusNonSubscription
		}
	}
	return modes
}

func grokFileCredential(path, client string, strict bool) (Credential, *grokSession, Failure) {
	raw, fail := credentialFile(path)
	if fail.Status != "" {
		return Credential{}, nil, fail
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return Credential{}, nil, invalidCredentials()
	}
	var chosen grokSession
	var matches int
	var mismatched bool
	for slot, entry := range entries {
		issuer, id, ok := strings.Cut(slot, "::")
		if !ok || issuer != grokIssuer || id == "" || client != "" && id != client {
			continue
		}
		var session grokSession
		if fail := decodeMember(entry, &session); fail.Status != "" {
			return Credential{}, nil, fail
		}
		// Isolation counts even mismatched slots when checking ambiguity.
		if session.Client != "" && session.Client != id || customEndpoint(session.Issuer, grokIssuer) {
			if !strict && client == "" {
				continue
			}
			mismatched = true
		}
		matches++
		session.Client = id
		chosen = session
	}
	switch {
	case matches > 1:
		return Credential{}, nil, unsupportedAuth(reasonAmbiguousSlot)
	case matches == 0:
		if client == "" && len(entries) > 0 {
			return Credential{}, nil, unsupportedAuth(reasonCustomAuth)
		}
		return Credential{}, nil, missingCredentials()
	case mismatched:
		return Credential{}, nil, invalidCredentials()
	}
	auth, fail := parseGrokSession(chosen)
	return auth, &chosen, fail
}

func parseGrokSession(data grokSession) (Credential, Failure) {
	switch data.Mode {
	case ReasonAPIKey, "apikey":
		return Credential{}, nonSubscription(ReasonAPIKey)
	case "oidc":
		if customEndpoint(data.Issuer, grokIssuer) {
			return Credential{}, unsupportedAuth("enterprise_oidc")
		}
	default:
		return Credential{}, unsupportedAuth(reasonCustomAuth)
	}
	if data.Key == "" {
		return Credential{}, invalidCredentials()
	}
	return Credential{
		token: data.Key, expires: jsontime.OptionalTime(data.Expires), refreshable: data.Refresh != "",
		Identity: localIdentity(agentGrok, GrokPrincipal(data.User, data.Principal, data.Team), ""),
	}, Failure{}
}

// GrokPrincipal identifies the same account in login metadata and provider responses.
func GrokPrincipal(user, principal, team string) string {
	id := textFrom(principal, user)
	if id == "" {
		return ""
	}
	if team != "" {
		return team + "/" + id
	}
	return id
}
