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

	"github.com/conn-castle/agent-layer/internal/jsontime"
	"github.com/conn-castle/agent-layer/internal/providerenv"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

const claudeSecureStorageEnv = "CLAUDE_SECURESTORAGE_CONFIG_DIR"

func claudeManagedSettingsPath() string {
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
	auth, raw, fail := claudeStoredCredential(ctx, s)
	if fail.Status != "" || auth.token != "" {
		return auth, fail
	}
	parsed, fail := parseClaudeCredential(raw)
	parsed.native = auth.native
	return parsed, fail
}

// claudeStoredCredential returns the selected Claude login record unparsed with
// its renewal settings, or the token CLAUDE_CODE_OAUTH_TOKEN supplies in its place.
func claudeStoredCredential(ctx context.Context, s credentialSource) (Credential, []byte, Failure) {
	if s.file != "" {
		raw, fail := credentialFile(s.file)
		return Credential{}, raw, fail
	}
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
	secureDir, override := providerenv.GetEnv(env, claudeSecureStorageEnv)
	var keychainFailure Failure
	if read := s.host.claudeKeyring; read != nil {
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
				auth.native = launch.native(s.host.osUserLockDir(), "", "")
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
			launch.env = providerenv.SetUniqueEnv(launch.env, "HOME", filepath.Dir(credentialDir))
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
	return filepath.Join(providerhome.ResolvePath(s.nativeWorkDir()), path)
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
	if nativeConfigDir != s.value(claudeConfigEnv) || !providerhome.SamePath(home, s.home(claudeConfigEnv, ".claude")) {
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
	projSecure, projHas := providerenv.GetEnv(projectedEnv, claudeSecureStorageEnv)
	diskSecure, diskHas := providerenv.GetEnv(diskEnv, claudeSecureStorageEnv)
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
	if managedPath := s.host.claudeManagedSettings; managedPath != "" {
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
			env = providerenv.SetUniqueEnv(env, key, value)
		}
	}
	if hasSecureDir {
		env = providerenv.SetUniqueEnv(env, claudeSecureStorageEnv, secureDir)
	}
	return env, settings, Failure{}
}

// claudeAccess holds the login fields that an isolated container may receive.
type claudeAccess struct {
	Access        string          `json:"accessToken"`
	Expires       json.RawMessage `json:"expiresAt"`
	Scopes        []string        `json:"scopes,omitempty"`
	Tier          string          `json:"subscriptionType,omitempty"`
	RateLimitTier string          `json:"rateLimitTier,omitempty"`
}

// claudeLogin is Claude's stored login record.
type claudeLogin struct {
	claudeAccess
	Refresh        string `json:"refreshToken"`
	RefreshExpires int64  `json:"refreshTokenExpiresAt"`
	Account        string `json:"accountUuid"`
	Organization   string `json:"organizationUuid"`
	LoginEnded     string `json:"loginEnded"`
}

func parseClaudeLogin(raw []byte) (claudeLogin, Failure) {
	var login claudeLogin
	fail := decodeMember(raw, &login, "claudeAiOauth")
	return login, fail
}

func parseClaudeCredential(raw []byte) (Credential, Failure) {
	oauth, fail := parseClaudeLogin(raw)
	if fail.Status != "" {
		return Credential{}, fail
	}
	if oauth.LoginEnded != "" {
		// Claude records why a login can no longer be renewed (e.g. "time_limit").
		// Keep the renewal limit, which outlives the cleared tokens, for reporting.
		ended := Credential{refreshable: true, refreshExpires: jsontime.UnixMillis(oauth.RefreshExpires)}
		return ended, Failure{Status: StatusLoginExpired, Reason: ReasonExpiredCredentials, Reauth: ptr(true)}
	}
	if oauth.Access == "" {
		return Credential{}, missingCredentials()
	}
	return Credential{
		token: oauth.Access, Account: oauth.Account, expires: jsontime.OptionalTime(oauth.Expires), refreshable: oauth.Refresh != "",
		refreshExpires: jsontime.UnixMillis(oauth.RefreshExpires),
		Identity:       localIdentity(agentClaude, ClaudePrincipal(oauth.Organization, oauth.Account), oauth.Tier),
		NoQuotaScope:   len(oauth.Scopes) > 0 && !slices.Contains(oauth.Scopes, "user:profile"),
	}, Failure{}
}

func osUserHome() string {
	if current, err := user.Current(); err == nil {
		return current.HomeDir
	}
	return ""
}

func (h credentialHost) osUserLockDir() string {
	return existingDirOrFallback(h.osUserHome(), "")
}

// ClaudePrincipal identifies the same account in login metadata and provider responses.
func ClaudePrincipal(org, account string) string {
	if org == "" || account == "" {
		return ""
	}
	return org + "/" + account
}
