package quota

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
)

const (
	agyProfileDirectory   = "antigravity-cli"
	agyAuthMethodConsumer = "consumer"
	museBase              = "https://api.meta.ai"
)

var antigravityKeyringRead = readKeyring
var museKeyringRead = macOSKeyring

// readAntigravityKeyring also returns how many preferred stores had no login,
// counting the two login files that come before the keyring.
func readAntigravityKeyring(ctx context.Context, s credentialSource, goos string) ([]byte, int, failure) {
	fallback := 2
	// Antigravity 1.6+ uses the unified macOS Keychain account.
	if goos == platformDarwin {
		raw, fail := antigravityKeyringRead(ctx, "gemini", "antigravity-unified")
		if fail.reason != reasonMissingCredential || ctx.Err() != nil || !s.searches(fallback+1) {
			return raw, fallback, fail
		}
		fallback++
	}
	raw, fail := antigravityKeyringRead(ctx, "gemini", agentAntigravity)
	return raw, fallback, fail
}

// antigravityCredential also returns the selected login record and the name of
// the native file it was read from, empty for a keyring login.
func antigravityCredential(ctx context.Context, s credentialSource) (credential, []byte, string, failure) {
	var useCredits *bool
	canRenew := true
	path := s.file
	if path == "" {
		if s.has("CLOUD_CODE_PA_ENDPOINT", "CLOUD_CODE_PA_BASE_URL") {
			return credential{}, nil, "", unsupportedAuth(reasonCustomEndpoint)
		}
		profile := filepath.Join(s.root, ".agy", agyProfileDirectory)
		var rawSettings map[string]any
		if fail := settingsFile(filepath.Join(profile, "settings.json"), &rawSettings); fail.status != "" {
			return credential{}, nil, "", fail
		}
		if _, diskFail := decodeAntigravitySettings(rawSettings); diskFail.status != "" {
			canRenew = false
		}
		rawSettings = mergeSettings(rawSettings, s.config)
		settings, fail := decodeAntigravitySettings(rawSettings)
		if fail.status != "" {
			return credential{}, nil, "", fail
		}
		path = filepath.Join(profile, "antigravity-oauth-token-unified")
		useCredits = settings.UseCredits
	}
	raw, fail := credentialFile(path)
	lockDir, name, fallback := filepath.Dir(path), filepath.Base(path), 0
	if s.file == "" && fail.reason == reasonMissingCredential && s.searches(1) {
		name, fallback = "antigravity-oauth-token", 1
		raw, fail = credentialFile(filepath.Join(lockDir, name))
	}
	if s.file == "" && fail.reason == reasonMissingCredential && s.searches(2) {
		name = ""
		raw, fallback, fail = readAntigravityKeyring(ctx, s, runtime.GOOS)
		if ctx.Err() != nil {
			return credential{}, nil, "", contextFailure(ctx)
		}
		lockDir = s.home("", "")
	}
	if fail.status != "" {
		return credential{}, nil, "", fail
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
		return credential{}, nil, "", invalidCredentials()
	}
	if data.Method != agyAuthMethodConsumer {
		return credential{}, nil, "", unsupportedAuth(reasonCustomAuth)
	}
	if data.Token.Access == "" {
		return credential{}, nil, "", invalidCredentials()
	}
	var native *nativeCredential
	if canRenew {
		native = s.native(lockDir, "", "")
	}
	return credential{
		token: data.Token.Access, expires: optionalTime(data.Token.Expires), refreshable: data.Token.Refresh != "",
		identity: subscription(agentAntigravity, data.Email, "", false), useCredits: useCredits,
		native: native, fallback: fallback,
	}, raw, name, failure{}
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

func decodeAntigravitySettings(raw map[string]any) (antigravitySettings, failure) {
	var settings antigravitySettings
	if len(raw) == 0 {
		return settings, failure{}
	}
	encoded, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(encoded, &settings) != nil {
		return antigravitySettings{}, unsupportedAuth("provider_settings_unreadable")
	}
	if settings.ModelProvider == "gemini" {
		return antigravitySettings{}, nonSubscription(reasonAPIKey)
	}
	switch textFrom(settings.Auth.Type, settings.Security.Auth.Selected) {
	case "gemini-api-key":
		return antigravitySettings{}, nonSubscription(reasonAPIKey)
	case "", "oauth-personal", agyAuthMethodConsumer, "google-account":
		return settings, failure{}
	default:
		return antigravitySettings{}, unsupportedAuth(reasonCustomAuth)
	}
}

func museCredentialPath(s credentialSource, keychain bool) (string, bool, failure) {
	path := s.file
	allowKeychain := false
	if path == "" {
		if s.has("META_API_KEY") {
			return "", false, nonSubscription(reasonAPIKey)
		}
		if customEndpoint(s.value("TBH_MINT_BASE_URL"), museBase) ||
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
	return path, allowKeychain, failure{}
}

func museCredential(s credentialSource, keychain bool) (credential, failure) {
	path, allowKeychain, fail := museCredentialPath(s, keychain)
	if fail.status != "" {
		return credential{}, fail
	}
	raw, fail := credentialFile(path)
	if fail.status != "" {
		return credential{}, fail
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
		return credential{}, invalidCredentials()
	}
	meta := data.Providers.Meta
	useKeychain := meta.Storage == credentialStoreKeychain
	if useKeychain && !allowKeychain {
		return credential{}, unsupportedAuth(keyringUnavailable)
	}
	if meta.Mechanism != "oauth" {
		if meta.Key != "" || (useKeychain && meta.Mechanism == reasonAPIKey) {
			return credential{}, nonSubscription(reasonAPIKey)
		}
		return credential{}, missingCredentials()
	}
	if !useKeychain && meta.Access == "" {
		return credential{}, invalidCredentials()
	}
	if meta.Base != "" && customEndpoint(meta.Base, museBase) && customEndpoint(meta.Base, museBase+"/v1") {
		return credential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	auth := credential{identity: subscription(agentMuse, meta.Email, "", false), native: s.museNative(path, useKeychain)}
	if useKeychain {
		// Muse owns both token access and renewal for the shared Keychain login.
		if auth.native == nil {
			return credential{}, unsupportedAuth(reasonCredentialPath)
		}
		return auth, failure{}
	}
	auth.token, auth.refreshable = meta.Access, meta.Refresh != ""
	auth.expires = optionalTime(meta.Expires)
	if auth.expires == nil {
		auth.expires = jwtExpiry(meta.Access)
	}
	return auth, failure{}
}

// museNative returns how Muse renews the login recorded at path. Keychain logins
// share one item per OS user, so they all lock that user's home directory.
func (s credentialSource) museNative(path string, keychain bool) *nativeCredential {
	lockDir := filepath.Dir(path)
	if keychain {
		lockDir = osUserLockDir()
	}
	return s.native(lockDir, "XDG_CONFIG_HOME", filepath.Dir(filepath.Dir(path)))
}
