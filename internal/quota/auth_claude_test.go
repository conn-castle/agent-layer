package quota

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaClaudeFileSecureStorage(t *testing.T) {
	absoluteDir := t.TempDir()
	const secureStorage = "CLAUDE_SECURESTORAGE_CONFIG_DIR"
	for _, tc := range []struct {
		name, env, settings, wantDir string
	}{
		{name: "unset", wantDir: "repo/.claude-config"},
		{name: "empty in environment", env: secureStorage + "=", wantDir: "user/.claude"},
		{name: "absolute in environment", env: secureStorage + "=" + absoluteDir + "/.", wantDir: absoluteDir},
		{name: "relative in environment", env: secureStorage + "=./credentials", wantDir: "repo/workspace/credentials"},
		{name: "empty in user settings", env: secureStorage + "=./other-credentials", settings: `{"env":{"CLAUDE_SECURESTORAGE_CONFIG_DIR":""}}`, wantDir: "user/.claude"},
		{name: "tilde in user settings", settings: `{"env":{"CLAUDE_SECURESTORAGE_CONFIG_DIR":"~/shared-credentials"}}`, wantDir: "user/shared-credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root, userHome := filepath.Join(base, "repo"), filepath.Join(base, "user")
			configDir := filepath.Join(root, ".claude-config")
			s := credentialSource{root: root, workDir: filepath.Join(root, "workspace"), env: []string{
				"HOME=" + userHome, "CLAUDE_CONFIG_DIR=" + configDir,
			}}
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
			writeFixture(t, filepath.Join(wantDir, ".credentials.json"),
				`{"claudeAiOauth":{"accessToken":"fixture-token","refreshToken":"fixture-refresh"}}`)

			auth, fail := claudeCredentialFrom(t.Context(), s, nil)
			require.Empty(t, fail.status, "failure: %+v", fail)
			assert.Equal(t, fakeToken, auth.token)
			require.NotNil(t, auth.native)
			assert.Equal(t, wantDir, auth.native.lockDir)
		})
	}
}
