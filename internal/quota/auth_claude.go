package quota

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/conn-castle/agent-layer/internal/clients"
)

const (
	claudeSecureStorageEnv = "CLAUDE_SECURESTORAGE_CONFIG_DIR"
	claudeProfileScope     = "user:profile"   // Reading subscription usage.
	claudeInferenceScope   = "user:inference" // Running a session.
)

var claudeManagedSettingsPath = func() string {
	switch runtime.GOOS {
	case platformDarwin:
		return "/Library/Application Support/ClaudeCode/managed-settings.json"
	case "linux":
		return "/etc/claude-code/managed-settings.json"
	default:
		return ""
	}
}

func claudeCredential(ctx context.Context, s credentialSource) (credential, failure) {
	return claudeCredentialFrom(ctx, s, claudeKeyringRead())
}

var claudeKeyringRead = macOSKeyring

// claudeCredentialFrom loads Claude credentials for s. A nil read indicates
// platform Keychain storage is unavailable (non-Darwin).
func claudeCredentialFrom(ctx context.Context, s credentialSource, read keyringReader) (credential, failure) {
	if s.file != "" {
		return claudeFileCredential(s.file)
	}
	auth, raw, fail := claudeStoredCredential(ctx, s, read)
	if fail.status != "" || auth.token != "" {
		return auth, fail
	}
	parsed, fail := parseClaudeCredential(raw, claudeProfileScope)
	parsed.native = auth.native
	return parsed, fail
}

// claudeStoredCredential returns the selected Claude login record unparsed with
// its renewal settings, or the token CLAUDE_CODE_OAUTH_TOKEN supplies in its place.
func claudeStoredCredential(ctx context.Context, s credentialSource, read keyringReader) (credential, []byte, failure) {
	home := s.home(claudeConfigEnv, ".claude")
	if home == "" {
		return credential{}, nil, unsupportedAuth(reasonCredentialPath)
	}
	env, settings, failed := claudeLaunchSettings(s, home, false)
	if failed.status != "" {
		return credential{}, nil, failed
	}
	nativeConfigDir := s.value(claudeConfigEnv)
	token, failed := claudeValidateSettings(s, home, nativeConfigDir, env, settings)
	if failed.status != "" {
		return credential{}, nil, failed
	}
	if token != "" {
		return credential{token: token, expires: jwtExpiry(token), renewalUnknown: true}, nil, failure{}
	}
	canRenew := claudeDiskSettingsAllowRenewal(s, home, nativeConfigDir, env)
	launch := s
	launch.env = env
	secureDir, override := clients.GetEnv(env, claudeSecureStorageEnv)
	var keychainFailure failure
	if read != nil {
		service := "Claude Code-credentials"
		selected := secureDir
		if !override {
			selected = nativeConfigDir
		}
		if selected != "" {
			sum := sha256.Sum256([]byte(selected))
			service += fmt.Sprintf("-%x", sum[:4])
		}
		raw, fail := read(ctx, service, "")
		if ctx.Err() != nil {
			return credential{}, nil, contextFailure(ctx)
		}
		if fail.status == "" {
			var auth credential
			if canRenew {
				// Keychain service names hash only four SHA-256 bytes of the raw
				// selector string, so serialize all macOS Keychain renewals on one
				// stable per-OS-user lock directory independent of request HOME.
				auth.native = launch.native(osUserLockDir(), "", "")
			}
			return auth, raw, failure{}
		}
		if !s.searches(1) {
			return credential{}, nil, fail
		}
		keychainFailure = fail
	}
	credentialDir := home
	if override {
		credentialDir = claudeSecureStorageDir(s, secureDir)
		if credentialDir == "" {
			return credential{}, nil, unsupportedAuth(reasonCredentialPath)
		}
	}
	var auth credential
	if read != nil {
		auth.fallback = 1
	}
	raw, fail := credentialFile(filepath.Join(credentialDir, claudeCredentials))
	if fail.reason == reasonMissingCredential && keychainFailure.status != "" {
		return credential{}, nil, keychainFailure
	}
	if canRenew && (keychainFailure.status == "" || keychainFailure.reason == reasonMissingCredential) {
		if override && secureDir == "" {
			// Claude takes its default credential home from HOME at startup.
			launch.env = clients.SetUniqueEnv(launch.env, "HOME", filepath.Dir(credentialDir))
		}
		auth.native = launch.native(credentialDir, "", "")
	}
	return auth, raw, fail
}

func claudeSecureStorageDir(s credentialSource, path string) string {
	if path == "" {
		return s.home("", ".claude")
	}
	path = norm.NFC.String(path)
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	// Claude cleans the selector lexically before the filesystem follows symlinks.
	return filepath.Join(clients.ResolvePath(s.nativeWorkDir()), path)
}

func claudeValidateSettings(s credentialSource, home, nativeConfigDir string, env []string, settings map[string]any) (string, failure) {
	s.env = env
	if s.enabledFlag("CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY") ||
		s.has("CLAUDE_CODE_CUSTOM_OAUTH_URL") ||
		customEndpoint(s.value("ANTHROPIC_BASE_URL"), "https://api.anthropic.com") {
		return "", unsupportedAuth(reasonCustomEndpoint)
	}
	if s.has("ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN") {
		return "", nonSubscription("api_key_or_gateway_token")
	}
	if s.has("CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR") || setting(settings, "apiKeyHelper") != "" {
		return "", unsupportedAuth(reasonCustomAuth)
	}
	if token := s.value("CLAUDE_CODE_OAUTH_TOKEN"); token != "" {
		return token, failure{}
	}
	if s.has("CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR", "ANTHROPIC_PROFILE", "ANTHROPIC_FEDERATION_RULE_ID") ||
		setting(settings, "forceLoginGatewayUrl") != "" || setting(settings, "forceLoginMethod") == "gateway" {
		return "", unsupportedAuth(reasonCustomAuth)
	}
	// Claude discovers its configuration home before loading its settings.
	// A settings-level home override makes a file-backed login ambiguous.
	if nativeConfigDir != s.value(claudeConfigEnv) || !clients.SamePath(home, s.home(claudeConfigEnv, ".claude")) {
		return "", unsupportedAuth(reasonCustomAuth)
	}
	return "", failure{}
}

func claudeDiskSettingsAllowRenewal(s credentialSource, home, nativeConfigDir string, projectedEnv []string) bool {
	diskEnv, diskSettings, failed := claudeLaunchSettings(s, home, true)
	if failed.status != "" {
		return false
	}
	diskToken, failed := claudeValidateSettings(s, home, nativeConfigDir, diskEnv, diskSettings)
	if failed.status != "" || diskToken != "" {
		return false
	}
	projSecure, projHas := clients.GetEnv(projectedEnv, claudeSecureStorageEnv)
	diskSecure, diskHas := clients.GetEnv(diskEnv, claudeSecureStorageEnv)
	return projHas == diskHas && projSecure == diskSecure
}

func claudeLaunchSettings(s credentialSource, home string, useDiskProject bool) ([]string, map[string]any, failure) {
	var settings map[string]any
	if fail := settingsFile(filepath.Join(home, "settings.json"), &settings); fail.status != "" {
		return nil, nil, fail
	}
	// Claude only applies this selector from user and managed settings.
	secureDir, hasSecureDir := table(settings, "env")[claudeSecureStorageEnv].(string)
	workspaceRoot := textFrom(s.workspaceRoot, s.root)
	project := filepath.Join(workspaceRoot, ".claude")
	workspace := filepath.Join(s.nativeWorkDir(), ".claude")
	if useDiskProject {
		var layer map[string]any
		if fail := settingsFile(filepath.Join(project, "settings.json"), &layer); fail.status != "" {
			return nil, nil, fail
		}
		settings = mergeSettings(settings, layer)
	} else {
		// Dispatch regenerates <root>/.claude/settings.json from project config,
		// so resolve that layer from the current config rather than a stale file.
		settings = mergeSettings(settings, s.config)
	}
	var paths []string
	if workspace != project {
		paths = append(paths, filepath.Join(workspace, "settings.json"))
	}
	paths = append(paths, filepath.Join(project, "settings.local.json"))
	if workspace != project {
		paths = append(paths, filepath.Join(workspace, "settings.local.json"))
	}
	for _, path := range paths {
		var layer map[string]any
		if fail := settingsFile(path, &layer); fail.status != "" {
			return nil, nil, fail
		}
		settings = mergeSettings(settings, layer)
	}
	if managedPath := claudeManagedSettingsPath(); managedPath != "" {
		var managed map[string]any
		if fail := settingsFile(managedPath, &managed); fail.status != "" {
			return nil, nil, fail
		}
		if value, ok := table(managed, "env")[claudeSecureStorageEnv].(string); ok {
			secureDir, hasSecureDir = value, true
		}
		settings = mergeSettings(settings, managed)
	}
	env := s.env
	for key, raw := range table(settings, "env") {
		if value, ok := raw.(string); ok && key != claudeSecureStorageEnv {
			env = clients.SetUniqueEnv(env, key, value)
		}
	}
	if hasSecureDir {
		env = clients.SetUniqueEnv(env, claudeSecureStorageEnv, secureDir)
	}
	return env, settings, failure{}
}

func claudeFileCredential(path string) (credential, failure) {
	raw, fail := credentialFile(path)
	if fail.status != "" {
		return credential{}, fail
	}
	return parseClaudeCredential(raw, claudeProfileScope)
}

// parseClaudeCredential reads a stored login that must grant scope if it lists any.
func parseClaudeCredential(raw []byte, scope string) (credential, failure) {
	var data struct {
		OAuth struct {
			Access         string          `json:"accessToken"`
			Refresh        string          `json:"refreshToken"`
			Expires        json.RawMessage `json:"expiresAt"`
			RefreshExpires json.RawMessage `json:"refreshTokenExpiresAt"`
			Scopes         []string        `json:"scopes"`
			Tier           string          `json:"subscriptionType"`
			Account        string          `json:"accountUuid"`
			Organization   string          `json:"organizationUuid"`
			LoginEnded     string          `json:"loginEnded"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return credential{}, invalidCredentials()
	}
	oauth := data.OAuth
	expires, ok := claudeTime(oauth.Expires)
	if !ok {
		return credential{}, invalidCredentials()
	}
	// An unreadable renewal limit counts as unrecorded. The access token does not depend on it.
	refreshExpires, _ := claudeTime(oauth.RefreshExpires)
	if oauth.LoginEnded != "" {
		// Claude records why a login can no longer be renewed (e.g. "time_limit").
		// Keep the renewal limit, which outlives the cleared tokens, for reporting.
		ended := credential{refreshable: true, refreshExpires: refreshExpires}
		return ended, failure{status: statusLoginExpired, reason: reasonExpiredCredentials, reauth: ptr(true)}
	}
	if oauth.Access == "" {
		return credential{}, missingCredentials()
	}
	if len(oauth.Scopes) > 0 && !slices.Contains(oauth.Scopes, scope) {
		return credential{}, unsupportedAuth("oauth_scope_unavailable")
	}
	return credential{
		token: oauth.Access, account: oauth.Account, expires: expires, refreshable: oauth.Refresh != "",
		refreshExpires: refreshExpires,
		identity:       subscription(agentClaude, claudePrincipal(oauth.Organization, oauth.Account), oauth.Tier, false),
	}, failure{}
}

// claudeTime reads a Claude timestamp: epoch milliseconds or an RFC 3339 string.
// It reports false for a value that is neither, and nil for an unset time.
func claudeTime(raw json.RawMessage) (*time.Time, bool) {
	var epoch int64
	if rawJSONAbsent(raw) || json.Unmarshal(raw, &epoch) == nil {
		return millis(epoch), true
	}
	at := optionalTime(raw)
	return at, at != nil
}

var osUserHome = func() string {
	if current, err := user.Current(); err == nil {
		return current.HomeDir
	}
	return ""
}

func osUserLockDir() string {
	return existingDirOrFallback(osUserHome(), "")
}

func claudePrincipal(org, account string) string {
	if org == "" || account == "" {
		return ""
	}
	return org + "/" + account
}
