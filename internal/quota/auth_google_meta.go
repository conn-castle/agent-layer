package quota

import (
	"context"
	"encoding/json"
	"path/filepath"
)

const (
	agyProfileDirectory   = "antigravity-cli"
	agyAuthMethodConsumer = "consumer"
	agyUnifiedTokenFile   = "antigravity-oauth-token-unified" // #nosec G101 -- native credential filename, not a secret.
	agyLegacyTokenFile    = "antigravity-oauth-token"         // #nosec G101 -- native credential filename, not a secret.
	museBase              = "https://api.meta.ai"
)

var antigravityKeyringRead = readKeyring

type antigravityResolvedStore struct {
	raw        []byte
	filename   string
	lockDir    string
	useCredits *bool
	canRenew   bool
}

func antigravityStoredCredential(ctx context.Context, s credentialSource, read keyringReader) (antigravityResolvedStore, failure) {
	var useCredits *bool
	canRenew := true
	path := s.file
	filename := filepath.Base(path)
	if path == "" {
		if s.has("CLOUD_CODE_PA_ENDPOINT", "CLOUD_CODE_PA_BASE_URL") {
			return antigravityResolvedStore{}, unsupportedAuth(reasonCustomEndpoint)
		}
		profile := filepath.Join(s.root, ".agy", agyProfileDirectory)
		var rawSettings map[string]any
		if fail := settingsFile(filepath.Join(profile, "settings.json"), &rawSettings); fail.status != "" {
			return antigravityResolvedStore{}, fail
		}
		if _, diskFail := decodeAntigravitySettings(rawSettings); diskFail.status != "" {
			canRenew = false
		}
		rawSettings = mergeSettings(rawSettings, s.config)
		settings, fail := decodeAntigravitySettings(rawSettings)
		if fail.status != "" {
			return antigravityResolvedStore{}, fail
		}
		filename = agyUnifiedTokenFile
		path = filepath.Join(profile, filename)
		useCredits = settings.UseCredits
	}
	raw, fail := credentialFile(path)
	lockDir := filepath.Dir(path)
	if s.file == "" && fail.reason == reasonMissingCredential {
		filename = agyLegacyTokenFile
		raw, fail = credentialFile(filepath.Join(lockDir, filename))
	}
	if s.file == "" && fail.reason == reasonMissingCredential && read != nil {
		filename = ""
		raw, fail = read(ctx, "gemini", agentAntigravity)
		lockDir = s.home("", "")
	}
	if fail.status != "" {
		return antigravityResolvedStore{}, fail
	}
	return antigravityResolvedStore{
		raw:        raw,
		filename:   filename,
		lockDir:    lockDir,
		useCredits: useCredits,
		canRenew:   canRenew,
	}, failure{}
}

func antigravityCredential(ctx context.Context, s credentialSource) (credential, failure) {
	store, fail := antigravityStoredCredential(ctx, s, antigravityKeyringRead)
	if fail.status != "" {
		return credential{}, fail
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
	if rawJSONAbsent(store.raw) || json.Unmarshal(store.raw, &data) != nil {
		return credential{}, invalidCredentials()
	}
	if data.Method != agyAuthMethodConsumer {
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	if data.Token.Access == "" {
		return credential{}, invalidCredentials()
	}
	var native *nativeCredential
	if store.canRenew {
		native = s.native(store.lockDir, "", "")
	}
	return credential{
		token: data.Token.Access, expires: optionalTime(data.Token.Expires), refreshable: data.Token.Refresh != "",
		identity: subscription(agentAntigravity, data.Email, "", false), useCredits: store.useCredits,
		native: native,
	}, failure{}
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
		case "keychain":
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
	useKeychain := meta.Storage == "keychain"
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
	auth := credential{identity: subscription(agentMuse, meta.Email, "", false)}
	xdg := filepath.Dir(filepath.Dir(path))
	if useKeychain {
		// Muse owns both token access and renewal for the shared Keychain login.
		auth.native = s.native(osUserLockDir(), "XDG_CONFIG_HOME", xdg)
		if auth.native == nil {
			return credential{}, unsupportedAuth(reasonCredentialPath)
		}
		return auth, failure{}
	}
	auth.native = s.native(filepath.Dir(path), "XDG_CONFIG_HOME", xdg)
	auth.token, auth.refreshable = meta.Access, meta.Refresh != ""
	auth.expires = optionalTime(meta.Expires)
	if auth.expires == nil {
		auth.expires = jwtExpiry(meta.Access)
	}
	return auth, failure{}
}
