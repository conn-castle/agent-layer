package quota

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
)

const renewalHarness = `#!/bin/sh
set -eu
case "${0##*/}" in
  grok) [ "$*" = '--no-auto-update models' ]; [ -z "${XAI_API_KEY:-}" ]; store="$GROK_AUTH_PATH" ;;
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
if [ -n "${AL_TEST_CLIENT_ERROR:-}" ]; then
  printf '%s\n' "$AL_TEST_CLIENT_ERROR" >&2
  exit 1
fi
if [ -n "${AL_TEST_QUOTA_ERROR:-}" ]; then
  if [ "${AL_TEST_QUOTA_REMOVE:-}" = yes ]; then rm -f "$store"; fi
  printf '%s\n' "$AL_TEST_QUOTA_ERROR"
  exit 0
fi
if [ "${AL_TEST_QUOTA_REMOVE:-}" = yes ]; then
  rm "$store${AL_TEST_QUOTA_REMOVE_SUFFIX:-}"
  sleep "${AL_TEST_QUOTA_SLEEP:-0}"
  exit 0
fi
cp "$AL_TEST_QUOTA_REPLACEMENT" "$store.next"
mv "$store.next" "$store"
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
	old, soon, fresh := fixedTime().Add(-time.Hour), fixedTime().Add(2*time.Minute), fixedTime().Add(time.Hour)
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
	loginExpiry := map[string]*time.Time{agentClaude: ptr(fresh.Add(2 * time.Hour))}
	for _, tc := range []struct {
		agent, binary, relative, stale, closing, ready, token string
	}{
		{agentGrok, agentGrok, ".grok-config/auth.json", grokLogin("stale", old), grokLogin("stale", soon), grokLogin(fakeToken, fresh), fakeToken},
		{agentClaude, agentClaude, ".claude-config/.credentials.json", claudeLogin("stale", old), claudeLogin("stale", soon), claudeLogin(fakeToken, fresh), fakeToken},
		{agentCodex, agentCodex, ".codex/auth.json", codexLogin(old), codexLogin(soon), codexLogin(fresh), quotaFixtureJWT(fresh)},
		{agentAntigravity, "agy", ".agy/antigravity-cli/antigravity-oauth-token", agyLogin("stale", old), agyLogin("stale", soon), agyLogin(fakeToken, fresh), fakeToken},
		{agentMuse, agentMuse, ".config/muse/auth.json", museLogin("stale", old), museLogin("stale", soon), museLogin(fakeToken, fresh), fakeToken},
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
				assert.Equal(t, loginExpiry[tc.agent], result.LoginExpiresAt)
				assert.Equal(t, ptr(false), result.Reauth)
				assert.Zero(t, result.Retries)
			}
			assert.Equal(t, ResponseComplete, query(t.Context(), req, h).Status)
			count, err := os.ReadFile(attempts) // #nosec G304 -- fixture path in t.TempDir.
			require.NoError(t, err)
			assert.Equal(t, "x", string(count))

			// Isolated launches use a fresh login as is, and share one renewal of
			// an expired login with each other and with a quota check.
			login := IsolatedCredentialRequest{Agent: tc.agent, Project: req.Project, WorkDir: req.WorkDir, Env: req.Env, MinRemaining: 2 * time.Minute, Now: fixedTime()}
			selectRenewed := func() {
				cred, err := SelectIsolatedCredential(t.Context(), login)
				assert.NoError(t, err)
				assert.Contains(t, string(cred.Bytes()), tc.token)
				assert.NotContains(t, string(cred.Bytes()), "fixture-refresh")
			}
			selectRenewed()
			writeFixture(t, detached.Sources[0].File, tc.stale)
			var launches sync.WaitGroup
			launches.Go(selectRenewed)
			launches.Go(selectRenewed)
			launches.Go(func() { assert.Equal(t, ResponseComplete, query(t.Context(), req, h).Status) })
			launches.Wait()
			// An unexpired login that cannot outlive the margin is also renewed.
			writeFixture(t, detached.Sources[0].File, tc.closing)
			selectRenewed()
			count, err = os.ReadFile(attempts) // #nosec G304 -- fixture path in t.TempDir.
			require.NoError(t, err)
			assert.Equal(t, "xxx", string(count))

			writeFixture(t, detached.Sources[0].File, strings.Replace(tc.ready, "fixture-refresh", "", 1))
			out = query(t.Context(), detached, h)
			require.Equal(t, ResponseComplete, out.Status)
			assert.Equal(t, &fresh, out.Results[0].LoginExpiresAt)
		})
	}
}

func TestQuotaCodexFailedRenewalRequiresLogin(t *testing.T) {
	stale := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"fixture-refresh"}}`, quotaFixtureJWT(fixedTime().Add(-time.Hour)))
	for _, tc := range []struct {
		message, reason string
	}{
		{"Your refresh token was revoked.", credentialRevoked},
		{"Your refresh token has expired.", reasonExpiredCredentials},
		{"Your refresh token was already used.", reasonExpiredCredentials},
		{"You have since logged out or signed in to another account.", reasonExpiredCredentials},
	} {
		t.Run(tc.message, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
			raw, err := json.Marshal(tc.message)
			require.NoError(t, err)
			req.Project.Env["AL_TEST_QUOTA_ERROR"] = `{"id":2,"error":{"message":` + string(raw) + `}}`
			assertFailedRenewal(t, req, attempts, tc.reason)
		})
	}
	// The query cannot renew an externally managed login, so its token expiry ends it.
	external := detachedFixture(t, t.TempDir(), "external", agentCodex, strings.Replace(stale, "chatgpt", "chatgptAuthTokens", 1))
	expired := query(t.Context(), Request{Sources: []Source{external}}, renewalFixtureHTTP(t, fakeToken)).Results[0]
	assert.Equal(t, statusLoginExpired, expired.Status)
	assert.Equal(t, ptr(fixedTime().Add(-time.Hour)), expired.LoginExpiresAt)
	// Codex reports a signed-out account as a successful read without one.
	req, attempts := renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = `{"id":2,"result":{"account":null,"requiresOpenaiAuth":true}}`
	assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)
	// An unrelated RPC error is not an authentication verdict.
	req, _ = renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = `{"id":2,"error":{"code":-32603,"message":"workspace routing discovery failed"}}`
	assertInconclusiveRenewal(t, t.Context(), req, false)
	// Corrupted non-JSON output is not a completed renewal even if auth.json vanishes.
	req, _ = renewalTestRequest(t, agentCodex, agentCodex, ".codex/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"] = "yes"
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = "corrupted-non-json"
	assertInconclusiveRenewal(t, t.Context(), req, false)
}

func TestQuotaGrokRemovedLoginRequiresLogin(t *testing.T) {
	stale := fmt.Sprintf(`{"https://auth.x.ai::public-client":{"key":"stale","auth_mode":"oidc","refresh_token":"fixture-refresh","expires_at":%q}}`,
		fixedTime().Add(-time.Hour).Format(time.RFC3339))
	req, attempts := renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"] = "yes"
	assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)

	// Grok exits 0 and keeps its login during an outage, which is no verdict.
	req, _ = renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = "You are not authenticated."
	assertInconclusiveRenewal(t, t.Context(), req, false)

	// Neither is a renewal that removes the login only after its budget ran out.
	defer func(budget time.Duration) { nativeRenewalMaxBudget = budget }(nativeRenewalMaxBudget)
	nativeRenewalMaxBudget = 150 * time.Millisecond
	req, _ = renewalTestRequest(t, agentGrok, agentGrok, ".grok-config/auth.json", stale, stale)
	req.Project.Env["AL_TEST_QUOTA_REMOVE"], req.Project.Env["AL_TEST_QUOTA_SLEEP"] = "yes", "0.5"
	assertInconclusiveRenewal(t, t.Context(), req, true)
}

// Renewing an isolated launch's login never turns to another login, whatever
// else the host could use once the selected one is gone.
func TestIsolatedRenewalKeepsSelectedLogin(t *testing.T) {
	old, fresh := fixedTime().Add(-time.Hour), fixedTime().Add(time.Hour)
	jwt := func(claims string) string { return "a." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".b" }
	claude := func(at time.Time) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"claude-%d","refreshToken":"ref","expiresAt":%d}}`, at.Unix(), at.UnixMilli())
	}
	codex := func(at time.Time, workspace string) string {
		return fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"ref"}}`,
			quotaFixtureJWT(at), jwt(`{"https://api.openai.com/auth":{"chatgpt_account_id":"`+workspace+`"}}`))
	}
	agy := func(at time.Time) string {
		return fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"agy-%d","refresh_token":"ref","expiry":%q}}`, at.Unix(), at.Format(time.RFC3339))
	}
	grok := func(slots string, at time.Time) string { // One login per slot.
		login := fmt.Sprintf(`":{"key":"grok-%d","auth_mode":"oidc","refresh_token":"ref","expires_at":%q}`, at.Unix(), at.Format(time.RFC3339))
		return `{"` + strings.ReplaceAll(slots, " ", login+`,"`) + login + "}"
	}
	const grokFile, locked = ".grok-config/auth.json", "locked"
	const claudeFile, codexFile, agyFile = ".claude-config/.credentials.json", ".codex/auth.json", ".agy/antigravity-cli/antigravity-oauth-token"
	claudeDone := `{"type":"control_response","response":{"request_id":"models","subtype":"success","response":{"models":[{"value":"m"}]}}}`
	for _, tc := range []struct {
		name, agent, binary, file, stored, renewed string
		keyring                                    [2]string // Before and after the client runs.
		early                                      bool      // The keyring changes before the client can run.
		env                                        map[string]string
		reason                                     string
	}{
		{name: "grok slot removed with an API key set", agent: agentGrok, binary: agentGrok, file: grokFile, stored: grok("https://auth.x.ai::cli https://other.test::x", old),
			renewed: grok("https://other.test::x", old), env: map[string]string{"XAI_API_KEY": "key"}, reason: reasonExpiredCredentials},
		{name: "grok slot of another client", agent: agentGrok, binary: agentGrok, file: grokFile, stored: grok("https://auth.x.ai::cli", old),
			renewed: grok("https://auth.x.ai::new", fresh), reason: reasonExpiredCredentials},
		{name: "antigravity unified file removed", agent: agentAntigravity, binary: "agy", file: agyFile, stored: agy(fresh),
			env: map[string]string{"AL_TEST_QUOTA_REMOVE": "yes", "AL_TEST_QUOTA_REMOVE_SUFFIX": "-unified"}, reason: reasonExpiredCredentials},
		{name: "antigravity legacy file removed with the keyring locked", agent: agentAntigravity, binary: "agy", file: agyFile, stored: agy(old),
			keyring: [2]string{locked, locked}, env: map[string]string{"AL_TEST_QUOTA_REMOVE": "yes"}, reason: reasonExpiredCredentials},
		{name: "claude Keychain locked", agent: agentClaude, binary: agentClaude, file: claudeFile, stored: claude(fresh),
			keyring: [2]string{claude(old), locked}, env: map[string]string{"AL_TEST_QUOTA_ERROR": claudeDone}, reason: keyringUnavailable},
		{name: "claude Keychain login removed before renewal", agent: agentClaude, binary: agentClaude, file: claudeFile, stored: claude(fresh),
			keyring: [2]string{claude(old), ""}, early: true, reason: reasonExpiredCredentials},
		{name: "claude Keychain login removed", agent: agentClaude, binary: agentClaude, file: claudeFile, stored: claude(fresh),
			keyring: [2]string{claude(old), ""}, env: map[string]string{"AL_TEST_QUOTA_ERROR": claudeDone}, reason: reasonExpiredCredentials},
		{name: "claude file login moved to the Keychain", agent: agentClaude, binary: agentClaude, file: claudeFile, stored: claude(old),
			keyring: [2]string{"", claude(fresh)}, env: map[string]string{"AL_TEST_QUOTA_ERROR": claudeDone}},
		{name: "codex keyring login removed", agent: agentCodex, binary: agentCodex, file: codexFile, stored: `{"auth_mode":"apikey","OPENAI_API_KEY":"key"}`,
			keyring: [2]string{codex(old, "a"), ""}, env: map[string]string{"AL_TEST_QUOTA_ERROR": `{"id":2,"result":{"account":{"type":"chatgpt"}}}`}, reason: reasonExpiredCredentials},
		{name: "codex workspace changed", agent: agentCodex, binary: agentCodex, file: codexFile, stored: codex(old, "a"), renewed: codex(fresh, "b"), reason: reasonScopeMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, attempts := renewalTestRequest(t, tc.agent, tc.binary, tc.file, tc.stored, tc.renewed)
			maps.Copy(req.Project.Env, tc.env)
			writeFixture(t, filepath.Join(req.WorkDir, ".codex/config.toml"), `cli_auth_credentials_store = "auto"`)
			if suffix := tc.env["AL_TEST_QUOTA_REMOVE_SUFFIX"]; suffix != "" {
				writeFixture(t, filepath.Join(req.WorkDir, tc.file+suffix), agy(old))
			}
			read := false
			isolateCredentialSeams(t, func(context.Context, string, string) ([]byte, failure) {
				raw := tc.keyring[0]
				if _, err := os.Stat(attempts); err == nil || tc.early && read {
					raw = tc.keyring[1]
				}
				read = true
				switch raw {
				case "":
					return nil, missingCredentials()
				case locked:
					return nil, unsupportedAuth(keyringUnavailable)
				}
				return []byte(raw), failure{}
			})
			cred, err := SelectIsolatedCredential(t.Context(), IsolatedCredentialRequest{Agent: tc.agent, Project: req.Project, WorkDir: req.WorkDir, Env: req.Env, Now: fixedTime()})
			if _, statErr := os.Stat(attempts); tc.early {
				assert.ErrorIs(t, statErr, os.ErrNotExist)
			} else {
				assert.NoError(t, statErr)
			}
			if tc.reason == "" {
				require.NoError(t, err)
				assert.Contains(t, string(cred.Bytes()), fmt.Sprintf("claude-%d", fresh.Unix()))
				return
			}
			var failed *IsolatedCredentialError
			require.ErrorAs(t, err, &failed)
			assert.Equal(t, tc.reason, failed.Reason)
			assert.Equal(t, tc.reason == reasonExpiredCredentials, failed.IsAuthRequired())
		})
	}
}

func TestQuotaClaudeRenewalVerdicts(t *testing.T) {
	useClaudeManagedSettings(t, "")
	const store = ".claude-config/.credentials.json"
	// A refresh grant that looks unexpired locally must not vouch for a renewal
	// that never reached a conclusion.
	stale := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"stale","refreshToken":"fixture-refresh","expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
		fixedTime().Add(-time.Hour).UnixMilli(), fixedTime().Add(24*time.Hour).UnixMilli())

	req, attempts := renewalTestRequest(t, agentClaude, agentClaude, store, stale, `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`)
	cleared := assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)
	assert.Nil(t, cleared.LoginExpiresAt)
	// Claude's record of a login that reached its time limit.
	req, attempts = renewalTestRequest(t, agentClaude, agentClaude, store, stale,
		`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"loginEnded":"time_limit","refreshTokenExpiresAt":1000}}`)
	ended := assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)
	assert.Equal(t, ptr(time.Unix(1, 0).UTC()), ended.LoginExpiresAt)

	token := quotaFixtureJWT(fixedTime().Add(time.Hour))
	req.Project.Env["CLAUDE_CODE_OAUTH_TOKEN"] = token
	external := query(t.Context(), req, renewalFixtureHTTP(t, token)).Results[0]
	assert.Equal(t, statusOK, external.Status)
	assert.Nil(t, external.LoginExpiresAt)

	req, attempts = renewalTestRequest(t, agentClaude, agentClaude, store, stale, stale)
	short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	assertInconclusiveRenewal(t, short, req, true)
	assert.NoFileExists(t, attempts)

	auth := credential{token: "stale", expires: ptr(fixedTime().Add(-time.Hour)), refreshable: true,
		refreshExpires: ptr(fixedTime().Add(24 * time.Hour)), native: &nativeCredential{lockDir: filepath.Join(t.TempDir(), "missing")}}
	_, fail := renewCredential(t.Context(), Request{}, Source{Agent: agentClaude}, auth, fixedTime)
	assert.Equal(t, failure{status: statusCredentials, reason: reasonAccessExpired, renewal: "its credential store could not be locked"}, fail)

	req, _ = renewalTestRequest(t, agentClaude, "missing-binary", store, stale, stale)
	t.Setenv("PATH", t.TempDir())
	req.Env = []string{"HOME=" + req.WorkDir, "PATH=" + os.Getenv("PATH")}
	assertInconclusiveRenewal(t, t.Context(), req, false)
}

func TestQuotaClaudeUnrotatedReload(t *testing.T) {
	useClaudeManagedSettings(t, "")
	const store = ".claude-config/.credentials.json"
	login := func(token, account string, expires, limit time.Duration) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"r","accountUuid":%q,"expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
			token, account, fixedTime().Add(expires).UnixMilli(), fixedTime().Add(limit).UnixMilli())
	}
	// An unusable record written after the request must not replace the account
	// check or stop renewal of the login that was sent.
	req, attempts := renewalTestRequest(t, agentClaude, agentClaude, store,
		login("sent", "acct-1", time.Hour, 24*time.Hour), login("renewed", "acct-2", time.Hour, 24*time.Hour))
	path := filepath.Join(req.WorkDir, store)
	out := query(t.Context(), req, fixtureHTTP(func(*http.Request) (*http.Response, error) {
		writeFixture(t, path, login("other", "", -time.Hour, -time.Hour))
		return response(http.StatusUnauthorized, "{}")
	})).Results[0]
	assert.FileExists(t, attempts)
	assert.Equal(t, reasonScopeMismatch, out.Reason)

	// A deadline recorded before the lock survives too little time to renew.
	writeFixture(t, path, login("sent", "acct-1", -time.Hour, 24*time.Hour))
	auth, fail := loadCredential(t.Context(), req, req.Sources[0])
	require.Empty(t, fail.status)
	writeFixture(t, path, login("sent", "acct-1", -time.Hour, 48*time.Hour))
	short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	auth, fail = renewCredential(short, req, req.Sources[0], auth, fixedTime)
	assert.True(t, fail.retryable)
	assert.Equal(t, ptr(fixedTime().Add(48*time.Hour)), auth.loginExpires)

	// An access token that outlives the renewal limit still works until it expires.
	writeFixture(t, path, login(fakeToken, "a1", time.Hour, -time.Hour))
	out = query(t.Context(), req, renewalFixtureHTTP(t, fakeToken)).Results[0]
	assert.Equal(t, statusOK, out.Status)
	assert.Equal(t, ptr(fixedTime().Add(time.Hour)), out.LoginExpiresAt)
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
			if tc.statusRemove {
				orig := antigravityKeyringRead
				antigravityKeyringRead = func(context.Context, string, string) ([]byte, failure) {
					return nil, missingCredentials()
				}
				t.Cleanup(func() { antigravityKeyringRead = orig })
			}
			req, attempts := renewalTestRequest(t, agentAntigravity, "agy", ".agy/antigravity-cli/antigravity-oauth-token", stale, stale)
			req.Project.Env["AL_TEST_CLIENT_ERROR"], req.Project.Env["AL_TEST_AGY_STATUS"] = tc.models, tc.status
			if tc.statusRemove {
				req.Project.Env["AL_TEST_AGY_STATUS_REMOVE"] = "yes"
			}
			if tc.statusKill {
				req.Project.Env["AL_TEST_AGY_STATUS_KILL"] = "yes"
			}
			if tc.reauth {
				assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)
				return
			}
			assertInconclusiveRenewal(t, t.Context(), req, tc.retryable)
		})
	}
}

// Muse cannot exchange a refresh token, but it reports a login the provider refused.
func TestQuotaMuseRenewalVerdicts(t *testing.T) {
	stale := `{"providers":{"meta":{"mechanism":"oauth","access_token":"stale","refresh_token":"fixture-refresh","expires_at":1000}}}`
	req, attempts := renewalTestRequest(t, agentMuse, agentMuse, ".config/muse/auth.json", stale, stale)
	req.Project.Env["AL_TEST_CLIENT_ERROR"] = "muse usage: usage refresh failed (credential_rejected)"
	assertFailedRenewal(t, req, attempts, reasonExpiredCredentials)
	req.Project.Env["AL_TEST_CLIENT_ERROR"] = "muse usage: usage refresh failed (transient)"
	assertInconclusiveRenewal(t, t.Context(), req, true)
}

func assertFailedRenewal(t *testing.T, req Request, attempts, reason string) Result {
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
	return out.Results[0]
}

// assertInconclusiveRenewal requires an unknown reauth verdict and no quota request.
func assertInconclusiveRenewal(t *testing.T, ctx context.Context, req Request, retryable bool) {
	t.Helper()
	out := query(ctx, req, fixtureHTTP(func(*http.Request) (*http.Response, error) {
		t.Error("quota request sent after failed renewal")
		return response(http.StatusUnauthorized, "{}")
	}))
	require.Equal(t, ResponseNoReadings, out.Status)
	assert.Equal(t, statusCredentials, out.Results[0].Status)
	assert.Equal(t, reasonAccessExpired, out.Results[0].Reason)
	assert.Nil(t, out.Results[0].Reauth)
	assert.Equal(t, retryable, out.Results[0].Retryable)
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
	_, _, errFail := reloadCredential(t.Context(), req, source, prior, fixedTime, true)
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
