package quota

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
)

const claudeOAuthFixture = `{"claudeAiOauth":{"accessToken":"fixture-token","refreshToken":"fixture-refresh"}}`

func useClaudeManagedSettings(t *testing.T, contents string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "managed-settings.json")
	if contents != "" {
		writeFixture(t, path, contents)
	}
	original := claudeManagedSettingsPath
	claudeManagedSettingsPath = func() string { return path }
	t.Cleanup(func() { claudeManagedSettingsPath = original })
}

func TestQuotaClaudeFileSecureStorage(t *testing.T) {
	absoluteDir := t.TempDir()
	for _, tc := range []struct {
		name, env, settings, managedSettings, wantDir string
		workspaceFallback, symlink                    bool
	}{
		{name: "unset", wantDir: "repo/.claude-config"},
		{name: "empty in environment", env: claudeSecureStorageEnv + "=", wantDir: "user/.claude"},
		{name: "absolute in environment", env: claudeSecureStorageEnv + "=" + absoluteDir + "/.", wantDir: absoluteDir},
		{name: "relative in environment", env: claudeSecureStorageEnv + "=./credentials", wantDir: "repo/workspace/credentials"},
		{name: "empty in user settings", env: claudeSecureStorageEnv + "=./other-credentials", settings: `{"env":{"CLAUDE_SECURESTORAGE_CONFIG_DIR":""}}`, wantDir: "user/.claude"},
		{name: "tilde in user settings is literal", settings: `{"env":{"CLAUDE_SECURESTORAGE_CONFIG_DIR":"~/shared-credentials"}}`, wantDir: "repo/workspace/~/shared-credentials"},
		{name: "relative without work dir", env: claudeSecureStorageEnv + "=credentials", wantDir: "repo/workspace/credentials", workspaceFallback: true},
		{name: "relative with symlink and parent traversal", env: claudeSecureStorageEnv + "=link/../credentials", wantDir: "repo/workspace/credentials", symlink: true},
		{name: "decomposed Unicode selector", env: claudeSecureStorageEnv + "=cafe\u0301", wantDir: "repo/workspace/café"},
		{
			name: "managed selector overrides user settings", settings: `{"env":{"CLAUDE_SECURESTORAGE_CONFIG_DIR":"./user-store"}}`,
			managedSettings: `{"env":{"CLAUDE_SECURESTORAGE_CONFIG_DIR":"./managed-store"}}`, wantDir: "repo/workspace/managed-store",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useClaudeManagedSettings(t, tc.managedSettings)
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root, userHome := filepath.Join(base, "repo"), filepath.Join(base, "user")
			configDir := filepath.Join(root, ".claude-config")
			workspace := filepath.Join(root, "workspace")
			s := credentialSource{root: root, workDir: workspace, env: []string{
				"HOME=" + userHome, "CLAUDE_CONFIG_DIR=" + configDir,
			}}
			if tc.workspaceFallback {
				s.workspaceRoot, s.workDir = workspace, ""
			}
			if tc.env != "" {
				s.env = append(s.env, tc.env)
			}
			if tc.settings != "" {
				writeFixture(t, filepath.Join(configDir, "settings.json"), tc.settings)
			}
			wantDir := tc.wantDir
			if !filepath.IsAbs(wantDir) {
				wantDir = filepath.Join(base, wantDir)
			}
			writeFixture(t, filepath.Join(wantDir, claudeCredentials), claudeOAuthFixture)
			if tc.symlink {
				target := filepath.Join(base, "outside", "nested")
				require.NoError(t, os.MkdirAll(target, 0o700))
				require.NoError(t, os.Symlink(target, filepath.Join(workspace, "link")))
			}

			auth, fail := claudeCredentialFrom(t.Context(), s, nil)
			require.Empty(t, fail.status, "failure: %+v", fail)
			assert.Equal(t, fakeToken, auth.token)
			require.NotNil(t, auth.native)
			assert.Equal(t, wantDir, auth.native.lockDir)
			assert.Equal(t, workspace, auth.native.dir)
		})
	}
}

func TestQuotaClaudeFileSecureStorageIgnoresProjectSelectors(t *testing.T) {
	useClaudeManagedSettings(t, "")
	for _, tc := range []struct {
		name         string
		userSelector bool
	}{
		{name: "with user selector", userSelector: true},
		{name: "without user or environment selector"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workDir := filepath.Join(root, "subdir")
			configDir := filepath.Join(root, ".claude-config")
			home := filepath.Join(root, "user")
			store := configDir
			if tc.userSelector {
				store = t.TempDir()
				writeFixture(t, filepath.Join(configDir, "settings.json"), fmt.Sprintf(`{"env":{"%s":%q}}`, claudeSecureStorageEnv, store))
			}
			writeFixture(t, filepath.Join(store, claudeCredentials), claudeOAuthFixture)
			for _, dir := range []string{root, workDir} {
				for _, filename := range []string{"settings.json", "settings.local.json"} {
					writeFixture(t, filepath.Join(dir, ".claude", filename), fmt.Sprintf(`{"env":{"%s":"./repo-store"}}`, claudeSecureStorageEnv))
				}
			}
			s := credentialSource{root: root, workDir: workDir,
				env:    []string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + configDir},
				config: map[string]any{"env": map[string]any{claudeSecureStorageEnv: "./projected-store"}},
			}
			var keychainService string
			read := func(_ context.Context, service, _ string) ([]byte, failure) {
				keychainService = service
				return nil, missingCredentials()
			}
			auth, fail := claudeCredentialFrom(t.Context(), s, read)
			require.Empty(t, fail.status, "failure: %+v", fail)
			assert.Equal(t, fakeToken, auth.token)
			digest := sha256.Sum256([]byte(store))
			assert.Equal(t, fmt.Sprintf("Claude Code-credentials-%x", digest[:4]), keychainService)
			require.NotNil(t, auth.native)
			assert.Equal(t, store, auth.native.lockDir)
			_, hasSelector := clients.GetEnv(auth.native.env, claudeSecureStorageEnv)
			assert.Equal(t, tc.userSelector, hasSelector)
			launchHome, _ := clients.GetEnv(auth.native.env, "HOME")
			assert.Equal(t, home, launchHome)
		})
	}
}

func TestQuotaClaudeEmptySecureStorageUsesStartupHome(t *testing.T) {
	useClaudeManagedSettings(t, "")
	root, home, otherHome := t.TempDir(), t.TempDir(), t.TempDir()
	configDir := filepath.Join(root, ".claude-config")
	store := filepath.Join(home, ".claude")
	writeFixture(t, filepath.Join(store, claudeCredentials), claudeOAuthFixture)
	writeFixture(t, filepath.Join(configDir, "settings.json"), fmt.Sprintf(`{"env":{"%s":"","HOME":%q}}`, claudeSecureStorageEnv, otherHome))
	s := credentialSource{root: root, workDir: root, env: []string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + configDir}}
	auth, fail := claudeCredentialFrom(t.Context(), s, nil)
	require.Empty(t, fail.status, "failure: %+v", fail)
	assert.Equal(t, fakeToken, auth.token)
	require.NotNil(t, auth.native)
	assert.Equal(t, store, auth.native.lockDir)
	launchHome, _ := clients.GetEnv(auth.native.env, "HOME")
	assert.Equal(t, home, launchHome)
}

func TestQuotaClaudeKeychainMissUsesFileSecureStorage(t *testing.T) {
	useClaudeManagedSettings(t, "")
	home, store := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(store, claudeCredentials), claudeOAuthFixture)
	s := credentialSource{root: home, env: []string{"HOME=" + home, claudeSecureStorageEnv + "=" + store}}
	read := func(context.Context, string, string) ([]byte, failure) {
		return nil, missingCredentials()
	}
	auth, fail := claudeCredentialFrom(t.Context(), s, read)
	require.Empty(t, fail.status, "failure: %+v", fail)
	assert.Equal(t, fakeToken, auth.token)
	require.NotNil(t, auth.native)
	assert.Equal(t, store, auth.native.lockDir)
}

func TestLoginFileMissingDefersWithoutClaudeCredentialDirectory(t *testing.T) {
	useClaudeManagedSettings(t, "")
	t.Setenv("HOME", "")
	dir := t.TempDir()
	env := []string{"CLAUDE_CONFIG_DIR=" + dir, "CLAUDE_SECURESTORAGE_CONFIG_DIR="}
	assert.False(t, LoginFileMissing(agentClaude, &config.ProjectConfig{Root: dir}, dir, env),
		"an unresolved credential directory must defer to the provider")
}

func TestQuotaClaudeEndedLoginWithUnreadableKeychain(t *testing.T) {
	useClaudeManagedSettings(t, "")
	loginExpired := failure{status: statusLoginExpired, reason: reasonExpiredCredentials, reauth: ptr(true)}
	for _, tc := range []struct {
		name, file string
		keychain   failure
		want       failure
	}{
		{name: "time limit with empty tokens", keychain: unsupportedAuth(keyringUnavailable),
			file: `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"loginEnded":"time_limit"}}`, want: loginExpired},
		{name: "time limit with leftover token", keychain: missingCredentials(),
			file: `{"claudeAiOauth":{"accessToken":"old","refreshToken":"old","loginEnded":"time_limit"}}`, want: loginExpired},
		{name: "cleared tokens", keychain: unsupportedAuth(keyringUnavailable),
			file: `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`, want: missingCredentials()},
		// Keychain may still hold a healthy login, so absence of a file proves nothing.
		{name: "no file", keychain: unsupportedAuth(keyringUnavailable), want: unsupportedAuth(keyringUnavailable)},
		{name: "healthy file", keychain: unsupportedAuth(keyringUnavailable), file: claudeOAuthFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.file != "" {
				writeFixture(t, filepath.Join(home, ".claude", claudeCredentials), tc.file)
			}
			read := func(context.Context, string, string) ([]byte, failure) { return nil, tc.keychain }
			auth, fail := claudeCredentialFrom(t.Context(), credentialSource{root: home, env: []string{"HOME=" + home}}, read)
			assert.Equal(t, tc.want, fail)
			if tc.want.status == "" {
				assert.Equal(t, fakeToken, auth.token)
			}
		})
	}
}
