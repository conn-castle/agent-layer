package quota

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients/grok"
)

const grokBase = "https://cli-chat-proxy.grok.com/v1"

type grokSession struct {
	Key                 string          `json:"key"`
	Mode                string          `json:"auth_mode"`
	User                string          `json:"user_id"`
	Principal           string          `json:"principal_id"`
	PrincipalType       string          `json:"principal_type"`
	Team                string          `json:"team_id"`
	Email               string          `json:"email"`
	FirstName           string          `json:"first_name"`
	CreateTime          string          `json:"create_time"`
	CodingDataOptOut    *bool           `json:"coding_data_retention_opt_out"`
	ProfileImageAssetID string          `json:"profile_image_asset_id"`
	Refresh             string          `json:"refresh_token"`
	Expires             json.RawMessage `json:"expires_at"`
	Issuer              string          `json:"oidc_issuer"`
	Client              string          `json:"oidc_client_id"`
}

func grokLaunchSettings(s credentialSource) (home, client string, modelAuth map[string]string, fail failure) {
	home = s.value(grok.EnvHome)
	settings, fail := grokSettings(home)
	if fail.status != "" {
		return "", "", nil, fail
	}
	options := table(settings, "grok_com_config")
	endpoints := table(settings, "endpoints")
	authConfig := table(settings, "auth")
	if s.has("GROK_DEPLOYMENT_KEY") || setting(endpoints, "deployment_key") != "" ||
		customEndpoint(textFrom(s.value("GROK_CLI_CHAT_PROXY_BASE_URL"), setting(endpoints, "cli_chat_proxy_base_url")), grokBase) {
		return "", "", nil, unsupportedAuth(reasonCustomEndpoint)
	}
	if textFrom(s.value("GROK_MODELS_BASE_URL"), setting(endpoints, "models_base_url")) != "" ||
		customEndpoint(textFrom(s.value("GROK_XAI_API_BASE_URL"), setting(endpoints, "xai_api_base_url")), "https://api.x.ai/v1") {
		return "", "", nil, nonSubscription("custom_model_endpoint")
	}
	if textFrom(s.value("GROK_AUTH_PROVIDER_COMMAND"), setting(authConfig, "auth_provider_command"), setting(options, "auth_provider_command")) != "" {
		return "", "", nil, unsupportedAuth(reasonCustomAuth)
	}
	oidc := table(options, "oidc")
	issuer := textFrom(s.value("GROK_OIDC_ISSUER"), setting(oidc, "issuer"), grokIssuer)
	if strings.TrimRight(issuer, "/") != grokIssuer {
		return "", "", nil, unsupportedAuth("enterprise_oidc")
	}
	modelAuth = grokModelAuth(settings)
	model := textFrom(s.model, setting(table(settings, "models"), "default"))
	if mode := modelAuth[model]; mode != "" {
		if mode == statusNonSubscription {
			return "", "", nil, nonSubscription("model_api_key")
		}
		return "", "", nil, unsupportedAuth("model_custom_auth")
	}
	client = textFrom(s.value("GROK_OIDC_CLIENT_ID"), setting(oidc, "client_id"))
	return home, client, modelAuth, failure{}
}

func grokCredential(s credentialSource) (credential, failure) {
	if s.file != "" {
		return grokFileCredential(s.file, "")
	}
	home, client, modelAuth, fail := grokLaunchSettings(s)
	if fail.status != "" {
		return credential{}, fail
	}
	var auth credential
	if inline := s.value(grok.EnvAuth); inline != "" {
		var data grokSession
		if json.Unmarshal([]byte(inline), &data) != nil {
			return credential{}, unsupportedAuth(reasonCustomAuth)
		}
		if client != "" && data.Client != client {
			return credential{}, unsupportedAuth(reasonCustomAuth)
		}
		auth, fail = parseGrokSession(data)
	} else {
		path := grokAuthFilePath(s, home)
		auth, fail = grokFileCredential(path, client)
		auth.native = s.native(filepath.Dir(path), grok.EnvAuthPath, path)
	}
	// The installed CLI uses an active session ahead of an API-key fallback.
	if fail.reason == reasonMissingCredential && s.has(grok.EnvAPIKey, grok.EnvCodeAPIKey) {
		return credential{}, nonSubscription(reasonAPIKey)
	}
	auth.modelAuth = modelAuth
	return auth, fail
}

func grokAuthFilePath(s credentialSource, home string) string {
	if override := s.value(grok.EnvAuthPath); override != "" {
		return s.absolute(override)
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, authFilename)
}

func grokSettings(home string) (map[string]any, failure) {
	var result map[string]any
	for _, name := range []string{"managed_config.toml", nativeConfig, "requirements.toml"} {
		var layer map[string]any
		if fail := settingsFile(filepath.Join(home, name), &layer); fail.status != "" {
			return nil, fail
		}
		result = mergeSettings(result, layer)
	}
	return result, failure{}
}

func grokModelAuth(settings map[string]any) map[string]string {
	models := table(settings, "model")
	modes := make(map[string]string)
	for id := range models {
		model := table(models, id)
		switch {
		case setting(model, "auth_provider") != "" || setting(model, "model_provider") != "":
			modes[id] = statusUnsupported
		case setting(model, reasonAPIKey) != "" || model["env_key"] != nil ||
			setting(model, "base_url") != "" || setting(model, "api_base_url") != "" || model["extra_headers"] != nil || model["env_http_headers"] != nil:
			modes[id] = statusNonSubscription
		}
	}
	return modes
}

func grokFileCredential(path, client string) (credential, failure) {
	_, _, chosen, fail := selectGrokFileSession(path, client)
	if fail.status != "" {
		return credential{}, fail
	}
	return parseGrokSession(chosen)
}

func selectGrokFileSession(path, client string) (slot, clientID string, chosen grokSession, fail failure) {
	raw, fail := credentialFile(path)
	if fail.status != "" {
		return "", "", grokSession{}, fail
	}
	var entries map[string]grokSession
	if rawJSONAbsent(raw) || json.Unmarshal(raw, &entries) != nil {
		return "", "", grokSession{}, invalidCredentials()
	}
	if client != "" {
		slot = grokIssuer + "::" + client
		entry, ok := entries[slot]
		if !ok {
			return "", "", grokSession{}, missingCredentials()
		}
		if entry.Client != "" && entry.Client != client || customEndpoint(entry.Issuer, grokIssuer) {
			return "", "", grokSession{}, invalidCredentials()
		}
		return slot, client, entry, failure{}
	}
	var found bool
	for key, entry := range entries {
		issuer, id, ok := strings.Cut(key, "::")
		if !ok || issuer != grokIssuer || id == "" {
			continue
		}
		if entry.Client != "" && entry.Client != id || customEndpoint(entry.Issuer, grokIssuer) {
			return "", "", grokSession{}, invalidCredentials()
		}
		if found {
			return "", "", grokSession{}, unsupportedAuth(reasonAmbiguousSlot)
		}
		found, slot, clientID, chosen = true, key, id, entry
	}
	if !found {
		if len(entries) > 0 {
			return "", "", grokSession{}, unsupportedAuth(reasonCustomAuth)
		}
		return "", "", grokSession{}, missingCredentials()
	}
	return slot, clientID, chosen, failure{}
}

func parseGrokSession(data grokSession) (credential, failure) {
	switch data.Mode {
	case reasonAPIKey, authModeAPIKey:
		return credential{}, nonSubscription(reasonAPIKey)
	case "oidc":
		if customEndpoint(data.Issuer, grokIssuer) {
			return credential{}, unsupportedAuth("enterprise_oidc")
		}
	default:
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	if strings.TrimSpace(data.Key) == "" {
		return credential{}, invalidCredentials()
	}
	return credential{
		token: data.Key, expires: optionalTime(data.Expires), refreshable: data.Refresh != "",
		identity: subscription(agentGrok, grokPrincipal(data.User, data.Principal, data.Team), "", false),
	}, failure{}
}

func grokPrincipal(user, principal, team string) string {
	id := textFrom(principal, user)
	if id == "" {
		return ""
	}
	if team != "" {
		return team + "/" + id
	}
	return id
}
