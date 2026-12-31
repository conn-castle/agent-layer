package providerauth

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
			host := testCredentialHost(t, nil)
			if tc.managedSettings != "" {
				writeFixture(t, host.claudeManagedSettings, tc.managedSettings)
			}
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root, userHome := filepath.Join(base, "repo"), filepath.Join(base, "user")
			configDir := filepath.Join(root, ".claude-config")
			workspace := filepath.Join(root, "workspace")
			s := credentialSource{host: host, root: root, workDir: workspace, env: []string{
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

			auth, fail := claudeCredential(t.Context(), s)
			require.Empty(t, fail.Status, "failure: %+v", fail)
			assert.Equal(t, fakeToken, auth.token)
			require.NotNil(t, auth.native)
			assert.Equal(t, wantDir, auth.native.lockDir)
			assert.Equal(t, workspace, auth.native.dir)
		})
	}
}

func TestQuotaClaudeFileSecureStorageIgnoresProjectSelectors(t *testing.T) {
	host := testCredentialHost(t, nil)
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
			s := credentialSource{host: host, root: root, workDir: workDir,
				env:    []string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + configDir},
				config: map[string]any{"env": map[string]any{claudeSecureStorageEnv: "./projected-store"}},
			}
			var keychainService string
			s.host.claudeKeyring = func(_ context.Context, service, _ string) ([]byte, Failure) {
				keychainService = service
				return nil, missingCredentials()
			}
			auth, fail := claudeCredential(t.Context(), s)
			require.Empty(t, fail.Status, "failure: %+v", fail)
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
	host := testCredentialHost(t, nil)
	root, home, otherHome := t.TempDir(), t.TempDir(), t.TempDir()
	configDir := filepath.Join(root, ".claude-config")
	store := filepath.Join(home, ".claude")
	writeFixture(t, filepath.Join(store, claudeCredentials), claudeOAuthFixture)
	writeFixture(t, filepath.Join(configDir, "settings.json"), fmt.Sprintf(`{"env":{"%s":"","HOME":%q}}`, claudeSecureStorageEnv, otherHome))
	s := credentialSource{host: host, root: root, workDir: root, env: []string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + configDir}}
	auth, fail := claudeCredential(t.Context(), s)
	require.Empty(t, fail.Status, "failure: %+v", fail)
	assert.Equal(t, fakeToken, auth.token)
	require.NotNil(t, auth.native)
	assert.Equal(t, store, auth.native.lockDir)
	launchHome, _ := clients.GetEnv(auth.native.env, "HOME")
	assert.Equal(t, home, launchHome)
}

func TestQuotaClaudeKeychainMissUsesFileSecureStorage(t *testing.T) {
	host := testCredentialHost(t, missingKeyring)
	home, store := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(store, claudeCredentials), claudeOAuthFixture)
	s := credentialSource{host: host, root: home, env: []string{"HOME=" + home, claudeSecureStorageEnv + "=" + store}}

	auth, fail := claudeCredential(t.Context(), s)
	require.Empty(t, fail.Status, "failure: %+v", fail)
	assert.Equal(t, fakeToken, auth.token)
	require.NotNil(t, auth.native)
	assert.Equal(t, store, auth.native.lockDir)
}

func TestLoginFileMissingDefersWithoutClaudeCredentialDirectory(t *testing.T) {
	host := testCredentialHost(t, nil)
	t.Setenv("HOME", "")
	dir := t.TempDir()
	env := []string{"CLAUDE_CONFIG_DIR=" + dir, "CLAUDE_SECURESTORAGE_CONFIG_DIR="}
	assert.False(t, host.loginFileMissing(agentClaude, nil, dir, env),
		"a nil project must defer to the provider")
	assert.False(t, host.loginFileMissing(agentClaude, &config.ProjectConfig{Root: dir}, dir, env),
		"an unresolved credential directory must defer to the provider")
	project := &config.ProjectConfig{Root: dir}
	project.Config.Agents.Claude.AuthMethod = ptr("api_key")
	project.Config.Agents.Codex.AuthMethod = ptr("api_key")
	project.Config.Agents.Muse.AuthMethod = ptr("api_key")
	for _, agent := range []string{agentClaude, agentCodex, agentMuse} {
		assert.False(t, host.loginFileMissing(agent, project, dir, []string{"HOME=" + dir}), "%s uses an API key", agent)
	}
}

func TestQuotaClaudeEndedLoginWithUnreadableKeychain(t *testing.T) {
	loginExpired := Failure{Status: StatusLoginExpired, Reason: ReasonExpiredCredentials, Reauth: ptr(true)}
	for _, tc := range []struct {
		name, file string
		keychain   Failure
		want       Failure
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
			read := func(context.Context, string, string) ([]byte, Failure) { return nil, tc.keychain }
			auth, fail := claudeCredential(t.Context(), credentialSource{host: testCredentialHost(t, read), root: home, env: []string{"HOME=" + home}})
			assert.Equal(t, tc.want, fail)
			if tc.want.Status == "" {
				assert.Equal(t, fakeToken, auth.token)
			}
		})
	}
}

func TestClaudeSubdirectoryUsesProjectSettings(t *testing.T) {
	host := testCredentialHost(t, nil)
	root, home := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(home, claudeCredentials), `{"claudeAiOauth":{"accessToken":"fixture-token"}}`)
	req := Request{
		Agent:   agentClaude,
		Project: &config.ProjectConfig{Root: root},
		WorkDir: filepath.Join(root, "subdir"),
		Env:     []string{claudeConfigEnv + "=" + home},
	}
	// Stale generated <root>/.claude/settings.json must be ignored for read-only
	// inspection when removed from config, but must disable native renewal.
	writeFixture(t, filepath.Join(root, ".claude", "settings.json"), `{"env":{"ANTHROPIC_API_KEY":"stale-api"}}`)
	auth, fail := host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Nil(t, auth.native)

	// Removing stale settings restores native renewal.
	require.NoError(t, os.Remove(filepath.Join(root, ".claude", "settings.json")))
	auth, fail = host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.NotNil(t, auth.native)

	req.Project.Config.Agents.Claude.AgentSpecific = map[string]any{
		"env": map[string]any{"ANTHROPIC_BASE_URL": "https://fixture.example"},
	}
	_, fail = host.load(t.Context(), req)
	assert.Equal(t, reasonCustomEndpoint, fail.Reason)

	// Subdirectory settings.json is applied before repo-root settings.local.json.
	writeFixture(t, filepath.Join(root, "subdir", ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"https://subdir.example"}}`)
	writeFixture(t, filepath.Join(root, ".claude", "settings.local.json"), `{"env":{"ANTHROPIC_BASE_URL":"","CLAUDE_CONFIG_DIR":"other"}}`)
	_, fail = host.load(t.Context(), req)
	assert.Equal(t, reasonCustomAuth, fail.Reason)

	// More-specific subdirectory settings.local.json must override repo-root settings.local.json.
	writeFixture(t, filepath.Join(root, "subdir", ".claude", "settings.local.json"), fmt.Sprintf(`{"env":{"CLAUDE_CONFIG_DIR":%q}}`, home))
	_, fail = host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
}

func TestClaudeBooleanProviderFlags(t *testing.T) {
	host := testCredentialHost(t, nil)
	root, home := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(home, claudeCredentials), `{"claudeAiOauth":{"accessToken":"fixture-token"}}`)
	for _, tc := range []struct {
		name   string
		env    []string
		reason string
	}{
		{"falsey flags ignored", []string{"CLAUDE_CODE_USE_BEDROCK=0", "CLAUDE_CODE_USE_VERTEX=false", "CLAUDE_CODE_USE_FOUNDRY= FALSE "}, ""},
		{"off and no flags ignored", []string{"CLAUDE_CODE_USE_BEDROCK=off", "CLAUDE_CODE_USE_VERTEX=no"}, ""},
		{"truthy bedrock flag rejected", []string{"CLAUDE_CODE_USE_BEDROCK=1"}, reasonCustomEndpoint},
		{"truthy vertex flag rejected", []string{"CLAUDE_CODE_USE_VERTEX=true"}, reasonCustomEndpoint},
		{"truthy yes flag rejected", []string{"CLAUDE_CODE_USE_BEDROCK=yes"}, reasonCustomEndpoint},
		{"truthy on flag rejected", []string{"CLAUDE_CODE_USE_FOUNDRY= ON "}, reasonCustomEndpoint},
		{"custom oauth url rejected", []string{"CLAUDE_CODE_CUSTOM_OAUTH_URL=https://oauth.example"}, reasonCustomEndpoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{
				Agent:   agentClaude,
				Project: &config.ProjectConfig{Root: root},
				WorkDir: root,
				Env:     append([]string{claudeConfigEnv + "=" + home}, tc.env...),
			}
			_, fail := host.load(t.Context(), req)
			assert.Equal(t, tc.reason, fail.Reason)
		})
	}
}

func TestClaudeUnverifiedAccountOnlyIdentityUnset(t *testing.T) {
	login, fail := parseClaudeLogin([]byte(`{"claudeAiOauth":{"accessToken":"fixture-token","accountUuid":"acct-1","subscriptionType":"max"}}`))
	require.Empty(t, fail.Status)
	auth, fail := login.credential()
	require.Empty(t, fail.Status)
	require.NotNil(t, auth.Identity)
	assert.Empty(t, auth.Identity.ID)
	assert.Equal(t, "max", auth.Identity.Tier)
}
