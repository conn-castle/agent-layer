package quota

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
)

const claudeOAuthFixture = `{"claudeAiOauth":{"accessToken":"fixture-token","refreshToken":"fixture-refresh"}}`

func TestQuotaClaudeFileSecureStorage(t *testing.T) {
	absoluteDir := t.TempDir()
	for _, tc := range []struct {
		name, env, settings, wantDir string
		workspaceFallback, symlink   bool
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
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				env:    []string{"CLAUDE_CONFIG_DIR=" + configDir},
				config: map[string]any{"env": map[string]any{claudeSecureStorageEnv: "./projected-store"}},
			}
			auth, fail := claudeCredentialFrom(t.Context(), s, nil)
			require.Empty(t, fail.status, "failure: %+v", fail)
			assert.Equal(t, fakeToken, auth.token)
			require.NotNil(t, auth.native)
			assert.Equal(t, store, auth.native.lockDir)
			_, hasSelector := clients.GetEnv(auth.native.env, claudeSecureStorageEnv)
			assert.Equal(t, tc.userSelector, hasSelector)
		})
	}
}

func TestQuotaClaudeEmptySecureStorageUsesStartupHome(t *testing.T) {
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
