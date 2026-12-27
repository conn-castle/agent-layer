package providerauth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"

	"golang.org/x/text/unicode/norm"

	"github.com/conn-castle/agent-layer/internal/clients"
)

const claudeSecureStorageEnv = "CLAUDE_SECURESTORAGE_CONFIG_DIR"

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

func claudeCredential(ctx context.Context, s credentialSource) (Credential, Failure) {
	return claudeCredentialFrom(ctx, s, claudeKeyringRead())
}

var claudeKeyringRead = macOSKeyring

// claudeCredentialFrom loads Claude credentials for s. A nil read indicates
// platform Keychain storage is unavailable (non-Darwin).
func claudeCredentialFrom(ctx context.Context, s credentialSource, read keyringReader) (Credential, Failure) {
	if s.file != "" {
		return claudeFileCredential(s.file)
	}
	auth, raw, fail := claudeStoredCredential(ctx, s, read)
	if fail.Status != "" || auth.token != "" {
		return auth, fail
	}
	parsed, fail := parseClaudeCredential(raw)
	parsed.native = auth.native
	return parsed, fail
}

// claudeStoredCredential returns the selected Claude login record unparsed with
// its renewal settings, or the token CLAUDE_CODE_OAUTH_TOKEN supplies in its place.
func claudeStoredCredential(ctx context.Context, s credentialSource, read keyringReader) (Credential, []byte, Failure) {
	home := s.home(claudeConfigEnv, ".claude")
	if home == "" {
		return Credential{}, nil, unsupportedAuth(reasonCredentialPath)
	}
	env, settings, failed := claudeLaunchSettings(s, home, false)
	if failed.Status != "" {
		return Credential{}, nil, failed
	}
	nativeConfigDir := s.value(claudeConfigEnv)
	token, failed := claudeValidateSettings(s, home, nativeConfigDir, env, settings)
	if failed.Status != "" {
		return Credential{}, nil, failed
	}
	if token != "" {
		return Credential{token: token, expires: jwtExpiry(token), renewalUnknown: true}, nil, Failure{}
	}
	canRenew := claudeDiskSettingsAllowRenewal(s, home, nativeConfigDir, env)
	launch := s
	launch.env = env
	secureDir, override := clients.GetEnv(env, claudeSecureStorageEnv)
	var keychainFailure Failure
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
			return Credential{}, nil, contextFailure(ctx)
		}
		if fail.Status == "" {
			var auth Credential
			if canRenew {
				// Keychain service names hash only four SHA-256 bytes of the raw
				// selector string, so serialize all macOS Keychain renewals on one
				// stable per-OS-user lock directory independent of request HOME.
				auth.native = launch.native(osUserLockDir(), "", "")
			}
			return auth, raw, Failure{}
		}
		keychainFailure = fail
	}
	credentialDir := home
	if override {
		credentialDir = claudeSecureStorageDir(s, secureDir)
		if credentialDir == "" {
			return Credential{}, nil, unsupportedAuth(reasonCredentialPath)
		}
	}
	var auth Credential
	raw, fail := credentialFile(filepath.Join(credentialDir, claudeCredentials))
	if fail.Reason == reasonMissingCredential && keychainFailure.Status != "" {
		return Credential{}, nil, keychainFailure
	}
	if canRenew && (keychainFailure.Status == "" || keychainFailure.Reason == reasonMissingCredential) {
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

func claudeValidateSettings(s credentialSource, home, nativeConfigDir string, env []string, settings map[string]any) (string, Failure) {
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
		return token, Failure{}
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
	return "", Failure{}
}

func claudeDiskSettingsAllowRenewal(s credentialSource, home, nativeConfigDir string, projectedEnv []string) bool {
	diskEnv, diskSettings, failed := claudeLaunchSettings(s, home, true)
	if failed.Status != "" {
		return false
	}
	diskToken, failed := claudeValidateSettings(s, home, nativeConfigDir, diskEnv, diskSettings)
	if failed.Status != "" || diskToken != "" {
		return false
	}
	projSecure, projHas := clients.GetEnv(projectedEnv, claudeSecureStorageEnv)
	diskSecure, diskHas := clients.GetEnv(diskEnv, claudeSecureStorageEnv)
	return projHas == diskHas && projSecure == diskSecure
}

func claudeLaunchSettings(s credentialSource, home string, useDiskProject bool) ([]string, map[string]any, Failure) {
	var settings map[string]any
	if fail := settingsFile(filepath.Join(home, "settings.json"), &settings); fail.Status != "" {
		return nil, nil, fail
	}
	// Claude only applies this selector from user and managed settings.
	secureDir, hasSecureDir := table(settings, "env")[claudeSecureStorageEnv].(string)
	workspaceRoot := textFrom(s.workspaceRoot, s.root)
	project := filepath.Join(workspaceRoot, ".claude")
	workspace := filepath.Join(s.nativeWorkDir(), ".claude")
	if useDiskProject {
		var layer map[string]any
		if fail := settingsFile(filepath.Join(project, "settings.json"), &layer); fail.Status != "" {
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
		if fail := settingsFile(path, &layer); fail.Status != "" {
			return nil, nil, fail
		}
		settings = mergeSettings(settings, layer)
	}
	if managedPath := claudeManagedSettingsPath(); managedPath != "" {
		var managed map[string]any
		if fail := settingsFile(managedPath, &managed); fail.Status != "" {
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
	return env, settings, Failure{}
}

func claudeFileCredential(path string) (Credential, Failure) {
	raw, fail := credentialFile(path)
	if fail.Status != "" {
		return Credential{}, fail
	}
	return parseClaudeCredential(raw)
}

func parseClaudeCredential(raw []byte) (Credential, Failure) {
	var data struct {
		OAuth struct {
			Access         string          `json:"accessToken"`
			Refresh        string          `json:"refreshToken"`
			Expires        json.RawMessage `json:"expiresAt"`
			RefreshExpires int64           `json:"refreshTokenExpiresAt"`
			Scopes         []string        `json:"scopes"`
			Tier           string          `json:"subscriptionType"`
			Account        string          `json:"accountUuid"`
			Organization   string          `json:"organizationUuid"`
			LoginEnded     string          `json:"loginEnded"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return Credential{}, invalidCredentials()
	}
	oauth := data.OAuth
	if oauth.LoginEnded != "" {
		// Claude records why a login can no longer be renewed (e.g. "time_limit").
		// Keep the renewal limit, which outlives the cleared tokens, for reporting.
		ended := Credential{refreshable: true, refreshExpires: clients.UnixMillis(oauth.RefreshExpires)}
		return ended, Failure{Status: StatusLoginExpired, Reason: ReasonExpiredCredentials, Reauth: ptr(true)}
	}
	if oauth.Access == "" {
		return Credential{}, missingCredentials()
	}
	return Credential{
		token: oauth.Access, Account: oauth.Account, expires: clients.OptionalTime(oauth.Expires), refreshable: oauth.Refresh != "",
		refreshExpires: clients.UnixMillis(oauth.RefreshExpires),
		Identity:       localIdentity(agentClaude, ClaudePrincipal(oauth.Organization, oauth.Account), oauth.Tier),
		NoQuotaScope:   len(oauth.Scopes) > 0 && !slices.Contains(oauth.Scopes, "user:profile"),
	}, Failure{}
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

// ClaudePrincipal identifies the same account in login metadata and provider responses.
func ClaudePrincipal(org, account string) string {
	if org == "" || account == "" {
		return ""
	}
	return org + "/" + account
}
