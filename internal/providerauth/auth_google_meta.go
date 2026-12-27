package providerauth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"

	"github.com/conn-castle/agent-layer/internal/clients"
)

const (
	agyProfileDirectory   = "antigravity-cli"
	agyAuthMethodConsumer = "consumer"
	// MuseBase is the official Muse subscription endpoint.
	MuseBase = "https://api.meta.ai"
)

var antigravityKeyringRead = readKeyring
var museKeyringRead = macOSKeyring

func readAntigravityKeyring(ctx context.Context, goos string) ([]byte, Failure) {
	// Antigravity 1.6+ uses the unified macOS Keychain account.
	if goos == platformDarwin {
		raw, fail := antigravityKeyringRead(ctx, "gemini", "antigravity-unified")
		if fail.Reason != reasonMissingCredential || ctx.Err() != nil {
			return raw, fail
		}
	}
	return antigravityKeyringRead(ctx, "gemini", agentAntigravity)
}

// antigravityCredential also returns the selected login record and the name of
// the native file it was read from, empty for a keyring login.
func antigravityCredential(ctx context.Context, s credentialSource) (Credential, []byte, string, Failure) {
	var useCredits *bool
	canRenew := true
	path := s.file
	if path == "" {
		if s.has("CLOUD_CODE_PA_ENDPOINT", "CLOUD_CODE_PA_BASE_URL") {
			return Credential{}, nil, "", unsupportedAuth(reasonCustomEndpoint)
		}
		profile := filepath.Join(s.root, ".agy", agyProfileDirectory)
		var rawSettings map[string]any
		if fail := settingsFile(filepath.Join(profile, "settings.json"), &rawSettings); fail.Status != "" {
			return Credential{}, nil, "", fail
		}
		if _, diskFail := decodeAntigravitySettings(rawSettings); diskFail.Status != "" {
			canRenew = false
		}
		rawSettings = mergeSettings(rawSettings, s.config)
		settings, fail := decodeAntigravitySettings(rawSettings)
		if fail.Status != "" {
			return Credential{}, nil, "", fail
		}
		path = filepath.Join(profile, "antigravity-oauth-token-unified")
		useCredits = settings.UseCredits
	}
	raw, fail := credentialFile(path)
	lockDir, name := filepath.Dir(path), filepath.Base(path)
	if s.file == "" && fail.Reason == reasonMissingCredential {
		name = "antigravity-oauth-token"
		raw, fail = credentialFile(filepath.Join(lockDir, name))
	}
	if s.file == "" && fail.Reason == reasonMissingCredential {
		name = ""
		raw, fail = readAntigravityKeyring(ctx, runtime.GOOS)
		if ctx.Err() != nil {
			return Credential{}, nil, "", contextFailure(ctx)
		}
		// One keyring login serves every HOME of this user.
		lockDir = existingDirOrFallback(osUserHome(), s.home("", ""))
	}
	if fail.Status != "" {
		return Credential{}, nil, "", fail
	}
	var data struct {
		Method string `json:"auth_method"`
		Email  string `json:"id_token_email"`
		Token  struct {
			Access  string          `json:"access_token"`
			Refresh string          `json:"refresh_token"`
			Expires json.RawMessage `json:"expiry"`
		} `json:"token"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return Credential{}, nil, "", invalidCredentials()
	}
	if data.Method != agyAuthMethodConsumer {
		return Credential{}, nil, "", unsupportedAuth(reasonCustomAuth)
	}
	if data.Token.Access == "" {
		return Credential{}, nil, "", invalidCredentials()
	}
	var native *nativeCredential
	if canRenew {
		native = s.native(lockDir, "", "")
	}
	return Credential{
		token: data.Token.Access, expires: clients.OptionalTime(data.Token.Expires), refreshable: data.Token.Refresh != "",
		Identity: localIdentity(agentAntigravity, data.Email, ""), UseCredits: useCredits,
		native: native,
	}, raw, name, Failure{}
}

type antigravitySettings struct {
	UseCredits    *bool  `json:"useG1Credits"`
	ModelProvider string `json:"modelProvider"`
	Auth          struct {
		Type string `json:"type"`
	} `json:"auth"`
	Security struct {
		Auth struct {
			Selected string `json:"selectedType"`
		} `json:"auth"`
	} `json:"security"`
}

func decodeAntigravitySettings(raw map[string]any) (antigravitySettings, Failure) {
	var settings antigravitySettings
	if len(raw) == 0 {
		return settings, Failure{}
	}
	encoded, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(encoded, &settings) != nil {
		return antigravitySettings{}, unsupportedAuth("provider_settings_unreadable")
	}
	if settings.ModelProvider == "gemini" {
		return antigravitySettings{}, nonSubscription(ReasonAPIKey)
	}
	switch textFrom(settings.Auth.Type, settings.Security.Auth.Selected) {
	case "gemini-api-key":
		return antigravitySettings{}, nonSubscription(ReasonAPIKey)
	case "", "oauth-personal", agyAuthMethodConsumer, "google-account":
		return settings, Failure{}
	default:
		return antigravitySettings{}, unsupportedAuth(reasonCustomAuth)
	}
}

func museCredentialPath(s credentialSource, keychain bool) (string, bool, Failure) {
	path := s.file
	allowKeychain := false
	if path == "" {
		if s.has("META_API_KEY") {
			return "", false, nonSubscription(ReasonAPIKey)
		}
		if customEndpoint(s.value("TBH_MINT_BASE_URL"), MuseBase) ||
			s.has("META_API_BASE_URL", "MUSE_API_BASE_URL", "TBH_API_BASE_URL") {
			return "", false, unsupportedAuth(reasonCustomEndpoint)
		}
		switch backend := s.value("TBH_CREDENTIAL_BACKEND"); backend {
		case "", credentialStoreFile:
			allowKeychain = keychain && backend == ""
		case credentialStoreKeychain:
			if !keychain {
				return "", false, unsupportedAuth(keyringUnavailable)
			}
			allowKeychain = true
		default:
			return "", false, unsupportedAuth(reasonCustomAuth)
		}
		home := s.home("XDG_CONFIG_HOME", ".config")
		if home == "" {
			return "", false, unsupportedAuth(reasonCredentialPath)
		}
		path = filepath.Join(home, agentMuse, authFilename)
	}
	return path, allowKeychain, Failure{}
}

func museCredential(s credentialSource, keychain bool) (Credential, Failure) {
	path, allowKeychain, fail := museCredentialPath(s, keychain)
	if fail.Status != "" {
		return Credential{}, fail
	}
	raw, fail := credentialFile(path)
	if fail.Status != "" {
		return Credential{}, fail
	}
	var data struct {
		Providers struct {
			Meta struct {
				Access    string          `json:"access_token"`
				Key       string          `json:"api_key"`
				Refresh   string          `json:"refresh_token"`
				Base      string          `json:"api_base_url"`
				Mechanism string          `json:"mechanism"`
				Storage   string          `json:"storage"`
				Email     string          `json:"user_email"`
				Expires   json.RawMessage `json:"expires_at"`
			} `json:"meta"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return Credential{}, invalidCredentials()
	}
	meta := data.Providers.Meta
	useKeychain := meta.Storage == credentialStoreKeychain
	if useKeychain && !allowKeychain {
		return Credential{}, unsupportedAuth(keyringUnavailable)
	}
	if meta.Mechanism != "oauth" {
		if meta.Key != "" || (useKeychain && meta.Mechanism == ReasonAPIKey) {
			return Credential{}, nonSubscription(ReasonAPIKey)
		}
		return Credential{}, missingCredentials()
	}
	if !useKeychain && meta.Access == "" {
		return Credential{}, invalidCredentials()
	}
	if meta.Base != "" && customEndpoint(meta.Base, MuseBase) && customEndpoint(meta.Base, MuseBase+"/v1") {
		return Credential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	auth := Credential{Identity: localIdentity(agentMuse, meta.Email, "")}
	xdg := filepath.Dir(filepath.Dir(path))
	if useKeychain {
		// Muse owns both token access and renewal for the shared Keychain login.
		auth.native = s.native(osUserLockDir(), "XDG_CONFIG_HOME", xdg)
		if auth.native == nil {
			return Credential{}, unsupportedAuth(reasonCredentialPath)
		}
		return auth, Failure{}
	}
	auth.native = s.native(filepath.Dir(path), "XDG_CONFIG_HOME", xdg)
	auth.token, auth.refreshable = meta.Access, meta.Refresh != ""
	auth.expires = clients.OptionalTime(meta.Expires)
	if auth.expires == nil {
		auth.expires = jwtExpiry(meta.Access)
	}
	return auth, Failure{}
}
