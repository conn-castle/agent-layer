package quota

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
)

const renewalHarness = `#!/bin/sh
set -eu
case "${0##*/}" in
  grok) [ "$*" = '--no-auto-update models' ]; store="$GROK_AUTH_PATH" ;;
  agy) [ "$2" = models ]; store="${1#--gemini_dir=}/antigravity-cli/antigravity-oauth-token" ;;
  muse) [ "$*" = 'usage --json' ]; [ "$MUSE_NO_AUTO_UPDATE" = 1 ]; [ "$MUSE_LOGIN" = 0 ]
    [ -z "${HTTPS_PROXY:-}" ]; store="$XDG_CONFIG_HOME/muse/auth.json" ;;
  claude)
    case "$*" in *--no-session-persistence*--strict-mcp-config*--tools*) ;; *) exit 1 ;; esac
    IFS= read -r frame
    case "$frame" in *'"type":"control_request"'*'"subtype":"initialize"'*|*'"subtype":"initialize"'*'"type":"control_request"'*) ;; *) exit 1 ;; esac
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
if [ -n "${AL_TEST_QUOTA_ERROR:-}" ]; then
  printf '%s\n' "$AL_TEST_QUOTA_ERROR"
  exit 0
fi
if [ "${AL_TEST_QUOTA_REMOVE:-}" = yes ]; then
  rm "$store"
  if [ "${AL_TEST_QUOTA_HANG:-}" = yes ]; then
    sleep 5
  fi
  exit 0
fi
cp "$AL_TEST_QUOTA_REPLACEMENT" "$store.next"
mv "$store.next" "$store"
if [ "${AL_TEST_QUOTA_HANG:-}" = yes ]; then
  sleep 5
fi
case "${0##*/}" in
  claude) printf '%s\n' '{"type":"control_response","response":{"request_id":"models","subtype":"success","response":{"models":[{"value":"fixture-model"}]}}}' ;;
  codex) printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}' ;;
esac
`

func renewalTestRequest(t *testing.T, agent, binary, relative string, old, fresh string) (Request, string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, binary)
	require.NoError(t, os.WriteFile(bin, []byte(renewalHarness), 0o700)) // #nosec G306 -- executable test harness in a private temp directory.
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	store, attempts, replacement := filepath.Join(root, relative), filepath.Join(root, "attempts"), filepath.Join(root, "replacement")
	writeFixture(t, store, old)
	writeFixture(t, replacement, fresh)
	project := &config.ProjectConfig{Root: root, Env: map[string]string{
		"AL_TEST_QUOTA_STORE": store, "AL_TEST_QUOTA_REPLACEMENT": replacement, "AL_TEST_QUOTA_ATTEMPTS": attempts,
		claudeConfigEnv: filepath.Join(root, ".claude-config"), codexHomeEnv: filepath.Join(root, ".codex"),
		"XDG_CONFIG_HOME": filepath.Join(root, ".config"),
	}}
	project.Config.Agents.Claude.LocalConfigDir = ptr(true)
	project.Config.Agents.Codex.LocalConfigDir = ptr(true)
	env := []string{"HOME=" + root, "PATH=" + os.Getenv("PATH")}
	return Request{Project: project, WorkDir: root, Env: env, Sources: []Source{{Selector: agent, Agent: agent}}}, attempts
}

func renewalFixtureHTTP(t *testing.T, wantToken string) *httpReader {
	t.Helper()
	routes := allFixtureRoutes(t)
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer "+wantToken {
			t.Error("quota request did not use the renewed fixture credential")
		}
		assert.Contains(t, routes, req.URL.String())
		return response(http.StatusOK, routes[req.URL.String()])
	})
}

func quotaFixtureJWT(at time.Time) string {
	claims := fmt.Sprintf(`{"exp":%d}`, at.Unix())
	return "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture"
}

func TestQuotaRenewalUsesSelectedNativeStore(t *testing.T) {
	useClaudeManagedSettings(t, "")
	old, fresh := fixedTime().Add(-time.Hour), fixedTime().Add(time.Hour)
	grokLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":%q,"auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q,"principal_id":"seat1","team_id":"team1"}}`, token, expires.Format(time.RFC3339))
	}
	claudeLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"fixture-refresh","expiresAt":%d}}`, token, expires.UnixMilli())
	}
	codexLogin := func(at time.Time) string {
		return fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"fixture-refresh","account_id":"workspace-fixture"}}`, quotaFixtureJWT(at))
	}
	agyLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":%q,"refresh_token":"fixture-refresh","expiry":%q}}`, token, expires.Format(time.RFC3339))
	}
	museLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"providers":{"meta":{"mechanism":"oauth","access_token":%q,"refresh_token":"fixture-refresh","expires_at":%q}}}`, token, expires.Format(time.RFC3339))
	}
	for _, tc := range []struct {
		agent, binary, relative, stale, ready, token string
	}{
		{agentGrok, agentGrok, ".grok-config/auth.json", grokLogin("stale", old), grokLogin(fakeToken, fresh), fakeToken},
		{agentClaude, agentClaude, ".claude-config/.credentials.json", claudeLogin("stale", old), claudeLogin(fakeToken, fresh), fakeToken},
		{agentCodex, agentCodex, ".codex/auth.json", codexLogin(old), codexLogin(fresh), quotaFixtureJWT(fresh)},
		{agentAntigravity, "agy", ".agy/antigravity-cli/antigravity-oauth-token", agyLogin("stale", old), agyLogin(fakeToken, fresh), fakeToken},
		{agentMuse, agentMuse, ".config/muse/auth.json", museLogin("stale", old), museLogin(fakeToken, fresh), fakeToken},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, tc.agent, tc.binary, tc.relative, tc.stale, tc.ready)
			second := req.Sources[0]
			second.Selector = "second"
			req.Sources = append(req.Sources, second)
			h := renewalFixtureHTTP(t, tc.token)
			offline := req
			offline.Offline = true
			assert.Equal(t, ResponseNoReadings, query(t.Context(), offline, h).Status)
			detached := Request{Sources: []Source{{Agent: tc.agent, File: filepath.Join(req.WorkDir, tc.relative)}}}
			out := query(t.Context(), detached, h)
			assert.Equal(t, "access_token_expired", out.Results[0].Reason)
			assert.NoFileExists(t, attempts)

			short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			out = query(short, req, h)
			cancel()
			assert.Equal(t, reasonAccessExpired, out.Results[0].Reason)
			assert.True(t, out.Results[0].Retryable)
			assert.NoFileExists(t, attempts)

			out = query(t.Context(), req, h)
			require.Equal(t, ResponseComplete, out.Status, out.Results)
			for _, result := range out.Results {
				assert.Equal(t, ptr(false), result.Reauth)
				assert.Zero(t, result.Retries)
			}
			assert.Equal(t, ResponseComplete, query(t.Context(), req, h).Status)
			count, err := os.ReadFile(attempts) // #nosec G304 -- fixture path in t.TempDir.
			require.NoError(t, err)
			assert.Equal(t, "x", string(count))
		})
	}
}

func TestQuotaCodexFailedRenewalRequiresLogin(t *testing.T) {
	stale := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"fixture-refresh"}}`, quotaFixtureJWT(fixedTime().Add(-time.Hour)))
	for _, tc := range []struct {
		name, response, reason string
		wantReauth             *bool
	}{
		{"revoked error", `{"id":2,"error":{"message":"Your refresh token was revoked."}}`, credentialRevoked, ptr(true)},
		{"expired error", `{"id":2,"error":{"message":"Your refresh token has expired."}}`, reasonExpiredCredentials, ptr(true)},
		{"reused error", `{"id":2,"error":{"message":"Your refresh token was already used."}}`, reasonExpiredCredentials, ptr(true)},
		{"logged out error", `{"id":2,"error":{"message":"You have since logged out or signed in to another account."}}`, reasonExpiredCredentials, ptr(true)},
		{"null account requires auth", `{"id":2,"result":{"account":null,"userId":null,"requiresOpenaiAuth":true}}`, reasonExpiredCredentials, ptr(true)},
		{"transient rpc error stays unknown", `{"id":2,"error":{"code":-32603,"message":"workspace routing discovery failed"}}`, reasonAccessExpired, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
			req.Project.Env["AL_TEST_QUOTA_ERROR"] = tc.response
			if tc.wantReauth != nil && *tc.wantReauth {
				assertFailedRenewal(t, req, attempts, tc.reason)
				return
			}
			h := fixtureHTTP(func(*http.Request) (*http.Response, error) {
				t.Error("quota request sent after failed renewal")
				return response(http.StatusUnauthorized, "{}")
			})
			out := query(t.Context(), req, h)
			require.Equal(t, ResponseNoReadings, out.Status)
			assert.FileExists(t, attempts)
			assert.Equal(t, statusCredentials, out.Results[0].Status)
			assert.Equal(t, tc.reason, out.Results[0].Reason)
			assert.Nil(t, out.Results[0].Reauth)
		})
	}
}

func TestQuotaGrokRemovedLoginRequiresLogin(t *testing.T) {
	stale := fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":"stale","auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q}}`,
		fixedTime().Add(-time.Hour).Format(time.RFC3339))
	req, attempts := renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"] = "yes"
	assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)

	// Grok exits 0 and leaves auth.json intact on transient 503/network outages.
	transientReq, transientAttempts := renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	transientReq.Project.Env["AL_TEST_QUOTA_ERROR"] = "You are not authenticated."
	h := fixtureHTTP(func(*http.Request) (*http.Response, error) {
		t.Error("quota request sent after failed renewal")
		return response(http.StatusUnauthorized, "{}")
	})
	out := query(t.Context(), transientReq, h)
	require.Equal(t, ResponseNoReadings, out.Status)
	assert.FileExists(t, transientAttempts)
	assert.Equal(t, statusCredentials, out.Results[0].Status)
	assert.Equal(t, reasonAccessExpired, out.Results[0].Reason)
	assert.Nil(t, out.Results[0].Reauth)

	// Removing auth.json and then timing out inside the renewal budget while
	// the outer context stays live is inconclusive and must keep reauth null.
	prevBudget := nativeRenewalMaxBudget
	nativeRenewalMaxBudget = 150 * time.Millisecond
	t.Cleanup(func() { nativeRenewalMaxBudget = prevBudget })

	timedOutRemoveReq, timedOutAttempts := renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	timedOutRemoveReq.Project.Env["AL_TEST_QUOTA_REMOVE"] = "yes"
	timedOutRemoveReq.Project.Env["AL_TEST_QUOTA_HANG"] = "yes"
	out = query(t.Context(), timedOutRemoveReq, h)
	require.Equal(t, ResponseNoReadings, out.Status)
	assert.FileExists(t, timedOutAttempts)
	assert.Equal(t, statusCredentials, out.Results[0].Status)
	assert.Equal(t, reasonAccessExpired, out.Results[0].Reason)
	assert.Nil(t, out.Results[0].Reauth)
	assert.True(t, out.Results[0].Retryable)

	// Writing a valid replacement before hanging until the inner renewal
	// deadline still accepts that valid replacement.
	fresh := fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":%q,"auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q,"principal_id":"seat1","team_id":"team1"}}`,
		fakeToken, fixedTime().Add(time.Hour).Format(time.RFC3339))
	timedOutReplaceReq, _ := renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, fresh)
	timedOutReplaceReq.Project.Env["AL_TEST_QUOTA_HANG"] = "yes"
	out = query(t.Context(), timedOutReplaceReq, renewalFixtureHTTP(t, fakeToken))
	require.Equal(t, ResponseComplete, out.Status, out.Results)
	assert.Equal(t, ptr(false), out.Results[0].Reauth)
}

func TestQuotaClaudeClearedLoginRequiresLogin(t *testing.T) {
	useClaudeManagedSettings(t, "")
	stale := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"stale","refreshToken":"fixture-refresh","expiresAt":%d}}`, fixedTime().Add(-time.Hour).UnixMilli())
	cleared := `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`
	req, attempts := renewalTestRequest(t, agentClaude, agentClaude, ".claude-config/.credentials.json", stale, cleared)
	assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)
}

func TestQuotaClaudeFutureRefreshInconclusiveRenewalStaysNull(t *testing.T) {
	useClaudeManagedSettings(t, "")
	staleFutureRefresh := fmt.Sprintf(
		`{"claudeAiOauth":{"accessToken":"stale","refreshToken":"fixture-refresh","expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
		fixedTime().Add(-time.Hour).UnixMilli(),
		fixedTime().Add(24*time.Hour).UnixMilli(),
	)
	h := fixtureHTTP(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected quota HTTP request")
		return response(http.StatusUnauthorized, "{}")
	})

	t.Run("short deadline", func(t *testing.T) {
		req, attempts := renewalTestRequest(t, agentClaude, agentClaude, ".claude-config/.credentials.json", staleFutureRefresh, staleFutureRefresh)
		short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		out := query(short, req, h)
		require.Equal(t, ResponseNoReadings, out.Status)
		assert.NoFileExists(t, attempts)
		assert.Equal(t, statusCredentials, out.Results[0].Status)
		assert.Equal(t, reasonAccessExpired, out.Results[0].Reason)
		assert.Nil(t, out.Results[0].Reauth)
		assert.True(t, out.Results[0].Retryable)
	})

	t.Run("missing binary", func(t *testing.T) {
		req, _ := renewalTestRequest(t, agentClaude, "other-bin", ".claude-config/.credentials.json", staleFutureRefresh, staleFutureRefresh)
		emptyBin := t.TempDir()
		t.Setenv("PATH", emptyBin)
		req.Env = []string{"HOME=" + req.WorkDir, "PATH=" + emptyBin}
		out := query(t.Context(), req, h)
		require.Equal(t, ResponseNoReadings, out.Status)
		assert.Equal(t, statusCredentials, out.Results[0].Status)
		assert.Equal(t, reasonAccessExpired, out.Results[0].Reason)
		assert.Nil(t, out.Results[0].Reauth)
	})

	t.Run("lock failure", func(t *testing.T) {
		auth := credential{
			token:          "stale",
			expires:        ptr(fixedTime().Add(-time.Hour)),
			refreshable:    true,
			refreshExpires: ptr(fixedTime().Add(24 * time.Hour)),
			native:         &nativeCredential{lockDir: filepath.Join(t.TempDir(), "missing")},
		}
		_, fail := renewCredential(t.Context(), Request{}, Source{Agent: agentClaude}, auth, fixedTime)
		assert.Equal(t, statusCredentials, fail.status)
		assert.Equal(t, reasonAccessExpired, fail.reason)
		assert.Nil(t, fail.reauth)
	})
}

func TestQuotaAntigravityRenewalVerdicts(t *testing.T) {
	expiredToken := fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"stale","refresh_token":"fixture-refresh","expiry":%q}}`,
		fixedTime().Add(-time.Hour).Format(time.RFC3339))
	activeToken := fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"stale","refresh_token":"fixture-refresh","expiry":%q}}`,
		fixedTime().Add(time.Hour).Format(time.RFC3339))
	const agyStub = `#!/bin/sh
set -eu
case "$2" in
  models)
    if [ "${AL_TEST_AGY_SLEEP:-}" = yes ]; then
      sleep 5
    fi
    if [ -n "${AL_TEST_AGY_MODELS_STDERR:-}" ]; then
      printf '%s\n' "$AL_TEST_AGY_MODELS_STDERR" >&2
    fi
    exit "${AL_TEST_AGY_MODELS_EXIT:-1}"
    ;;
  login)
    [ "${3:-}" = "--status" ]
    if [ -n "${AL_TEST_AGY_STATUS_STDERR:-}" ]; then
      printf '%s\n' "$AL_TEST_AGY_STATUS_STDERR" >&2
    fi
    exit "${AL_TEST_AGY_STATUS_EXIT:-1}"
    ;;
  *) exit 2 ;;
esac
`
	for _, tc := range []struct {
		name         string
		token        string
		remote401    bool
		missingBin   bool
		sleep        bool
		modelsStderr string
		statusStderr string
		statusExit   string
		wantStatus   string
		wantReason   string
		wantReauth   *bool
		wantRetry    bool
	}{
		{
			name:         "expired and login status confirms expired or revoked",
			token:        expiredToken,
			modelsStderr: "Error: Please sign in to view available models.",
			statusStderr: "Error: not signed in (saved credentials are expired or revoked); run 'agy login' to sign in",
			statusExit:   "1",
			wantStatus:   statusLoginExpired,
			wantReason:   reasonExpiredCredentials,
			wantReauth:   ptr(true),
		},
		{
			name:         "post-401 models invalid_grant confirms expired login",
			token:        activeToken,
			remote401:    true,
			modelsStderr: `Error: Eligibility check failed: Post "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist": oauth2: "invalid_grant" "Bad Request"`,
			wantStatus:   statusLoginExpired,
			wantReason:   reasonExpiredCredentials,
			wantReauth:   ptr(true),
		},
		{
			name:         "transient verification outage stays unknown and retryable",
			token:        expiredToken,
			modelsStderr: "Error: Please sign in to view available models.",
			statusStderr: `Error: could not verify saved credentials: Post "https://oauth2.googleapis.com/token": dial tcp: connection refused`,
			statusExit:   "1",
			wantStatus:   statusCredentials,
			wantReason:   reasonAccessExpired,
			wantReauth:   nil,
			wantRetry:    true,
		},
		{
			name:         "bare not signed in without saved-credential verdict stays unknown",
			token:        expiredToken,
			modelsStderr: "Error: Please sign in to view available models.",
			statusStderr: "Error: not signed in; run 'agy login' to sign in",
			statusExit:   "1",
			wantStatus:   statusCredentials,
			wantReason:   reasonAccessExpired,
			wantReauth:   nil,
		},
		{
			name:         "older agy without login subcommand stays unknown",
			token:        expiredToken,
			modelsStderr: "Error: Please sign in to view available models.",
			statusStderr: "unknown command: login",
			statusExit:   "2",
			wantStatus:   statusCredentials,
			wantReason:   reasonAccessExpired,
			wantReauth:   nil,
		},
		{
			name:         "login status exit 0 stays unknown",
			token:        expiredToken,
			modelsStderr: "Error: temporarily unable to list models",
			statusExit:   "0",
			wantStatus:   statusCredentials,
			wantReason:   reasonAccessExpired,
			wantReauth:   nil,
		},
		{
			name:       "missing agy binary stays unknown",
			token:      expiredToken,
			missingBin: true,
			wantStatus: statusCredentials,
			wantReason: reasonAccessExpired,
			wantReauth: nil,
		},
		{
			name:       "cancelled renewal stays unknown and retryable",
			token:      expiredToken,
			sleep:      true,
			wantStatus: statusUnavailable,
			wantReason: reasonTimeout,
			wantReauth: nil,
			wantRetry:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store := filepath.Join(root, ".agy", agyProfileDirectory, "antigravity-oauth-token")
			writeFixture(t, store, tc.token)
			binDir := t.TempDir()
			pathEnv := binDir
			if !tc.missingBin {
				require.NoError(t, os.WriteFile(filepath.Join(binDir, "agy"), []byte(agyStub), 0o700)) // #nosec G306 -- executable test stub in private temp dir.
				pathEnv = binDir + string(os.PathListSeparator) + os.Getenv("PATH")
			}
			t.Setenv("PATH", pathEnv)
			project := &config.ProjectConfig{Root: root, Env: map[string]string{
				"AL_TEST_AGY_MODELS_STDERR": tc.modelsStderr,
				"AL_TEST_AGY_STATUS_STDERR": tc.statusStderr,
				"AL_TEST_AGY_STATUS_EXIT":   tc.statusExit,
			}}
			if tc.sleep {
				project.Env["AL_TEST_AGY_SLEEP"] = "yes"
			}
			req := Request{
				Project: project,
				WorkDir: root,
				Env:     []string{"HOME=" + root, "PATH=" + pathEnv},
				Sources: []Source{{Selector: agentAntigravity, Agent: agentAntigravity}},
			}
			h := fixtureHTTP(func(*http.Request) (*http.Response, error) {
				if tc.remote401 {
					return response(http.StatusUnauthorized, `{}`)
				}
				t.Error("unexpected quota HTTP request")
				return response(http.StatusUnauthorized, `{}`)
			})
			ctx := t.Context()
			if tc.sleep {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 11*time.Second)
				defer cancel()
				go func() {
					time.Sleep(150 * time.Millisecond)
					cancel()
				}()
			}
			out := query(ctx, req, h)
			require.Equal(t, ResponseNoReadings, out.Status)
			row := out.Results[0]
			if tc.sleep {
				assert.Equal(t, statusUnavailable, row.Status)
				assert.Equal(t, "canceled", row.Reason)
				assert.Nil(t, row.Reauth)
				assert.True(t, row.Retryable)
				return
			}
			assert.Equal(t, tc.wantStatus, row.Status)
			assert.Equal(t, tc.wantReason, row.Reason)
			assert.Equal(t, tc.wantReauth, row.Reauth)
			assert.Equal(t, tc.wantRetry, row.Retryable)
		})
	}

	t.Run("lock failure stays unknown", func(t *testing.T) {
		auth := credential{
			token:       "stale",
			expires:     ptr(fixedTime().Add(-time.Hour)),
			refreshable: true,
			native:      &nativeCredential{lockDir: filepath.Join(t.TempDir(), "missing")},
		}
		_, fail := renewCredential(t.Context(), Request{}, Source{Agent: agentAntigravity}, auth, fixedTime)
		assert.Equal(t, statusCredentials, fail.status)
		assert.Equal(t, reasonAccessExpired, fail.reason)
		assert.Nil(t, fail.reauth)
	})
}

func assertFailedRenewal(t *testing.T, req Request, attempts, reason string) {
	t.Helper()
	h := fixtureHTTP(func(*http.Request) (*http.Response, error) {
		t.Error("quota request sent after failed renewal")
		return response(http.StatusUnauthorized, "{}")
	})
	out := query(t.Context(), req, h)
	require.Equal(t, ResponseNoReadings, out.Status)
	assert.FileExists(t, attempts)
	assert.Equal(t, statusLoginExpired, out.Results[0].Status)
	assert.Equal(t, reason, out.Results[0].Reason)
	assert.Equal(t, ptr(true), out.Results[0].Reauth)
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
		wait <- native.run(ctx, "/bin/sh", []string{"-c", `printf ready > ready; while [ ! -f release ]; do sleep 0.01; done; printf saved > saved`}, nil)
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
	useClaudeManagedSettings(t, "")
	home := t.TempDir()
	s := credentialSource{root: home, env: []string{"HOME=" + home}}
	read := func(context.Context, string, string) ([]byte, failure) {
		return nil, unsupportedAuth(keyringUnavailable)
	}
	_, fail := claudeCredentialFrom(t.Context(), s, read)
	assert.Equal(t, keyringUnavailable, fail.reason)
	writeFixture(t, filepath.Join(home, ".claude", claudeCredentials), `{"claudeAiOauth":{"accessToken":"fixture-token"}}`)
	auth, fail := claudeCredentialFrom(t.Context(), s, read)
	assert.Empty(t, fail.status)
	assert.Nil(t, auth.native)
	fileOnly, fail := claudeCredentialFrom(t.Context(), s, nil)
	assert.Empty(t, fail.status)
	require.NotNil(t, fileOnly.native)
	assert.Equal(t, filepath.Join(home, ".claude"), fileOnly.native.lockDir)

	// Override OS user home so Keychain locking tests do not depend on host account paths.
	realOSUserHome := osUserHome
	t.Cleanup(func() { osUserHome = realOSUserHome })
	fakeUserHome := t.TempDir()
	osUserHome = func() string { return fakeUserHome }

	// All macOS Keychain renewals serialize on one stable per-OS-user lock directory
	// regardless of whether ~/.claude exists, an absolute config dir is set, or a
	// relative CLAUDE_SECURESTORAGE_CONFIG_DIR is used across different directories.
	missingHome := t.TempDir()
	keychainSource := credentialSource{root: missingHome, env: []string{"HOME=" + missingHome}}
	keychainRead := func(context.Context, string, string) ([]byte, failure) {
		return []byte(`{"claudeAiOauth":{"accessToken":"fixture-token","refreshToken":"fixture-refresh"}}`), failure{}
	}
	auth, fail = claudeCredentialFrom(t.Context(), keychainSource, keychainRead)
	require.Empty(t, fail.status)
	require.NotNil(t, auth.native)
	assert.Equal(t, fakeUserHome, auth.native.lockDir)
	unlock, err := auth.native.lock(t.Context())
	require.NoError(t, err)
	unlock()

	alt := t.TempDir()
	viaConfigDir, failA := claudeCredentialFrom(t.Context(), credentialSource{
		root: missingHome, env: []string{"HOME=" + missingHome, claudeConfigEnv + "=" + alt},
	}, keychainRead)
	require.Empty(t, failA.status)
	viaSecureStorage, failB := claudeCredentialFrom(t.Context(), credentialSource{
		root: missingHome, env: []string{"HOME=" + missingHome, "CLAUDE_SECURESTORAGE_CONFIG_DIR=" + alt},
	}, keychainRead)
	require.Empty(t, failB.status)
	assert.Equal(t, fakeUserHome, viaConfigDir.native.lockDir)
	assert.Equal(t, fakeUserHome, viaSecureStorage.native.lockDir)

	dirA, dirB := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dirA, ".claude-config"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(dirB, ".claude-config"), 0o700))
	relA, failRelA := claudeCredentialFrom(t.Context(), credentialSource{
		root: dirA, workDir: dirA, env: []string{"HOME=" + dirA, "CLAUDE_SECURESTORAGE_CONFIG_DIR=.claude-config"},
	}, keychainRead)
	require.Empty(t, failRelA.status)
	relB, failRelB := claudeCredentialFrom(t.Context(), credentialSource{
		root: dirB, workDir: dirB, env: []string{"HOME=" + dirB, "CLAUDE_SECURESTORAGE_CONFIG_DIR=.claude-config"},
	}, keychainRead)
	require.Empty(t, failRelB.status)
	assert.Equal(t, fakeUserHome, relA.native.lockDir)
	assert.Equal(t, relA.native.lockDir, relB.native.lockDir)

	// When the OS-user home directory does not exist, skip native renewal rather
	// than falling back to a request-local HOME directory.
	osUserHome = func() string { return filepath.Join(fakeUserHome, "nonexistent") }
	noLockAuth, failNoLock := claudeCredentialFrom(t.Context(), keychainSource, keychainRead)
	require.Empty(t, failNoLock.status)
	assert.Nil(t, noLockAuth.native)
}

func TestQuotaClaudeRenewalRejectsAccountRotationWithoutOrg(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, claudeCredentials)
	writeFixture(t, path, `{"claudeAiOauth":{"accessToken":"tok-1","accountUuid":"acct-1"}}`)
	req := Request{WorkDir: dir}
	source := Source{Agent: agentClaude, File: path}
	prior, fail := loadCredential(t.Context(), req, source)
	require.Empty(t, fail.status)

	writeFixture(t, path, `{"claudeAiOauth":{"accessToken":"tok-2","accountUuid":"acct-2"}}`)
	_, errFail := updatedCredential(t.Context(), req, source, prior, fixedTime, true)
	assert.Equal(t, statusMismatch, errFail.status)
	assert.Equal(t, "credential_scope_mismatch", errFail.reason)
}

func TestQuotaCodexKeyringLockFallbackUsesOSUserHome(t *testing.T) {
	realOSUserHome := osUserHome
	t.Cleanup(func() { osUserHome = realOSUserHome })
	fakeUserHome := t.TempDir()
	osUserHome = func() string { return fakeUserHome }

	requestHome := t.TempDir()
	missingCodexHome := filepath.Join(requestHome, "missing-codex")
	s := credentialSource{root: requestHome, env: []string{"HOME=" + requestHome}}
	lockDir := existingDirOrFallback(missingCodexHome, osUserLockDir())
	native := s.native(lockDir, codexHomeEnv, missingCodexHome)
	require.NotNil(t, native)
	assert.Equal(t, fakeUserHome, native.lockDir)

	osUserHome = func() string { return filepath.Join(fakeUserHome, "nonexistent") }
	assert.Nil(t, s.native(existingDirOrFallback(missingCodexHome, osUserLockDir()), codexHomeEnv, missingCodexHome))
}

func TestQuotaGrokExternalAuthRenewalEnsuresPrivateHome(t *testing.T) {
	old, fresh := fixedTime().Add(-time.Hour), fixedTime().Add(time.Hour)
	grokLogin := func(token string, expires time.Time) string {
		return fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":%q,"auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q,"principal_id":"seat1","team_id":"team1"}}`, token, expires.Format(time.RFC3339))
	}
	external := filepath.Join(t.TempDir(), "external-auth.json")
	req, attempts := renewalTestRequest(t, agentGrok, agentGrok, "unused-store.json", grokLogin("stale", old), grokLogin(fakeToken, fresh))
	writeFixture(t, external, grokLogin("stale", old))
	req.Project.Env["AL_TEST_QUOTA_STORE"] = external
	req.Project.Env["GROK_AUTH_PATH"] = external
	grokHome := filepath.Join(req.Project.Root, ".grok-config")
	_, err := os.Stat(grokHome)
	require.ErrorIs(t, err, os.ErrNotExist)

	out := query(t.Context(), req, renewalFixtureHTTP(t, fakeToken))
	require.Equal(t, ResponseComplete, out.Status, out.Results)
	assert.FileExists(t, attempts)
	info, err := os.Stat(grokHome)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}
