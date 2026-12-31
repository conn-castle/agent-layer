package providerauth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/jsontime"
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

// grokLogin is a stored session and the first-party slot that holds it.
type grokLogin struct {
	grokSession
	slot, client string
}

// mismatched reports whether the session's metadata contradicts its slot.
func (l grokLogin) mismatched() bool {
	return l.Client != "" && l.Client != l.client || customEndpoint(l.Issuer, grokIssuer)
}

// GrokAuthFile returns the login file that the Grok CLI selects under env when
// started in workDir, or "" when no home is known. The login entry itself stays
// unresolved so callers can observe a symlink.
func GrokAuthFile(env []string, workDir string) string {
	s := credentialSource{env: env, workDir: workDir}
	separator := string(os.PathSeparator)
	override := s.value(grok.EnvAuthPath)
	switch {
	case filepath.IsAbs(override):
		return override
	case override != "":
		dir, name := filepath.Split(override)
		return s.absolute("."+separator+dir) + separator + name
	}
	home := grok.EffectiveHomeDir(env, workDir)
	if home == "" {
		return ""
	}
	return filepath.Join(home, authFilename)
}

// grokCredential also returns the selected login record, which has no slot when
// GROK_AUTH supplies the session inline. strict applies to grokFileLogin.
func grokCredential(s credentialSource, strict bool) (Credential, grokLogin, Failure) {
	if s.file != "" {
		login, fail := grokFileLogin(s.file, "", strict)
		if fail.Status != "" {
			return Credential{}, grokLogin{}, fail
		}
		auth, fail := login.credential()
		return auth, login, fail
	}
	home := grok.EffectiveHomeDir(s.env, s.workDir)
	if home == "" {
		return Credential{}, grokLogin{}, unsupportedAuth(reasonCredentialPath)
	}
	settings, fail := grokSettings(home)
	if fail.Status != "" {
		return Credential{}, grokLogin{}, fail
	}
	options := table(settings, "grok_com_config")
	endpoints := table(settings, "endpoints")
	authConfig := table(settings, "auth")
	if s.has("GROK_DEPLOYMENT_KEY") || setting(endpoints, "deployment_key") != "" ||
		customEndpoint(textFrom(s.value("GROK_CLI_CHAT_PROXY_BASE_URL"), setting(endpoints, "cli_chat_proxy_base_url")), GrokBase) {
		return Credential{}, grokLogin{}, unsupportedAuth(reasonCustomEndpoint)
	}
	if textFrom(s.value("GROK_MODELS_BASE_URL"), setting(endpoints, "models_base_url")) != "" ||
		customEndpoint(textFrom(s.value("GROK_XAI_API_BASE_URL"), setting(endpoints, "xai_api_base_url")), "https://api.x.ai/v1") {
		return Credential{}, grokLogin{}, nonSubscription("custom_model_endpoint")
	}
	if textFrom(s.value("GROK_AUTH_PROVIDER_COMMAND"), setting(authConfig, "auth_provider_command"), setting(options, "auth_provider_command")) != "" {
		return Credential{}, grokLogin{}, unsupportedAuth(reasonCustomAuth)
	}
	oidc := table(options, "oidc")
	issuer := textFrom(s.value("GROK_OIDC_ISSUER"), setting(oidc, "issuer"), grokIssuer)
	if strings.TrimRight(issuer, "/") != grokIssuer {
		return Credential{}, grokLogin{}, unsupportedAuth("enterprise_oidc")
	}
	modelAuth := grokModelAuth(settings)
	model := textFrom(s.model, setting(table(settings, "models"), "default"))
	if mode := modelAuth[model]; mode != "" {
		if mode == StatusNonSubscription {
			return Credential{}, grokLogin{}, nonSubscription("model_api_key")
		}
		return Credential{}, grokLogin{}, unsupportedAuth("model_custom_auth")
	}
	client := textFrom(s.value("GROK_OIDC_CLIENT_ID"), setting(oidc, "client_id"))
	var login grokLogin
	var native *nativeCredential
	if inline := s.value(grok.EnvAuth); inline != "" {
		if json.Unmarshal([]byte(inline), &login.grokSession) != nil || client != "" && login.Client != client {
			return Credential{}, grokLogin{}, unsupportedAuth(reasonCustomAuth)
		}
	} else {
		// Follow a symlinked entry to the real store, so that every route to one
		// login shares its renewal lock and the client replaces the store itself.
		store := providerhome.ResolvePath(GrokAuthFile(s.env, s.workDir))
		login, fail = grokFileLogin(store, client, strict)
		native = s.native(filepath.Dir(store), grok.EnvAuthPath, store)
	}
	var auth Credential
	if fail.Status == "" {
		auth, fail = login.credential()
	}
	// The installed CLI uses an active session ahead of an API-key fallback.
	if fail.Reason == reasonMissingCredential && s.has(grok.EnvAPIKey, grok.EnvCodeAPIKey) {
		return Credential{}, grokLogin{}, nonSubscription(ReasonAPIKey)
	}
	auth.native, auth.ModelAuth = native, modelAuth
	return auth, login, fail
}

func grokSettings(home string) (map[string]any, Failure) {
	var result map[string]any
	for _, name := range []string{"managed_config.toml", nativeConfig, "requirements.toml"} {
		var layer map[string]any
		if fail := settingsFile(filepath.Join(home, name), &layer); fail.Status != "" {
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

// grokFileLogin selects the first-party login for client, or the only one when
// client is empty. Ordinary selection then skips mismatched slots; strict
// selection counts them, so a second slot is always ambiguous.
func grokFileLogin(path, client string, strict bool) (grokLogin, Failure) {
	raw, fail := credentialFile(path)
	if fail.Status != "" {
		return grokLogin{}, fail
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return grokLogin{}, invalidCredentials()
	}
	var found []grokLogin
	for slot, entry := range entries {
		issuer, id, ok := strings.Cut(slot, "::")
		if !ok || issuer != grokIssuer || id == "" || client != "" && id != client {
			continue
		}
		login := grokLogin{slot: slot, client: id}
		if fail := decodeMember(entry, &login.grokSession); fail.Status != "" {
			return grokLogin{}, fail
		}
		if strict || client != "" || !login.mismatched() {
			found = append(found, login)
		}
	}
	switch {
	case len(found) > 1:
		return grokLogin{}, unsupportedAuth(reasonAmbiguousSlot)
	case len(found) == 1 && found[0].mismatched():
		return grokLogin{}, invalidCredentials()
	case len(found) == 1:
		return found[0], Failure{}
	case client == "" && len(entries) > 0:
		return grokLogin{}, unsupportedAuth(reasonCustomAuth)
	default:
		return grokLogin{}, missingCredentials()
	}
}

func (l grokSession) credential() (Credential, Failure) {
	switch l.Mode {
	case ReasonAPIKey, "apikey":
		return Credential{}, nonSubscription(ReasonAPIKey)
	case "oidc":
		if customEndpoint(l.Issuer, grokIssuer) {
			return Credential{}, unsupportedAuth("enterprise_oidc")
		}
	default:
		return Credential{}, unsupportedAuth(reasonCustomAuth)
	}
	if l.Key == "" {
		return Credential{}, invalidCredentials()
	}
	return Credential{
		token: l.Key, expires: jsontime.OptionalTime(l.Expires), refreshable: l.Refresh != "",
		Identity: localIdentity(agentGrok, GrokPrincipal(l.User, l.Principal, l.Team), ""),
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
