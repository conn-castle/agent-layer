package providerauth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"

	"github.com/conn-castle/agent-layer/internal/jsontime"
	"github.com/conn-castle/agent-layer/internal/providerenv"
)

const (
	agyProfileDirectory   = "antigravity-cli"
	agyAuthMethodConsumer = "consumer"
	// MuseBase is the official Muse subscription endpoint.
	MuseBase = "https://api.meta.ai"
)

func readAntigravityKeyring(ctx context.Context, goos string, read keyringReader) ([]byte, Failure) {
	// Antigravity 1.6+ uses the unified macOS Keychain account.
	if goos == platformDarwin {
		raw, fail := read(ctx, "gemini", "antigravity-unified")
		if fail.Reason != reasonMissingCredential || ctx.Err() != nil {
			return raw, fail
		}
	}
	return read(ctx, "gemini", agentAntigravity)
}

// antigravityAccess holds the token fields that an isolated container may receive.
type antigravityAccess struct {
	Access    string          `json:"access_token"`
	TokenType string          `json:"token_type"`
	Expires   json.RawMessage `json:"expiry"`
}

// antigravityLogin is Antigravity's stored login record.
type antigravityLogin struct {
	Method  string `json:"auth_method"`
	Unified *bool  `json:"unified"`
	Email   string `json:"id_token_email"`
	Token   struct {
		antigravityAccess
		Refresh string `json:"refresh_token"`
	} `json:"token"`
}

// antigravityCredential also returns the selected login record and the name of
// the native file it was read from, empty for a keyring login.
func antigravityCredential(ctx context.Context, s credentialSource) (Credential, *antigravityLogin, string, Failure) {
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
		raw, fail = readAntigravityKeyring(ctx, runtime.GOOS, s.host.antigravityKeyring)
		if ctx.Err() != nil {
			return Credential{}, nil, "", contextFailure(ctx)
		}
		// One keyring login serves every HOME of this user.
		lockDir = existingDirOrFallback(s.host.osUserHome(), s.home("", ""))
	}
	if fail.Status != "" {
		return Credential{}, nil, "", fail
	}
	var data antigravityLogin
	if fail := decodeMember(raw, &data); fail.Status != "" {
		return Credential{}, nil, "", fail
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
		token: data.Token.Access, expires: jsontime.OptionalTime(data.Token.Expires), refreshable: data.Token.Refresh != "",
		Identity: localIdentity(agentAntigravity, data.Email, ""), UseCredits: useCredits,
		native: native,
	}, &data, name, Failure{}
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

func museCredentialPath(s credentialSource) (string, bool, Failure) {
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
		keychain := s.host.museKeyring != nil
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

// museEndpointTransport returns the custom transport configured beside
// loginFile. A transport can authenticate independently of Muse's login file.
func museEndpointTransport(loginFile string) (json.RawMessage, Failure) {
	var settings struct {
		EndpointTransport json.RawMessage `json:"endpoint_transport"`
	}
	fail := settingsFile(filepath.Join(filepath.Dir(loginFile), "settings.json"), &settings)
	return settings.EndpointTransport, fail
}

// museAccess holds the login fields that an isolated container may receive.
type museAccess struct {
	Access    string          `json:"access_token"`
	Base      string          `json:"api_base_url,omitempty"`
	Mechanism string          `json:"mechanism"`
	Expires   json.RawMessage `json:"expires_at,omitempty"`
	// The pinned Muse CLI rejects a login without this non-secret label.
	ObtainedVia string `json:"obtained_via,omitempty"`
}

// museLogin is Muse's stored login record.
type museLogin struct {
	museAccess
	Key     string `json:"api_key"`
	Refresh string `json:"refresh_token"`
	Storage string `json:"storage"`
	Email   string `json:"user_email"`
}

func readMuseLogin(file string, isolated bool) (museLogin, Failure) {
	raw, fail := credentialFile(file)
	if fail.Status != "" {
		return museLogin{}, fail
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(raw, &record) != nil || record == nil {
		return museLogin{}, invalidCredentials()
	}
	if version := record["schema_version"]; isolated && !rawJSONAbsent(version) {
		var v int
		if json.Unmarshal(version, &v) != nil {
			return museLogin{}, invalidCredentials()
		}
		if v != 0 && v != 1 {
			return museLogin{}, unsupportedAuth(reasonCustomAuth)
		}
	}
	if rawJSONAbsent(record["providers"]) {
		return museLogin{}, missingCredentials()
	}
	var meta museLogin
	fail = decodeMember(record["providers"], &meta, "meta")
	return meta, fail
}

func (meta museLogin) checkSubscription() Failure {
	if meta.Mechanism != "oauth" {
		if meta.Mechanism == ReasonAPIKey || meta.Key != "" {
			return nonSubscription(ReasonAPIKey)
		}
		return missingCredentials()
	}
	if customEndpoint(meta.Base, MuseBase) && customEndpoint(meta.Base, MuseBase+"/v1") {
		return unsupportedAuth(reasonCustomEndpoint)
	}
	return Failure{}
}

func museCredential(s credentialSource) (Credential, Failure) {
	path, allowKeychain, fail := museCredentialPath(s)
	if fail.Status != "" {
		return Credential{}, fail
	}
	meta, fail := readMuseLogin(path, false)
	if fail.Status != "" {
		return Credential{}, fail
	}
	useKeychain := meta.Storage == credentialStoreKeychain
	if useKeychain && !allowKeychain {
		return Credential{}, unsupportedAuth(keyringUnavailable)
	}
	if fail := meta.checkSubscription(); fail.Status != "" {
		return Credential{}, fail
	}
	if !useKeychain && meta.Access == "" {
		return Credential{}, invalidCredentials()
	}
	auth := Credential{Identity: localIdentity(agentMuse, meta.Email, "")}
	xdg := filepath.Dir(filepath.Dir(path))
	// Native Muse calls must neither update the client nor start a sign-in.
	s.env = providerenv.SetUniqueEnv(s.env, "MUSE_NO_AUTO_UPDATE", "1")
	s.env = providerenv.SetUniqueEnv(s.env, "MUSE_LOGIN", "0")
	if useKeychain {
		// Muse owns both token access and renewal for the shared Keychain login.
		auth.native = s.native(s.host.osUserLockDir(), "XDG_CONFIG_HOME", xdg)
		if auth.native == nil {
			return Credential{}, unsupportedAuth(reasonCredentialPath)
		}
		return auth, Failure{}
	}
	auth.native = s.native(filepath.Dir(path), "XDG_CONFIG_HOME", xdg)
	auth.token, auth.refreshable = meta.Access, meta.Refresh != ""
	auth.expires = jsontime.OptionalTime(meta.Expires)
	if auth.expires == nil {
		auth.expires = jwtExpiry(meta.Access)
	}
	return auth, Failure{}
}
