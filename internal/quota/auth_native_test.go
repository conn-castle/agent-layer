package quota

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
)

func TestQuotaCodexVaultSelectsNativeSlot(t *testing.T) {
	home := t.TempDir()
	canonical, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "codex-home")
	require.NoError(t, os.Symlink(home, link))
	vault := filepath.Join(home, codexSecretsDirectory, codexVaultFilename)
	authJSON := codexCredentialFixture("vault-workspace")
	const key = "fixture-vault-passphrase"
	plain, err := json.Marshal(map[string]any{
		"version": 1,
		"secrets": map[string]string{
			"global/CODEX_AUTH": authJSON,
			"other/CODEX_AUTH":  codexCredentialFixture("other-workspace"),
		},
	})
	require.NoError(t, err)
	ciphertext := encryptVaultFixture(t, plain, key)
	writeFixture(t, vault, string(ciphertext))
	writeFixture(t, filepath.Join(home, authFilename), codexCredentialFixture("older-workspace"))

	settings := codexSettings{home: link, store: "auto", vault: true}
	readKey := func(_ context.Context, service, account string) ([]byte, failure) {
		sum := sha256.Sum256([]byte(canonical))
		assert.Equal(t, "codex", service)
		assert.Equal(t, fmt.Sprintf("secrets|%x", sum[:8]), account)
		return []byte(key), failure{}
	}
	raw, fail := codexStoredCredential(t.Context(), settings, readKey)
	require.Empty(t, fail.status)
	auth, fail := parseCodexCredential(raw)
	require.Empty(t, fail.status)
	assert.Equal(t, "vault-workspace", auth.account)
	retained, err := readBoundedFile(vault)
	require.NoError(t, err)
	assert.Equal(t, ciphertext, retained)

	t.Run("relative detached path", func(t *testing.T) {
		t.Chdir(link)
		raw, fail := readCodexVault(t.Context(), filepath.Join(codexSecretsDirectory, codexVaultFilename), ".", readKey)
		require.Empty(t, fail.status)
		assert.Equal(t, authJSON, string(raw))
	})

	raw, fail = codexStoredCredential(t.Context(), settings, func(context.Context, string, string) ([]byte, failure) {
		return nil, missingCredentials()
	})
	assert.Empty(t, raw)
	assert.Equal(t, codexVaultUnavailable, fail.reason)
}

func TestQuotaCodexVaultBadAndAbsentRecords(t *testing.T) {
	const key = "fixture-vault-passphrase"
	for _, tc := range []struct {
		name, content, passphrase, reason string
	}{
		{"missing auth", `{"version":1,"secrets":{"global/UNRELATED":"synthetic"}}`, key, reasonMissingCredential},
		{"missing schema fields", `{}`, key, "codex_vault_unreadable"},
		{"future version", `{"version":2,"secrets":{}}`, key, "codex_vault_version_unsupported"},
		{"wrong passphrase", `{"version":1,"secrets":{}}`, "fixture-wrong-key", "codex_vault_unreadable"},
		{"invalid plaintext", "corrupt fixture", key, "codex_vault_unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, fail := decryptCodexVault(encryptVaultFixture(t, []byte(tc.content), key), []byte(tc.passphrase))
			assert.Empty(t, raw)
			assert.Equal(t, tc.reason, fail.reason)
		})
	}
}

func TestQuotaCodexVaultWorkFactorLimit(t *testing.T) {
	const key = "fixture-vault-passphrase"
	ciphertext := encryptVaultFixture(t, []byte(`{"version":1,"secrets":{}}`), key)
	// Change only the stanza's work factor and assert rejection before scrypt.
	ciphertext = bytes.Replace(ciphertext, []byte(" 10\n"), []byte(" 21\n"), 1)
	raw, fail := decryptCodexVault(ciphertext, []byte(key))
	assert.Empty(t, raw)
	assert.Equal(t, "codex_vault_work_factor_unsupported", fail.reason)
}

func encryptVaultFixture(t *testing.T, plaintext []byte, key string) []byte {
	t.Helper()
	recipient, err := age.NewScryptRecipient(key)
	require.NoError(t, err)
	recipient.SetWorkFactor(10)
	var ciphertext bytes.Buffer
	writer, err := age.Encrypt(&ciphertext, recipient)
	require.NoError(t, err)
	_, err = writer.Write(plaintext)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return ciphertext.Bytes()
}

const museMetadata = `{"providers":{"meta":{"mechanism":"oauth","storage":"keychain","user_email":"local@example.test","expires_at":"2020-01-01T00:00:00Z"}}}`

func TestQuotaMuseMacOSKeychainSelection(t *testing.T) {
	xdg := t.TempDir()
	path := filepath.Join(xdg, agentMuse, authFilename)
	writeFixture(t, path, museMetadata)
	for _, tc := range []struct {
		name, env, reason string
		detached, linux   bool
	}{
		{name: "forced file", env: "TBH_CREDENTIAL_BACKEND=file", reason: keyringUnavailable},
		{name: "detached marker cannot select ambient account", detached: true, reason: keyringUnavailable},
		{name: "Linux marker cannot select ambient account", linux: true, reason: keyringUnavailable},
		{name: "API key", env: "META_API_KEY=fixture", reason: reasonAPIKey},
		{name: "endpoint", env: "MUSE_API_BASE_URL=https://example.test", reason: reasonCustomEndpoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := credentialSource{env: []string{"XDG_CONFIG_HOME=" + xdg, tc.env}}
			if tc.detached {
				s.file = path
			}
			_, fail := museCredential(s, !tc.linux)
			assert.Equal(t, tc.reason, fail.reason)
		})
	}
}

func TestQuotaMuseKeychainAPIKey(t *testing.T) {
	xdg := t.TempDir()
	writeFixture(t, filepath.Join(xdg, agentMuse, authFilename), `{"providers":{"meta":{"mechanism":"api_key","storage":"keychain"}}}`)
	_, fail := museCredential(credentialSource{env: []string{"XDG_CONFIG_HOME=" + xdg}}, true)
	assert.Equal(t, statusNonSubscription, fail.status)
	assert.Equal(t, reasonAPIKey, fail.reason)
	assert.Equal(t, ptr(false), fail.reauth)
}

func TestQuotaMuseKeychainUsage(t *testing.T) {
	realOSUserHome := osUserHome
	t.Cleanup(func() { osUserHome = realOSUserHome })
	userHome := t.TempDir()
	osUserHome = func() string { return userHome }
	const usage = `{"schemaVersion":1,"allowance":{"tier":"power","observedAtMs":1795694400123,"window":{"usedPercent":100,"resetsAtMs":1795700000456},"weekly":{"usedPercent":14.5,"windowDurationMins":9000}}}`
	req, attempts := renewalTestRequest(t, agentMuse, agentMuse, ".config/muse/auth.json", museMetadata, "")
	req.Env = clients.SetUniqueEnv(req.Env, "HOME", filepath.Join(req.WorkDir, "missing"))
	req.Env = append(req.Env, "HTTPS_PROXY=fixture", "MUSE_NO_AUTO_UPDATE=0", "MUSE_LOGIN=1")
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = usage
	s := credentialSource{workDir: req.WorkDir, env: clients.BuildEnv(req.Env, req.Project.Env, nil)}
	auth, fail := museCredential(s, true)
	require.Empty(t, fail.status)
	require.Empty(t, auth.token)
	require.Nil(t, auth.expires)
	require.NotNil(t, auth.native)
	assert.Equal(t, userHome, auth.native.lockDir)
	r := Result{Agent: agentMuse, Subscription: auth.identity}
	require.Empty(t, readMuse(t.Context(), fixtureHTTP(nil), auth, &r).status)
	assert.FileExists(t, attempts)
	assert.Equal(t, subscription(agentMuse, "local@example.test", "power", false), r.Subscription)
	assert.Equal(t, ptr(time.UnixMilli(1795694400123).UTC()), r.ObservedAt)
	assert.Equal(t, ptr(true), r.Blocked)
	require.Len(t, r.Pools, 1)
	windows := r.Pools[0].Windows
	require.Len(t, windows, 2)
	assert.Equal(t, fiveHourID, windows[0].ID)
	assert.Equal(t, ptr(int64(18000)), windows[0].DurationSeconds)
	assert.Equal(t, ptr(time.UnixMilli(1795700000456).UTC()), windows[0].ResetsAt)
	assert.Equal(t, weeklyID, windows[1].ID)
	assert.Equal(t, ptr(14.5), windows[1].UsedPercent)
	assert.Equal(t, ptr(int64(540000)), windows[1].DurationSeconds)
	r.Status = statusOK
	r.checkAccount("local@example.test", fixedTime())
	assert.Equal(t, "account_unverified", r.Reason)
}

func TestQuotaMuseUsageResults(t *testing.T) {
	for _, tc := range []struct {
		name, script, status, reason string
	}{
		{"missing CLI", "", statusUnsupported, "muse_cli_unavailable"},
		{"failed", "echo 'api_key: private diagnostic' >&2; exit 1", statusUnavailable, "muse_usage_failed"},
		{"failed with allowance", `echo '{"schemaVersion":1,"allowance":{"window":{"usedPercent":10}}}'; exit 1`, statusUnavailable, "muse_usage_failed"},
		{"signaled with reason", `echo '{"schemaVersion":1,"allowance":null,"reason":"api_key"}'; kill -TERM $$`, statusUnavailable, "muse_usage_failed"},
		{"invalid", "echo bad", statusUnavailable, "muse_usage_invalid"},
		{"future", `echo '{"schemaVersion":2}'`, statusUnsupported, "muse_usage_schema_unsupported"},
		{"API key", `echo '{"schemaVersion":1,"allowance":null,"reason":"api_key"}'; exit 1`, statusNonSubscription, reasonAPIKey},
		{"no usage", `echo '{"schemaVersion":1,"allowance":null,"reason":"server_sent_no_usage"}'`, statusUnavailable, reasonNoUsage},
		{"no allowance", `echo '{"schemaVersion":1,"allowance":null,"reason":"no_allowance"}'`, statusNonSubscription, "no_allowance"},
		{"unknown", `echo '{"schemaVersion":1,"allowance":null,"reason":"private"}'`, statusUnavailable, "muse_usage_unavailable"},
		{"fallback time", `echo '{"schemaVersion":1,"allowance":{"weekly":{"usedPercent":1,"windowDurationMins":9000.5}}}'`, "", ""},
		{"timeout", "exec /bin/sleep 30", statusUnavailable, reasonTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root)
			n := nativeCredential{dir: root, lockDir: root}
			if tc.script != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, agentMuse), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700)) // #nosec G306 -- executable fixture.
			}
			ctx := t.Context()
			if tc.reason == reasonTimeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			r := Result{Subscription: &Subscription{}}
			fail := readMuseUsage(ctx, fixtureHTTP(nil), n, &r)
			assert.Equal(t, tc.status, fail.status)
			assert.Equal(t, tc.reason, fail.reason)
			if tc.status == "" {
				assert.Equal(t, ptr(fixedTime()), r.ObservedAt)
				assert.Equal(t, ptr(int64(604800)), r.Pools[0].Windows[1].DurationSeconds)
			}
		})
	}
}

type syntheticSecretItem struct {
	collection string
	attrs      map[string]string
	locked     bool
	secret     []byte
}

type syntheticSecretService struct {
	defaultCollection string
	lockedCollections map[string]bool
	items             map[string]syntheticSecretItem
	err               error
}

func (s *syntheticSecretService) searchItems(_ context.Context, attrs map[string]string) (unlocked, locked []string, err error) {
	if s.err != nil {
		return nil, nil, s.err
	}
	for path, item := range s.items {
		if matchSecretAttrs(item.attrs, attrs) {
			if item.locked || s.lockedCollections[item.collection] {
				locked = append(locked, path)
			} else {
				unlocked = append(unlocked, path)
			}
		}
	}
	return unlocked, locked, nil
}

func (s *syntheticSecretService) readDefaultCollection(context.Context) (string, error) {
	if s.err != nil {
		return "", s.err
	}
	return s.defaultCollection, nil
}

func (s *syntheticSecretService) collectionLocked(_ context.Context, collection string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.lockedCollections[collection], nil
}

func (s *syntheticSecretService) collectionSearchItems(_ context.Context, collection string, attrs map[string]string) ([]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	var out []string
	for path, item := range s.items {
		if item.collection == collection && matchSecretAttrs(item.attrs, attrs) {
			out = append(out, path)
		}
	}
	return out, nil
}

func (s *syntheticSecretService) itemLocked(_ context.Context, item string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	entry, ok := s.items[item]
	if !ok {
		return false, errors.New("synthetic item missing")
	}
	return entry.locked || s.lockedCollections[entry.collection], nil
}

func (s *syntheticSecretService) itemSecret(_ context.Context, item string) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	entry, ok := s.items[item]
	if !ok {
		return nil, errors.New("synthetic item missing")
	}
	return entry.secret, nil
}

func matchSecretAttrs(have, want map[string]string) bool {
	for key, value := range want {
		if have[key] != value {
			return false
		}
	}
	return true
}

func TestQuotaCodexSecretServiceSelection(t *testing.T) {
	const (
		service = "Codex Auth"
		account = "cli|0123456789abcdef"
		defCol  = "/org/freedesktop/secrets/collection/login"
		other   = "/org/freedesktop/secrets/collection/other"
	)
	for _, tc := range []struct {
		name   string
		store  syntheticSecretService
		want   string
		status string
		reason string
	}{
		{
			name: "unique target=default wins over legacy targetless and other targets",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/default": {collection: other, attrs: map[string]string{"service": service, "username": account, "target": "default"}, secret: []byte("default-secret")},
					"/item/legacy":  {collection: defCol, attrs: map[string]string{"service": service, "username": account}, secret: []byte("legacy-secret")},
					"/item/other":   {collection: defCol, attrs: map[string]string{"service": service, "username": account, "target": "custom"}, secret: []byte("other-secret")},
				},
			},
			want: "default-secret",
		},
		{
			name: "ambiguous target=default fails closed",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/a": {collection: defCol, attrs: map[string]string{"service": service, "username": account, "target": "default"}, secret: []byte("a")},
					"/item/b": {collection: other, attrs: map[string]string{"service": service, "username": account, "target": "default"}, secret: []byte("b")},
				},
			},
			status: statusUnsupported,
			reason: reasonAmbiguousSlot,
		},
		{
			name: "locked target=default reports unavailable",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/a": {collection: defCol, attrs: map[string]string{"service": service, "username": account, "target": "default"}, locked: true, secret: []byte("a")},
				},
			},
			status: statusUnsupported,
			reason: keyringUnavailable,
		},
		{
			name: "unique legacy item in default collection selected and other collections ignored",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/other-collection": {collection: other, attrs: map[string]string{"service": service, "username": account}, secret: []byte("wrong-collection")},
					"/item/legacy":           {collection: defCol, attrs: map[string]string{"service": service, "username": account}, secret: []byte("legacy-secret")},
				},
			},
			want: "legacy-secret",
		},
		{
			name: "legacy targetless plus non-default target in default collection fails closed as ambiguous",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/other-target": {collection: defCol, attrs: map[string]string{"service": service, "username": account, "target": "custom"}, secret: []byte("custom-secret")},
					"/item/legacy":       {collection: defCol, attrs: map[string]string{"service": service, "username": account}, secret: []byte("legacy-secret")},
				},
			},
			status: statusUnsupported,
			reason: reasonAmbiguousSlot,
		},
		{
			name: "ambiguous targetless items in default collection fail closed",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/a": {collection: defCol, attrs: map[string]string{"service": service, "username": account}, secret: []byte("a")},
					"/item/b": {collection: defCol, attrs: map[string]string{"service": service, "username": account}, secret: []byte("b")},
				},
			},
			status: statusUnsupported,
			reason: reasonAmbiguousSlot,
		},
		{
			name: "locked targetless item reports unavailable",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/a": {collection: defCol, attrs: map[string]string{"service": service, "username": account}, locked: true, secret: []byte("a")},
				},
			},
			status: statusUnsupported,
			reason: keyringUnavailable,
		},
		{
			name: "unique non-default target in default collection selected by legacy fallback",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/custom": {collection: defCol, attrs: map[string]string{"service": service, "username": account, "target": "custom"}, secret: []byte("custom-secret")},
				},
			},
			want: "custom-secret",
		},
		{
			name: "unlocked empty default collection proves absence",
			store: syntheticSecretService{
				defaultCollection: defCol,
				items: map[string]syntheticSecretItem{
					"/item/other-collection": {collection: other, attrs: map[string]string{"service": service, "username": account}, secret: []byte("wrong-collection")},
				},
			},
			status: statusCredentials,
			reason: reasonMissingCredential,
		},
		{
			name: "absent default collection alias proves absence",
			store: syntheticSecretService{
				defaultCollection: "/",
			},
			status: statusCredentials,
			reason: reasonMissingCredential,
		},
		{
			name: "locked empty default collection fails closed",
			store: syntheticSecretService{
				defaultCollection: defCol,
				lockedCollections: map[string]bool{defCol: true},
			},
			status: statusUnsupported,
			reason: keyringUnavailable,
		},
		{
			name: "transport error fails closed as unavailable",
			store: syntheticSecretService{
				err: errors.New("session bus unavailable"),
			},
			status: statusUnsupported,
			reason: keyringUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			got, fail := readCodexSecretService(t.Context(), t.Context(), &store, service, account)
			assert.Equal(t, tc.status, fail.status)
			assert.Equal(t, tc.reason, fail.reason)
			assert.Equal(t, tc.want, string(got))
		})
	}

	// Definite Secret Service absence lets Codex auto mode fall back to auth.json,
	// whereas ambiguous or unavailable Secret Service fails closed.
	home := t.TempDir()
	fileAuth := codexCredentialFixture("fallback-workspace")
	writeFixture(t, filepath.Join(home, authFilename), fileAuth)
	settings := codexSettings{home: home, store: "auto"}
	emptyUnlocked := &syntheticSecretService{defaultCollection: defCol}
	raw, fail := codexStoredCredential(t.Context(), settings, func(ctx context.Context, svc, acct string) ([]byte, failure) {
		return readCodexSecretService(ctx, ctx, emptyUnlocked, svc, acct)
	})
	require.Empty(t, fail.status)
	assert.Equal(t, fileAuth, string(raw))

	lockedCol := &syntheticSecretService{defaultCollection: defCol, lockedCollections: map[string]bool{defCol: true}}
	raw, fail = codexStoredCredential(t.Context(), settings, func(ctx context.Context, svc, acct string) ([]byte, failure) {
		return readCodexSecretService(ctx, ctx, lockedCol, svc, acct)
	})
	assert.Empty(t, raw)
	assert.Equal(t, keyringUnavailable, fail.reason)
}

func isolateCredentialSeams(t *testing.T) {
	t.Helper()
	useClaudeManagedSettings(t, "")
	origCodexSys, origClaudeKR, origCodexKR, origAgyKR := codexSystemConfigPath, isolatedClaudeKeyringRead, isolatedCodexKeyringRead, antigravityKeyringRead
	codexSystemConfigPath = ""
	isolatedClaudeKeyringRead = nil
	isolatedCodexKeyringRead = func(context.Context, string, string) ([]byte, failure) { return nil, missingCredentials() }
	antigravityKeyringRead = func(context.Context, string, string) ([]byte, failure) { return nil, missingCredentials() }
	t.Cleanup(func() {
		codexSystemConfigPath, isolatedClaudeKeyringRead, isolatedCodexKeyringRead, antigravityKeyringRead = origCodexSys, origClaudeKR, origCodexKR, origAgyKR
	})
}

func syntheticJWT(claims string) string {
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
}

func writeIsolatedFixture(t *testing.T, root, home, rel, body string) string {
	t.Helper()
	if rel == "" {
		return ""
	}
	dst := filepath.Join(root, strings.TrimPrefix(rel, "root/"))
	if strings.HasPrefix(rel, "home/") {
		dst = filepath.Join(home, strings.TrimPrefix(rel, "home/"))
	}
	writeFixture(t, dst, body)
	return dst
}

func TestSelectIsolatedCredentialMinimalPayloads(t *testing.T) {
	isolateCredentialSeams(t)
	now := fixedTime()
	freshRFC := now.Add(2 * time.Hour).Format(time.RFC3339)
	earlierRFC := now.Add(30 * time.Minute).Format(time.RFC3339)
	earlierJWT := syntheticJWT(fmt.Sprintf(`{"exp":%d}`, now.Add(30*time.Minute).Unix()))
	freshMillis := now.Add(2 * time.Hour).UnixMilli()
	freshJWT := syntheticJWT(fmt.Sprintf(`{"exp":%d}`, now.Add(2*time.Hour).Unix()))
	idJWT := syntheticJWT(`{"https://api.openai.com/auth":{"chatgpt_account_id":"ws-1"}}`)
	grokTwoSlots := fmt.Sprintf(`{"https://auth.x.ai::cli-a":{"auth_mode":"oidc","key":"tok-a","refresh_token":"ref-a","expires_at":%q},"https://auth.x.ai::cli-b":{"auth_mode":"oidc","key":"tok-b","refresh_token":"ref-b","expires_at":%q}}`, freshRFC, freshRFC)

	for _, tc := range []struct {
		name, agent, rel, hostFile, body string
		env                              []string
		extra                            map[string]string
		wantInclude, wantExclude         []string
	}{
		{
			name: "claude strips mcpOAuth refresh and extra keys", agent: agentClaude,
			rel: ".claude/.credentials.json", hostFile: "home/.claude/.credentials.json",
			body:        fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"claude-tok","refreshToken":"claude-ref","refreshTokenExpiresAt":%d,"expiresAt":%d,"scopes":["user:inference"],"subscriptionType":"max"},"mcpOAuth":{"s|1":{"serverUrl":"https://u:p@mcp.test?key=mcp-secret","accessToken":"mcp-tok","refreshToken":"mcp-ref"}},"extra":{"apiKey":"sk-extra"}}`, freshMillis, freshMillis),
			wantInclude: []string{"claude-tok", `"subscriptionType":"max"`, fmt.Sprintf(`"expiresAt":%d`, freshMillis)},
			wantExclude: []string{"claude-ref", "refreshToken", "mcpOAuth", "mcp-secret", "mcp-tok", "mcp-ref", "sk-extra"},
		},
		{
			name: "codex strips api key and refresh token", agent: agentCodex,
			rel: ".codex/auth.json", hostFile: "home/.codex/auth.json",
			body:        fmt.Sprintf(`{"auth_mode":"chatgpt","OPENAI_API_KEY":"sk-openai","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"codex-ref","account_id":"ws-1"},"extra":"drop"}`, freshJWT, idJWT),
			wantInclude: []string{freshJWT, idJWT, `"refresh_token":""`, `"last_refresh":"2026-11-26T12:00:00Z"`, `"account_id":"ws-1"`},
			wantExclude: []string{"sk-openai", "OPENAI_API_KEY", "codex-ref", "drop"},
		},
		{
			name: "antigravity unified wins over legacy and strips refresh", agent: agentAntigravity,
			rel: ".agy/antigravity-cli/antigravity-oauth-token-unified", hostFile: "root/.agy/antigravity-cli/antigravity-oauth-token-unified",
			body:        fmt.Sprintf(`{"auth_method":"consumer","unified":true,"id_token_email":"u@example.test","token":{"access_token":"agy-new","refresh_token":"agy-ref","expiry":%q},"extra":"drop"}`, freshRFC),
			extra:       map[string]string{"root/.agy/antigravity-cli/antigravity-oauth-token": fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"agy-old","expiry":%q}}`, freshRFC)},
			wantInclude: []string{"agy-new", `"unified":true`, `"token_type":"Bearer"`},
			wantExclude: []string{"agy-ref", "agy-old", "drop"},
		},
		{
			name: "antigravity legacy file", agent: agentAntigravity,
			rel: ".agy/antigravity-cli/antigravity-oauth-token", hostFile: "root/.agy/antigravity-cli/antigravity-oauth-token",
			body:        fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"agy-leg","refresh_token":"agy-ref","expiry":%q}}`, freshRFC),
			wantInclude: []string{"agy-leg"}, wantExclude: []string{"agy-ref"},
		},
		{
			name: "grok strips unrelated api slot and refresh", agent: agentGrok,
			rel: ".grok/auth.json", hostFile: "root/.grok-config/auth.json",
			body:        fmt.Sprintf(`{"https://auth.x.ai::cli":{"auth_mode":"oidc","key":"grok-tok","refresh_token":"grok-ref","expires_at":%q},"api":{"auth_mode":"api_key","key":"xai-secret"},"https://other.test::x":{"auth_mode":"oidc","key":"other-tok","expires_at":%q}}`, freshRFC, freshRFC),
			wantInclude: []string{"grok-tok", `"https://auth.x.ai::cli"`, `"oidc_client_id":"cli"`},
			wantExclude: []string{"grok-ref", "xai-secret", "other-tok", `"api"`},
		},
		{
			name: "grok explicit client_id selects one of two slots", agent: agentGrok,
			rel: ".grok/auth.json", hostFile: "root/.grok-config/auth.json",
			body: grokTwoSlots, env: []string{"GROK_OIDC_CLIENT_ID=cli-a"},
			wantInclude: []string{"tok-a"}, wantExclude: []string{"tok-b", "ref-a", "ref-b"},
		},
		{
			name: "grok uses earlier jwt expiry when explicit expires_at is later", agent: agentGrok,
			rel: ".grok/auth.json", hostFile: "root/.grok-config/auth.json",
			body:        fmt.Sprintf(`{"https://auth.x.ai::cli":{"auth_mode":"oidc","key":%q,"expires_at":%q}}`, earlierJWT, freshRFC),
			wantInclude: []string{earlierJWT, fmt.Sprintf(`"expires_at":%q`, earlierRFC)},
			wantExclude: []string{freshRFC},
		},
		{
			name: "muse opaque non-refreshable strips extra provider and case sibling", agent: agentMuse,
			rel: ".config/muse/auth.json", hostFile: "home/.config/muse/auth.json",
			body:        `{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","access_token":"muse-tok","api_key":"meta-key","api_base_url":"https://api.meta.ai/v1"},"META":{"access_token":"meta-upper-tok"},"openai":{"api_key":"sk-other"}},"extra":{"secret":"val"}}`,
			wantInclude: []string{"muse-tok", `"schema_version":1`},
			wantExclude: []string{"meta-upper-tok", "meta-key", "sk-other", "openai", "extra", "expires_at"},
		},
		{
			name: "muse refreshable with fresh expiry strips refresh", agent: agentMuse,
			rel: ".config/muse/auth.json", hostFile: "home/xdg/muse/auth.json",
			body:        fmt.Sprintf(`{"providers":{"meta":{"mechanism":"oauth","access_token":"muse-tok2","refresh_token":"muse-ref","expires_at":%q}}}`, freshRFC),
			wantInclude: []string{"muse-tok2", "expires_at"}, wantExclude: []string{"muse-ref"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			env := append([]string{"HOME=" + home}, tc.env...)
			if strings.HasPrefix(tc.hostFile, "home/xdg/") {
				env = append(env, "XDG_CONFIG_HOME="+filepath.Join(home, "xdg"))
			}
			hostPath := writeIsolatedFixture(t, root, home, tc.hostFile, tc.body)
			for rel, body := range tc.extra {
				writeIsolatedFixture(t, root, home, rel, body)
			}
			cred, err := SelectIsolatedCredential(t.Context(), IsolatedCredentialRequest{
				Agent: tc.agent, Project: &config.ProjectConfig{Root: root}, WorkDir: root, Env: env, MinRemaining: 2 * time.Minute, Now: now,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.rel, cred.RelativePath)
			out := string(cred.Data)
			assert.True(t, json.Valid(cred.Data))
			for _, inc := range tc.wantInclude {
				assert.Contains(t, out, inc)
			}
			for _, excl := range tc.wantExclude {
				assert.NotContains(t, out, excl)
			}
			assert.NotContains(t, cred.String(), tc.wantInclude[0])
			assert.NotContains(t, fmt.Sprintf("%#v", cred), tc.wantInclude[0])
			rawAfter, err := os.ReadFile(hostPath) // #nosec G304 -- synthetic test fixture path.
			require.NoError(t, err)
			assert.Equal(t, tc.body, string(rawAfter))
		})
	}
}

func TestSelectIsolatedCredentialResolutionAndStores(t *testing.T) {
	now := fixedTime()
	freshRFC := now.Add(2 * time.Hour).Format(time.RFC3339)
	freshMillis := now.Add(2 * time.Hour).UnixMilli()
	freshJWT := syntheticJWT(fmt.Sprintf(`{"exp":%d}`, now.Add(2*time.Hour).Unix()))
	idJWT := syntheticJWT(`{"https://api.openai.com/auth":{"chatgpt_account_id":"ws-ok"}}`)
	selectCred := func(t *testing.T, agent string, proj *config.ProjectConfig, root, home string, extraEnv ...string) (IsolatedCredential, error) {
		t.Helper()
		return SelectIsolatedCredential(t.Context(), IsolatedCredentialRequest{
			Agent: agent, Project: proj, WorkDir: root, Env: append([]string{"HOME=" + home}, extraEnv...), MinRemaining: 2 * time.Minute, Now: now,
		})
	}

	t.Run("claude secure storage override and keychain reader", func(t *testing.T) {
		isolateCredentialSeams(t)
		root, home, store := t.TempDir(), t.TempDir(), t.TempDir()
		proj := &config.ProjectConfig{Root: root}
		proj.Config.Agents.Claude.LocalConfigDir = ptr(true)
		writeFixture(t, filepath.Join(root, ".claude-config", "settings.json"), fmt.Sprintf(`{"env":{"%s":%q}}`, claudeSecureStorageEnv, store))
		writeFixture(t, filepath.Join(store, claudeCredentials), fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"ss-tok","refreshToken":"ss-ref","expiresAt":%d}}`, freshMillis))
		cred, err := selectCred(t, agentClaude, proj, root, home)
		require.NoError(t, err)
		assert.Equal(t, ".claude/.credentials.json", cred.RelativePath)
		assert.Contains(t, string(cred.Data), "ss-tok")
		assert.NotContains(t, string(cred.Data), "ss-ref")

		isolatedClaudeKeyringRead = func(context.Context, string, string) ([]byte, failure) {
			return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"kc-tok","refreshToken":"kc-ref","expiresAt":%d},"mcpOAuth":{"x":{"accessToken":"mcp-kc"}}}`, freshMillis)), failure{}
		}
		cred, err = selectCred(t, agentClaude, proj, root, home)
		require.NoError(t, err)
		assert.Contains(t, string(cred.Data), "kc-tok")
		assert.NotContains(t, string(cred.Data), "kc-ref")
		assert.NotContains(t, string(cred.Data), "mcp-kc")
	})

	t.Run("codex encrypted vault and auto locked keyring fail closed", func(t *testing.T) {
		isolateCredentialSeams(t)
		root, home := t.TempDir(), t.TempDir()
		codexHome := filepath.Join(home, ".codex")
		writeFixture(t, filepath.Join(codexHome, nativeConfig), "cli_auth_credentials_store = \"keyring\"\nforced_chatgpt_workspace_id = \"ws-ok\"\n[features]\nsecret_auth_storage = true\n")
		authJSON := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"vault-ref","account_id":"ws-ok"}}`, freshJWT, idJWT)
		plain, err := json.Marshal(map[string]any{"version": 1, "secrets": map[string]string{codexVaultEntry: authJSON}})
		require.NoError(t, err)
		writeFixture(t, filepath.Join(codexHome, codexSecretsDirectory, codexVaultFilename), string(encryptVaultFixture(t, plain, "vault-key")))
		isolatedCodexKeyringRead = func(context.Context, string, string) ([]byte, failure) { return []byte("vault-key"), failure{} }
		cred, err := selectCred(t, agentCodex, &config.ProjectConfig{Root: root}, root, home)
		require.NoError(t, err)
		assert.Equal(t, ".codex/auth.json", cred.RelativePath)
		assert.Contains(t, string(cred.Data), freshJWT)
		assert.NotContains(t, string(cred.Data), "vault-ref")

		writeFixture(t, filepath.Join(codexHome, nativeConfig), "cli_auth_credentials_store = \"auto\"\n")
		writeFixture(t, filepath.Join(codexHome, authFilename), fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q}}`, freshJWT))
		isolatedCodexKeyringRead = func(context.Context, string, string) ([]byte, failure) {
			return nil, unsupportedAuth(keyringUnavailable)
		}
		_, err = selectCred(t, agentCodex, &config.ProjectConfig{Root: root}, root, home)
		var credErr *IsolatedCredentialError
		require.ErrorAs(t, err, &credErr)
		assert.Equal(t, keyringUnavailable, credErr.Reason)
	})

	t.Run("antigravity keyring and grok relative path or directory rejection", func(t *testing.T) {
		isolateCredentialSeams(t)
		root, home := t.TempDir(), t.TempDir()
		antigravityKeyringRead = func(context.Context, string, string) ([]byte, failure) {
			return []byte(fmt.Sprintf(`{"auth_method":"consumer","unified":true,"token":{"access_token":"kr-tok","refresh_token":"kr-ref","expiry":%q}}`, freshRFC)), failure{}
		}
		cred, err := selectCred(t, agentAntigravity, &config.ProjectConfig{Root: root}, root, home)
		require.NoError(t, err)
		assert.Equal(t, ".agy/antigravity-cli/antigravity-oauth-token-unified", cred.RelativePath)
		assert.Contains(t, string(cred.Data), "kr-tok")
		assert.NotContains(t, string(cred.Data), "kr-ref")

		writeFixture(t, filepath.Join(root, "custom", "auth.json"), fmt.Sprintf(`{"https://auth.x.ai::cli":{"auth_mode":"oidc","key":"rel-tok","expires_at":%q}}`, freshRFC))
		cred, err = selectCred(t, agentGrok, &config.ProjectConfig{Root: root}, root, home, "GROK_AUTH_PATH=custom/auth.json")
		require.NoError(t, err)
		assert.Contains(t, string(cred.Data), "rel-tok")

		dirPath := filepath.Join(root, "dir-auth")
		require.NoError(t, os.Mkdir(dirPath, 0o700))
		_, err = selectCred(t, agentGrok, &config.ProjectConfig{Root: root}, root, home, "GROK_AUTH_PATH="+dirPath)
		var credErr *IsolatedCredentialError
		require.ErrorAs(t, err, &credErr)
		assert.Equal(t, "credential_file_unreadable", credErr.Reason)
	})
}

func TestSelectIsolatedCredentialFailuresAndSanitizedErrors(t *testing.T) {
	isolateCredentialSeams(t)
	now := fixedTime()
	const secret = "sentinel-secret-999"
	freshRFC := now.Add(2 * time.Hour).Format(time.RFC3339)
	expiringRFC := now.Add(2 * time.Minute).Format(time.RFC3339)
	freshJWT := syntheticJWT(fmt.Sprintf(`{"exp":%d}`, now.Add(2*time.Hour).Unix()))
	expiredJWT := syntheticJWT(fmt.Sprintf(`{"exp":%d}`, now.Add(time.Minute).Unix()))
	pastJWTWithSecret := syntheticJWT(fmt.Sprintf(`{"exp":%d,"sub":%q}`, now.Add(-time.Hour).Unix(), secret))
	otherIDJWT := syntheticJWT(`{"https://api.openai.com/auth":{"chatgpt_account_id":"ws-b"}}`)

	for _, tc := range []struct {
		name, agent, file, body, model, wantReason string
		env                                        []string
		extra                                      map[string]string
	}{
		{"claude missing", agentClaude, "", "", "", reasonMissingCredential, nil, nil},
		{"claude expiring at boundary", agentClaude, "home/.claude/.credentials.json", fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, secret, now.Add(2*time.Minute).UnixMilli()), "", reasonAccessExpired, nil, nil},
		{"claude malformed expiry", agentClaude, "home/.claude/.credentials.json", fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":"bad"}}`, secret), "", "invalid_credentials", nil, nil},
		{"claude api key env", agentClaude, "", "", "", "api_key_or_gateway_token", []string{"ANTHROPIC_API_KEY=" + secret}, nil},
		{"claude inline oauth env", agentClaude, "home/.claude/.credentials.json", fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"ok","expiresAt":%d}}`, now.Add(2*time.Hour).UnixMilli()), "", reasonCustomAuth, []string{"CLAUDE_CODE_OAUTH_TOKEN=" + secret}, nil},
		{"codex legacy api key", agentCodex, "home/.codex/auth.json", fmt.Sprintf(`{"OPENAI_API_KEY":%q,"tokens":{"access_token":%q}}`, secret, freshJWT), "", reasonAPIKey, nil, nil},
		{"codex expiring jwt", agentCodex, "home/.codex/auth.json", fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q}}`, expiredJWT), "", reasonAccessExpired, nil, nil},
		{"codex opaque token", agentCodex, "home/.codex/auth.json", fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q}}`, secret), "", "invalid_credentials", nil, nil},
		{"codex workspace mismatch", agentCodex, "home/.codex/auth.json", fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"account_id":"other"}}`, freshJWT), "", "credential_workspace_mismatch", nil, map[string]string{"home/.codex/config.toml": "forced_chatgpt_workspace_id = \"want\"\n"}},
		{"codex conflicting account_id and id_token", agentCodex, "home/.codex/auth.json", fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"account_id":"ws-a"}}`, freshJWT, otherIDJWT), "", reasonScopeMismatch, nil, nil},
		{"antigravity missing", agentAntigravity, "", "", "", reasonMissingCredential, nil, nil},
		{"antigravity gemini api settings", agentAntigravity, "root/.agy/antigravity-cli/antigravity-oauth-token", fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":%q,"expiry":%q}}`, secret, freshRFC), "", reasonAPIKey, nil, map[string]string{"root/.agy/antigravity-cli/settings.json": `{"modelProvider":"gemini"}`}},
		{"antigravity non-consumer", agentAntigravity, "root/.agy/antigravity-cli/antigravity-oauth-token", fmt.Sprintf(`{"auth_method":"enterprise","token":{"access_token":%q,"expiry":%q}}`, secret, freshRFC), "", reasonCustomAuth, nil, nil},
		{"grok ambiguous slots", agentGrok, "root/.grok-config/auth.json", fmt.Sprintf(`{"https://auth.x.ai::a":{"auth_mode":"oidc","key":%q,"expires_at":%q},"https://auth.x.ai::b":{"auth_mode":"oidc","key":"tok-b","expires_at":%q}}`, secret, freshRFC, freshRFC), "", reasonAmbiguousSlot, nil, nil},
		{"grok client id mismatch", agentGrok, "root/.grok-config/auth.json", fmt.Sprintf(`{"https://auth.x.ai::a":{"auth_mode":"oidc","oidc_client_id":"b","key":%q,"expires_at":%q}}`, secret, freshRFC), "", "invalid_credentials", nil, nil},
		{"grok inline env blocked", agentGrok, "root/.grok-config/auth.json", fmt.Sprintf(`{"https://auth.x.ai::a":{"auth_mode":"oidc","key":"ok","expires_at":%q}}`, freshRFC), "", reasonCustomAuth, []string{fmt.Sprintf(`GROK_AUTH={"auth_mode":"oidc","key":%q}`, secret)}, nil},
		{"grok expiring at boundary", agentGrok, "root/.grok-config/auth.json", fmt.Sprintf(`{"https://auth.x.ai::a":{"auth_mode":"oidc","key":%q,"expires_at":%q}}`, secret, expiringRFC), "", reasonAccessExpired, nil, nil},
		{"grok future expires_at with expired jwt key", agentGrok, "root/.grok-config/auth.json", fmt.Sprintf(`{"https://auth.x.ai::a":{"auth_mode":"oidc","key":%q,"expires_at":%q}}`, pastJWTWithSecret, freshRFC), "", reasonAccessExpired, nil, nil},
		{"grok per-model api key", agentGrok, "root/.grok-config/auth.json", fmt.Sprintf(`{"https://auth.x.ai::a":{"auth_mode":"oidc","key":%q,"expires_at":%q}}`, secret, freshRFC), "ext", "model_api_key", nil, map[string]string{"root/.grok-config/config.toml": "[model.ext]\nenv_key = \"X\"\n"}},
		{"muse keychain storage", agentMuse, "home/.config/muse/auth.json", `{"providers":{"meta":{"mechanism":"oauth","storage":"keychain","access_token":"` + secret + `"}}}`, "", keyringUnavailable, nil, nil},
		{"muse refreshable missing expiry", agentMuse, "home/.config/muse/auth.json", fmt.Sprintf(`{"providers":{"meta":{"mechanism":"oauth","access_token":%q,"refresh_token":"ref"}}}`, secret), "", "invalid_credentials", nil, nil},
		{"muse malformed expiry", agentMuse, "home/.config/muse/auth.json", fmt.Sprintf(`{"providers":{"meta":{"mechanism":"oauth","access_token":%q,"expires_at":"bad"}}}`, secret), "", "invalid_credentials", nil, nil},
		{"muse api key mechanism", agentMuse, "home/.config/muse/auth.json", fmt.Sprintf(`{"providers":{"meta":{"mechanism":"api_key","api_key":%q}}}`, secret), "", reasonAPIKey, nil, nil},
		{"muse custom transport", agentMuse, "home/.config/muse/auth.json", fmt.Sprintf(`{"providers":{"meta":{"mechanism":"oauth","access_token":%q}}}`, secret), "", reasonCustomEndpoint, nil, map[string]string{"home/.config/muse/settings.json": `{"endpoint_transport":{"url":"https://proxy.test"}}`}},
		{"muse uppercase sibling only", agentMuse, "home/.config/muse/auth.json", fmt.Sprintf(`{"schema_version":1,"providers":{"META":{"mechanism":"oauth","access_token":%q}}}`, secret), "", reasonMissingCredential, nil, nil},
		{"unsupported agent", "copilot", "", "", "", "provider_not_supported", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			writeIsolatedFixture(t, root, home, tc.file, tc.body)
			for rel, body := range tc.extra {
				writeIsolatedFixture(t, root, home, rel, body)
			}
			_, err := SelectIsolatedCredential(t.Context(), IsolatedCredentialRequest{
				Agent: tc.agent, Project: &config.ProjectConfig{Root: root}, WorkDir: root,
				Env: append([]string{"HOME=" + home}, tc.env...), Model: tc.model, MinRemaining: 2 * time.Minute, Now: now,
			})
			var credErr *IsolatedCredentialError
			require.ErrorAs(t, err, &credErr)
			assert.Equal(t, tc.wantReason, credErr.Reason)
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, fmt.Sprintf("%#v", err), secret)
		})
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := SelectIsolatedCredential(canceled, IsolatedCredentialRequest{Agent: agentCodex, Project: &config.ProjectConfig{Root: t.TempDir()}})
	require.Error(t, err)
	_, err = SelectIsolatedCredential(t.Context(), IsolatedCredentialRequest{Agent: agentCodex})
	require.Error(t, err)
	_, err = SelectIsolatedCredential(t.Context(), IsolatedCredentialRequest{Agent: agentCodex, Project: &config.ProjectConfig{Root: t.TempDir()}, MinRemaining: -time.Second})
	require.Error(t, err)
}
