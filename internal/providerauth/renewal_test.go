package providerauth

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

const renewalHarness = `#!/bin/sh
set -eu
case "${0##*/}" in
  grok) [ "$*" = '--no-auto-update models' ]; store="$GROK_AUTH_PATH" ;;
  agy)
    store="${1#--gemini_dir=}/antigravity-cli/antigravity-oauth-token"
    if [ "$2" = login ]; then
      if [ "${AL_TEST_AGY_STATUS_REMOVE:-}" = yes ]; then rm -f "$store"; fi
      if [ "${AL_TEST_AGY_STATUS_KILL:-}" = yes ]; then kill -KILL $$; fi
      printf '%s\n' "${AL_TEST_AGY_STATUS:-}" >&2
      exit 1
    fi
    [ "$2" = models ] ;;
  muse) [ "$*" = 'usage --json' ]; [ "$MUSE_NO_AUTO_UPDATE" = 1 ]; [ "$MUSE_LOGIN" = 0 ]
    [ -z "${HTTPS_PROXY:-}" ]; store="$XDG_CONFIG_HOME/muse/auth.json" ;;
  claude)
    case "$*" in *--no-session-persistence*--strict-mcp-config*--tools*) ;; *) exit 1 ;; esac
    IFS= read -r frame
    case "$frame" in *'"type":"control_request"'*'"subtype":"initialize"'*|*'"subtype":"initialize"'*'"type":"control_request"'*) ;; *) exit 1 ;; esac
    printf '%s\n' '{"type":"control_response","response":{"request_id":"models","subtype":"success","response":{"models":[{"value":"fixture-model"}]}}}'
    while IFS= read -r _; do :; done
    store="$CLAUDE_CONFIG_DIR/.credentials.json" ;;
  codex)
    [ "$*" = app-server ]
    IFS= read -r frame
    case "$frame" in *'"method":"initialize"'*) ;; *) exit 1 ;; esac
    printf '%s\n' '{"id":1,"result":{}}'
    IFS= read -r frame
    [ "$frame" = '{"method":"initialized"}' ]
    IFS= read -r frame
    [ "$frame" = '{"id":2,"method":"account/read","params":{"refreshToken":true}}' ]
    store="$CODEX_HOME/auth.json" ;;
  *) exit 1 ;;
esac
[ "$store" = "$AL_TEST_QUOTA_STORE" ]
printf x >> "$AL_TEST_QUOTA_ATTEMPTS"
if [ -n "${AL_TEST_AGY_MODELS:-}" ]; then
  printf '%s\n' "$AL_TEST_AGY_MODELS" >&2
  exit 1
fi
if [ -n "${AL_TEST_QUOTA_ERROR:-}" ]; then
  if [ "${AL_TEST_QUOTA_REMOVE:-}" = yes ]; then rm -f "$store"; fi
  printf '%s\n' "$AL_TEST_QUOTA_ERROR"
  exit 0
fi
if [ "${AL_TEST_QUOTA_REMOVE:-}" = yes ]; then
  rm "$store"
  sleep "${AL_TEST_QUOTA_SLEEP:-0}"
  exit 0
fi
cp "$AL_TEST_QUOTA_REPLACEMENT" "$store.next"
mv "$store.next" "$store"
case "${0##*/}" in
  codex) printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}' ;;
esac
`

func renewalTestRequest(t *testing.T, agent, binary, relative string, old, fresh string) (Request, string) {
	t.Helper()
	root := testutil.PhysicalPath(t, t.TempDir()) // The harness compares store paths exactly.
	bin := filepath.Join(root, binary)
	require.NoError(t, os.WriteFile(bin, []byte(renewalHarness), 0o700)) // #nosec G306 -- executable test harness in a private temp directory.
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	store, attempts, replacement := filepath.Join(root, relative), filepath.Join(root, "attempts"), filepath.Join(root, "replacement")
	writeFixture(t, store, old)
	writeFixture(t, replacement, fresh)
	project := &config.ProjectConfig{Root: root, Config: config.Config{
		Agents: config.AgentsConfig{Grok: config.GrokConfig{LocalConfigDir: ptr(true)}},
	}, Env: map[string]string{
		"AL_TEST_QUOTA_STORE": store, "AL_TEST_QUOTA_REPLACEMENT": replacement, "AL_TEST_QUOTA_ATTEMPTS": attempts,
		claudeConfigEnv: filepath.Join(root, ".claude-config"), codexHomeEnv: filepath.Join(root, ".codex"),
		"XDG_CONFIG_HOME": filepath.Join(root, ".config"),
	}}
	project.Config.Agents.Claude.LocalConfigDir = ptr(true)
	project.Config.Agents.Codex.LocalConfigDir = ptr(true)
	env := []string{"HOME=" + root, "PATH=" + os.Getenv("PATH")}
	return Request{Agent: agent, Project: project, WorkDir: root, Env: env}, attempts
}

func (host credentialHost) loadAndRenew(ctx context.Context, req Request) (Credential, Failure) {
	auth, fail := host.load(ctx, req)
	if fail.Status == "" && auth.Expired(fixedTime()) {
		return host.renew(ctx, req, auth, fixedTime)
	}
	return auth, fail
}

func TestQuotaRenewalUsesSelectedNativeStore(t *testing.T) {
	host := testCredentialHost(t, nil)
	old, fresh := fixedTime().Add(-time.Hour), fixedTime().Add(time.Hour)
	grokLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":%q,"auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q,"principal_id":"seat1","team_id":"team1"}}`, token, expires.Format(time.RFC3339))
	}
	claudeLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"fixture-refresh","expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
			token, expires.UnixMilli(), expires.Add(2*time.Hour).UnixMilli())
	}
	codexLogin := func(at time.Time) string {
		return fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":"a.e30.b","refresh_token":"fixture-refresh","account_id":"workspace-fixture"}}`, quotaFixtureJWT(at))
	}
	agyLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":%q,"refresh_token":"fixture-refresh","expiry":%q}}`, token, expires.Format(time.RFC3339))
	}
	museLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"providers":{"meta":{"mechanism":"oauth","access_token":%q,"refresh_token":"fixture-refresh","expires_at":%q}}}`, token, expires.Format(time.RFC3339))
	}

	t.Run("isolated Claude renewal stays on Keychain", func(t *testing.T) {
		disk := claudeLogin("disk-token", fresh)
		req, attempts := renewalTestRequest(t, agentClaude, agentClaude, ".claude-config/.credentials.json", disk, disk)
		keychain := testCredentialHost(t, func(context.Context, string, string) ([]byte, Failure) {
			_, err := os.Stat(attempts)
			if os.IsNotExist(err) {
				return []byte(claudeLogin("stale", old)), Failure{}
			}
			require.NoError(t, err)
			return []byte(claudeLogin("renewed-token", fresh)), Failure{}
		})
		login := IsolatedCredentialRequest{Agent: agentClaude, Project: req.Project, WorkDir: req.WorkDir, Env: req.Env, Now: fixedTime()}
		for _, tc := range []struct {
			source credentialHost
			want   string
		}{{host, "disk-token"}, {keychain, "renewed-token"}, {host, "disk-token"}} {
			cred, err := tc.source.selectIsolatedCredential(t.Context(), login)
			require.NoError(t, err)
			assert.Contains(t, string(cred.Bytes()), tc.want)
			assert.NotContains(t, string(cred.Bytes()), "fixture-refresh")
		}
		assert.FileExists(t, attempts)
	})

	loginExpiry := map[string]*time.Time{agentClaude: ptr(fresh.Add(2 * time.Hour))}
	for _, tc := range []struct {
		agent, binary, relative, stale, ready, token string
		cutoff                                       time.Duration
	}{
		{agentGrok, agentGrok, ".grok-config/auth.json", grokLogin("stale", old), grokLogin(fakeToken, fresh), fakeToken, 5 * time.Minute},
		{agentClaude, agentClaude, ".claude-config/.credentials.json", claudeLogin("stale", old), claudeLogin(fakeToken, fresh), fakeToken, 2 * time.Minute},
		{agentCodex, agentCodex, ".codex/auth.json", codexLogin(old), codexLogin(fresh), quotaFixtureJWT(fresh), 5 * time.Minute},
		{agentAntigravity, "agy", ".agy/antigravity-cli/antigravity-oauth-token", agyLogin("stale", old), agyLogin(fakeToken, fresh), fakeToken, 5 * time.Minute},
		{agentMuse, agentMuse, ".config/muse/auth.json", museLogin("stale", old), museLogin(fakeToken, fresh), fakeToken, 0},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, tc.agent, tc.binary, tc.relative, tc.stale, tc.ready)
			storeFile := filepath.Join(req.WorkDir, tc.relative)

			detached := Request{Agent: tc.agent, File: storeFile}
			_, fail := host.loadAndRenew(t.Context(), detached)
			assert.Equal(t, ReasonAccessTokenExpired, fail.Reason)
			assert.NoFileExists(t, attempts)

			short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			_, fail = host.loadAndRenew(short, req)
			cancel()
			assert.Equal(t, ReasonAccessTokenExpired, fail.Reason)
			assert.True(t, fail.Retryable)
			assert.NoFileExists(t, attempts)

			// Concurrent renewals on the same store share the directory flock and run once.
			renew := func() {
				auth, fail := host.loadAndRenew(t.Context(), req)
				assert.Empty(t, fail.Status, fail)
				assert.Equal(t, tc.token, auth.Token())
				assert.Equal(t, loginExpiry[tc.agent], auth.LoginExpiresAt)
			}
			var wg sync.WaitGroup
			wg.Go(renew)
			wg.Go(renew)
			wg.Wait()
			renew()

			wantAttempts := "x"
			if tc.cutoff != 0 {
				login := IsolatedCredentialRequest{Agent: tc.agent, Project: req.Project, WorkDir: req.WorkDir, Env: req.Env, Now: fixedTime(), MinRemaining: 2 * time.Minute}
				launch := func() {
					cred, err := host.selectIsolatedCredential(t.Context(), login)
					assert.NoError(t, err)
					assert.Contains(t, string(cred.Bytes()), tc.token)
					assert.NotContains(t, string(cred.Bytes()), "fixture-refresh")
				}
				launch() // Fresh login from renewal.
				writeFixture(t, storeFile, tc.stale)
				wg.Go(launch)
				wg.Go(launch)
				renew()
				wg.Wait()
				writeFixture(t, storeFile, tc.stale)
				login.Now = old.Add(-tc.cutoff - time.Second)
				cred, err := host.selectIsolatedCredential(t.Context(), login)
				require.NoError(t, err)
				assert.NotContains(t, string(cred.Bytes()), tc.token) // Still using the original login.
				login.Now = old.Add(-tc.cutoff)
				launch() // Exactly at the launch cutoff.
				wantAttempts = "xxx"
			}
			count, err := os.ReadFile(attempts) // #nosec G304 -- fixture path in t.TempDir.
			require.NoError(t, err)
			assert.Equal(t, wantAttempts, string(count))

			writeFixture(t, storeFile, strings.Replace(tc.ready, "fixture-refresh", "", 1))
			auth, fail := host.loadAndRenew(t.Context(), detached)
			require.Empty(t, fail.Status)
			assert.Equal(t, &fresh, auth.LoginExpiresAt)
		})
	}
}

func TestQuotaCodexFailedRenewalRequiresLogin(t *testing.T) {
	host := testCredentialHost(t, nil)
	stale := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"fixture-refresh"}}`, quotaFixtureJWT(fixedTime().Add(-time.Hour)))
	for _, tc := range []struct {
		message, reason string
	}{
		{"Your refresh token was revoked.", ReasonRevokedCredentials},
		{"Your refresh token has expired.", ReasonExpiredCredentials},
		{"Your refresh token was already used.", ReasonExpiredCredentials},
		{"You have since logged out or signed in to another account.", ReasonExpiredCredentials},
	} {
		t.Run(tc.message, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
			raw, err := json.Marshal(tc.message)
			require.NoError(t, err)
			req.Project.Env["AL_TEST_QUOTA_ERROR"] = `{"id":2,"error":{"message":` + string(raw) + `}}`
			assertFailedRenewal(t, req, attempts, tc.reason)
		})
	}
	// Renewal cannot refresh an externally managed login, so its token expiry ends it.
	externalFile := filepath.Join(t.TempDir(), "external.json")
	writeFixture(t, externalFile, strings.Replace(stale, "chatgpt", "chatgptAuthTokens", 1))
	expiredAuth, expiredFail := host.loadAndRenew(t.Context(), Request{Agent: agentCodex, File: externalFile})
	assert.Equal(t, StatusLoginExpired, expiredFail.Status)
	assert.Equal(t, ptr(fixedTime().Add(-time.Hour)), expiredAuth.LoginExpiresAt)

	// Codex reports a signed-out account as a successful read without one.
	req, attempts := renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = `{"id":2,"result":{"account":null,"requiresOpenaiAuth":true}}`
	assertFailedRenewal(t, req, attempts, ReasonExpiredCredentials)
	// An unrelated RPC error is not an authentication verdict.
	req, _ = renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = `{"id":2,"error":{"code":-32603,"message":"workspace routing discovery failed"}}`
	host.assertInconclusiveRenewal(t, t.Context(), req, false)
	// Corrupted non-JSON output is not a completed renewal even if auth.json vanishes.
	req, _ = renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"] = "yes"
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = "corrupted-non-json"
	host.assertInconclusiveRenewal(t, t.Context(), req, false)
}

func TestQuotaGrokRemovedLoginRequiresLogin(t *testing.T) {
	host := testCredentialHost(t, nil)
	stale := fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":"stale","auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q}}`,
		fixedTime().Add(-time.Hour).Format(time.RFC3339))
	req, attempts := renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"] = "yes"
	req.Project.Env["XAI_API_KEY"] = "key" // Only the subscription login was refused.
	assertFailedRenewal(t, req, attempts, ReasonExpiredCredentials)

	// Grok exits 0 and keeps its login during an outage, which is no verdict.
	req, _ = renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = "You are not authenticated."
	host.assertInconclusiveRenewal(t, t.Context(), req, false)

	// Neither is a renewal that removes the login only after its budget ran out.
	req, _ = renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"], req.Project.Env["AL_TEST_QUOTA_SLEEP"] = "yes", "0.5"
	host.renewalMaxBudget = 150 * time.Millisecond
	host.assertInconclusiveRenewal(t, t.Context(), req, true)
}

func TestQuotaClaudeRenewalVerdicts(t *testing.T) {
	host := testCredentialHost(t, nil)
	const store = ".claude-config/.credentials.json"
	// A refresh grant that looks unexpired locally must not vouch for a renewal
	// that never reached a conclusion.
	stale := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"stale","refreshToken":"fixture-refresh","expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
		fixedTime().Add(-time.Hour).UnixMilli(), fixedTime().Add(24*time.Hour).UnixMilli())

	req, attempts := renewalTestRequest(t, agentClaude, agentClaude, store, stale, `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`)
	cleared := assertFailedRenewal(t, req, attempts, ReasonExpiredCredentials)
	assert.Nil(t, cleared.LoginExpiresAt)
	// Claude's record of a login that reached its time limit.
	req, attempts = renewalTestRequest(t, agentClaude, agentClaude, store, stale,
		`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"loginEnded":"time_limit","refreshTokenExpiresAt":1000}}`)
	ended := assertFailedRenewal(t, req, attempts, ReasonExpiredCredentials)
	assert.Equal(t, ptr(time.Unix(1, 0).UTC()), ended.LoginExpiresAt)

	token := quotaFixtureJWT(fixedTime().Add(time.Hour))
	req.Project.Env["CLAUDE_CODE_OAUTH_TOKEN"] = token
	external, fail := host.loadAndRenew(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Equal(t, token, external.Token())
	assert.Nil(t, external.LoginExpiresAt)

	req, _ = renewalTestRequest(t, agentClaude, agentClaude, store, stale, stale)
	short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	host.assertInconclusiveRenewal(t, short, req, true)
	_, err := host.selectIsolatedCredential(short, IsolatedCredentialRequest{Agent: agentClaude, Project: req.Project, WorkDir: req.WorkDir, Env: req.Env, Now: fixedTime()})
	assert.ErrorContains(t, err, "too little time")

	auth := Credential{token: "stale", expires: ptr(fixedTime().Add(-time.Hour)), refreshable: true,
		refreshExpires: ptr(fixedTime().Add(24 * time.Hour)), native: &nativeCredential{lockDir: filepath.Join(t.TempDir(), "missing")}}
	_, fail = Renew(t.Context(), Request{Agent: agentClaude}, auth, fixedTime)
	assert.Equal(t, Failure{Status: StatusCredentialsUnavailable, Reason: ReasonAccessTokenExpired}, fail)

	req, _ = renewalTestRequest(t, agentClaude, "missing-binary", store, stale, stale)
	t.Setenv("PATH", t.TempDir())
	req.Env = []string{"HOME=" + req.WorkDir, "PATH=" + os.Getenv("PATH")}
	host.assertInconclusiveRenewal(t, t.Context(), req, false)

}

func TestQuotaClaudeUnrotatedReload(t *testing.T) {
	host := testCredentialHost(t, nil)
	const store = ".claude-config/.credentials.json"
	login := func(token, account string, expires, limit time.Duration) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"r","accountUuid":%q,"expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
			token, account, fixedTime().Add(expires).UnixMilli(), fixedTime().Add(limit).UnixMilli())
	}
	// An unusable record written after Load must not replace the account
	// check or stop renewal of the login that was sent.
	req, attempts := renewalTestRequest(t, agentClaude, agentClaude, store,
		login("sent", "acct-1", time.Hour, 24*time.Hour), login("renewed", "acct-2", time.Hour, 24*time.Hour))
	path := filepath.Join(req.WorkDir, store)
	prior, fail := host.load(t.Context(), req)
	require.Empty(t, fail.Status)
	writeFixture(t, path, login("other", "", -time.Hour, -time.Hour))
	reloaded, rotated, reloadFail := host.reloadCredential(t.Context(), req, prior, fixedTime, false)
	require.Empty(t, reloadFail.Status)
	assert.False(t, rotated)
	_, renewFail := host.renew(t.Context(), req, reloaded, fixedTime)
	assert.FileExists(t, attempts)
	assert.Equal(t, ReasonCredentialScopeMismatch, renewFail.Reason)

	// A deadline recorded before the lock survives too little time to renew.
	writeFixture(t, path, login("sent", "acct-1", -time.Hour, 24*time.Hour))
	auth, fail := host.load(t.Context(), req)
	require.Empty(t, fail.Status)
	writeFixture(t, path, login("sent", "acct-1", -time.Hour, 48*time.Hour))
	short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	auth, fail = host.renew(short, req, auth, fixedTime)
	assert.True(t, fail.Retryable)
	assert.Equal(t, ptr(fixedTime().Add(48*time.Hour)), auth.LoginExpiresAt)

	// An access token that outlives the renewal limit still works until it expires.
	writeFixture(t, path, login(fakeToken, "a1", time.Hour, -time.Hour))
	auth, fail = host.loadAndRenew(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Equal(t, fakeToken, auth.Token())
	assert.Equal(t, ptr(fixedTime().Add(time.Hour)), auth.LoginExpiresAt)
}

func TestQuotaAntigravityRenewalVerdicts(t *testing.T) {
	stale := fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"stale","refresh_token":"fixture-refresh","expiry":%q}}`,
		fixedTime().Add(-time.Hour).Format(time.RFC3339))
	const signIn = "Error: Please sign in to view available models."
	for _, tc := range []struct {
		name, models, status string
		reauth, retryable    bool
		statusRemove         bool
		statusKill           bool
	}{
		{name: "login status confirms expired or revoked", models: signIn, status: "Error: not signed in (saved credentials are expired or revoked); run 'agy login' to sign in", reauth: true},
		{name: "models reports invalid_grant", models: `Error: Eligibility check failed: Post "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist": oauth2: "invalid_grant" "Bad Request"`, reauth: true},
		{name: "verification outage", models: signIn, status: `Error: could not verify saved credentials: Post "https://oauth2.googleapis.com/token": dial tcp: connection refused`, retryable: true},
		{name: "verification outage with missing store stays unknown", models: signIn, status: `Error: could not verify saved credentials: Post "https://oauth2.googleapis.com/token": dial tcp: connection refused`, retryable: true, statusRemove: true},
		{name: "killed login status with missing store stays unknown", models: signIn, statusRemove: true, statusKill: true},
		{name: "unexplained sign-out", models: signIn, status: "Error: not signed in; run 'agy login' to sign in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, agentAntigravity, "agy", ".agy/antigravity-cli/antigravity-oauth-token", stale, stale)
			req.Project.Env["AL_TEST_AGY_MODELS"], req.Project.Env["AL_TEST_AGY_STATUS"] = tc.models, tc.status
			if tc.statusRemove {
				req.Project.Env["AL_TEST_AGY_STATUS_REMOVE"] = "yes"
			}
			if tc.statusKill {
				req.Project.Env["AL_TEST_AGY_STATUS_KILL"] = "yes"
			}
			if tc.reauth {
				assertFailedRenewal(t, req, attempts, ReasonExpiredCredentials)
				return
			}
			testCredentialHost(t, nil).assertInconclusiveRenewal(t, t.Context(), req, tc.retryable)
		})
	}
}

func assertFailedRenewal(t *testing.T, req Request, attempts, reason string) Credential {
	t.Helper()
	auth, fail := testCredentialHost(t, nil).loadAndRenew(t.Context(), req)
	assert.FileExists(t, attempts)
	assert.Equal(t, StatusLoginExpired, fail.Status)
	assert.Equal(t, reason, fail.Reason)
	assert.Equal(t, ptr(true), fail.Reauth)
	return auth
}

// assertInconclusiveRenewal requires an unknown reauth verdict.
func (host credentialHost) assertInconclusiveRenewal(t *testing.T, ctx context.Context, req Request, retryable bool) {
	t.Helper()
	_, fail := host.loadAndRenew(ctx, req)
	assert.Equal(t, StatusCredentialsUnavailable, fail.Status)
	assert.Equal(t, ReasonAccessTokenExpired, fail.Reason)
	assert.Nil(t, fail.Reauth)
	assert.Equal(t, retryable, fail.Retryable)
}

func TestQuotaNativeOneShotFinishesDuringGrace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := t.TempDir()
	ready := filepath.Join(root, "ready")
	release := filepath.Join(root, "release")
	done := filepath.Join(root, "saved")
	native := nativeCredential{dir: root, env: []string{"PATH=" + os.Getenv("PATH")}}
	wait := make(chan error, 1)
	go func() {
		wait <- native.run(ctx, "/bin/sh", []string{"-c", `printf ready > ready; while [ ! -f release ]; do sleep 0.01; done; printf saved > saved`}, nil, nil)
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, os.WriteFile(release, []byte("go"), 0o600))
	require.NoError(t, <-wait)
	assert.FileExists(t, done)
}

func TestQuotaClaudeKeychainFailureIsNotMissingLogin(t *testing.T) {
	home := t.TempDir()
	host := testCredentialHost(t, func(context.Context, string, string) ([]byte, Failure) {
		return nil, unsupportedAuth(keyringUnavailable)
	})
	req := Request{Agent: agentClaude, Project: &config.ProjectConfig{Root: home}, Env: []string{"HOME=" + home}}
	_, fail := host.load(t.Context(), req)
	assert.Equal(t, keyringUnavailable, fail.Reason)
	writeFixture(t, filepath.Join(home, ".claude", claudeCredentials), claudeOAuthFixture)
	auth, fail := host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Nil(t, auth.native)
	fileOnly, fail := testCredentialHost(t, nil).load(t.Context(), req)
	assert.Empty(t, fail.Status)
	require.NotNil(t, fileOnly.native)
	assert.Equal(t, filepath.Join(home, ".claude"), fileOnly.native.lockDir)

	// All Keychain renewals share the OS account lock, independent of the
	// request home, working directory and selector spelling.
	keychain := testCredentialHost(t, func(context.Context, string, string) ([]byte, Failure) {
		return []byte(claudeOAuthFixture), Failure{}
	})
	alt, other := t.TempDir(), t.TempDir()
	for _, dir := range []string{home, other} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".claude-config"), 0o700))
	}
	for _, tc := range []struct{ dir, selector string }{
		{other, ""},
		{home, claudeConfigEnv + "=" + alt},
		{home, claudeSecureStorageEnv + "=" + alt},
		{home, claudeSecureStorageEnv + "=.claude-config"},
		{other, claudeSecureStorageEnv + "=.claude-config"},
	} {
		req.WorkDir, req.Project.Root = tc.dir, tc.dir
		req.Env = []string{"HOME=" + tc.dir, tc.selector}
		auth, fail := keychain.load(t.Context(), req)
		require.Empty(t, fail.Status)
		require.NotNil(t, auth.native)
		assert.Equal(t, keychain.osUserHome(), auth.native.lockDir)
		unlock, err := auth.native.lock(t.Context())
		require.NoError(t, err)
		unlock()
	}

	// A missing OS-user home disables renewal even with a valid request HOME.
	keychain.osUserHome = func() string { return filepath.Join(home, "nonexistent") }
	noLockAuth, failNoLock := keychain.load(t.Context(), req)
	require.Empty(t, failNoLock.Status)
	assert.Nil(t, noLockAuth.native)
}

func TestQuotaClaudeRenewalRejectsAccountRotationWithoutOrg(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, claudeCredentials)
	writeFixture(t, path, `{"claudeAiOauth":{"accessToken":"tok-1","accountUuid":"acct-1"}}`)
	req := Request{Agent: agentClaude, WorkDir: dir, File: path}
	host := testCredentialHost(t, nil)
	prior, fail := host.load(t.Context(), req)
	require.Empty(t, fail.Status)

	writeFixture(t, path, `{"claudeAiOauth":{"accessToken":"tok-2","accountUuid":"acct-2"}}`)
	_, _, errFail := host.reloadCredential(t.Context(), req, prior, fixedTime, true)
	assert.Equal(t, StatusAccountMismatch, errFail.Status)
	assert.Equal(t, ReasonCredentialScopeMismatch, errFail.Reason)
}

func TestQuotaKeyringLockUsesOSUserHome(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := testCredentialHost(t, nil)
			writeFixture(t, host.codexSystemConfig, `cli_auth_credentials_store = "keyring"`)
			host.codexKeyring = func(context.Context, string, string) ([]byte, Failure) {
				return []byte(codexCredentialFixture(name)), Failure{}
			}
			host.antigravityKeyring = func(context.Context, string, string) ([]byte, Failure) {
				return []byte(`{"auth_method":"consumer","token":{"access_token":"` + name + `","refresh_token":"ref"}}`), Failure{}
			}
			req := Request{Agent: agentCodex, Project: &config.ProjectConfig{Root: home}, WorkDir: home, Env: []string{"HOME=" + home}}
			assert.False(t, host.loginFileMissing(req.Agent, req.Project, req.WorkDir, req.Env))
			codex, fail := host.load(t.Context(), req)
			require.Empty(t, fail.Status)
			assert.Equal(t, name, codex.Account)
			require.NotNil(t, codex.native)
			assert.Equal(t, host.osUserHome(), codex.native.lockDir)

			req.Agent = agentAntigravity
			agy, fail := host.load(t.Context(), req)
			require.Empty(t, fail.Status)
			assert.Equal(t, name, agy.Token())
			assert.Equal(t, host.osUserHome(), agy.native.lockDir)

			host.osUserHome = func() string { return filepath.Join(home, "nonexistent") }
			agy, fail = host.load(t.Context(), req)
			require.Empty(t, fail.Status)
			assert.Equal(t, home, agy.native.lockDir)
			req.Agent = agentCodex
			codex, fail = host.load(t.Context(), req)
			require.Empty(t, fail.Status)
			assert.Nil(t, codex.native)
		})
	}
}

func TestQuotaGrokExternalAuthRenewalEnsuresPrivateHome(t *testing.T) {
	host := testCredentialHost(t, nil)
	old, fresh := fixedTime().Add(-time.Hour), fixedTime().Add(time.Hour)
	grokLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":%q,"auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q,"principal_id":"seat1","team_id":"team1"}}`, token, expires.Format(time.RFC3339))
	}
	external := filepath.Join(testutil.PhysicalPath(t, t.TempDir()), "external-auth.json")
	req, attempts := renewalTestRequest(t, agentGrok, agentGrok, "unused-store.json", grokLogin("stale", old), grokLogin(fakeToken, fresh))
	req.Project.Env["AL_TEST_QUOTA_STORE"] = external
	link := filepath.Join(req.WorkDir, "login.json")
	require.NoError(t, os.Symlink(external, link))
	grokHome := filepath.Join(req.Project.Root, ".grok-config")
	require.NoDirExists(t, grokHome)

	// Every route to one store waits for that store's lock and renews the store itself.
	store := nativeCredential{lockDir: filepath.Dir(external)}
	for _, route := range []string{external, "login.json", link} {
		req.Project.Env["GROK_AUTH_PATH"] = route
		writeFixture(t, external, grokLogin("stale", old))
		release, err := store.lock(t.Context())
		require.NoError(t, err)
		blocked, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_, fail := host.loadAndRenew(blocked, req)
		cancel()
		release()
		assert.Equal(t, ReasonTimeout, fail.Reason, "%s must wait for the store's lock", route)
		auth, fail := host.loadAndRenew(t.Context(), req)
		require.Empty(t, fail.Status, route)
		assert.Equal(t, fakeToken, auth.Token(), route)
	}
	count, err := os.ReadFile(attempts) // #nosec G304 -- fixture path in t.TempDir.
	require.NoError(t, err)
	assert.Equal(t, "xxx", string(count))
	info, err := os.Stat(grokHome)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}
