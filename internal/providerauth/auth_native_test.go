package providerauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/providerenv"
)

const fakeToken = "fixture-token"

func fixedTime() time.Time { return time.Date(2026, time.November, 26, 12, 0, 0, 0, time.UTC) }

func writeFixture(t *testing.T, target, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
	require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
}

func codexCredentialFixture(account string) string {
	return `{"auth_mode":"chatgpt","tokens":{"access_token":"fixture-token","account_id":"` + account + `"}}`
}

func quotaFixtureJWT(at time.Time) string {
	claims := fmt.Sprintf(`{"exp":%d}`, at.Unix())
	return "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture"
}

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
	readKey := func(_ context.Context, service, account string) ([]byte, Failure) {
		sum := sha256.Sum256([]byte(canonical))
		assert.Equal(t, "codex", service)
		assert.Equal(t, fmt.Sprintf("secrets|%x", sum[:8]), account)
		return []byte(key), Failure{}
	}
	raw, fail := codexStoredCredential(t.Context(), settings, readKey)
	require.Empty(t, fail.Status)
	auth, _, fail := parseCodexCredential(raw)
	require.Empty(t, fail.Status)
	assert.Equal(t, "vault-workspace", auth.Account)
	retained, err := readBoundedFile(vault)
	require.NoError(t, err)
	assert.Equal(t, ciphertext, retained)

	t.Run("relative detached path", func(t *testing.T) {
		t.Chdir(link)
		auth, fail := testCredentialHost(t, readKey).load(t.Context(), Request{
			Agent: agentCodex, File: filepath.Join(codexSecretsDirectory, codexVaultFilename),
		})
		require.Empty(t, fail.Status)
		assert.Equal(t, "vault-workspace", auth.Account)
		assert.Nil(t, auth.native)
	})

	raw, fail = codexStoredCredential(t.Context(), settings, func(context.Context, string, string) ([]byte, Failure) {
		return nil, missingCredentials()
	})
	assert.Empty(t, raw)
	assert.Equal(t, codexVaultUnavailable, fail.Reason)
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
			assert.Equal(t, tc.reason, fail.Reason)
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
	assert.Equal(t, "codex_vault_work_factor_unsupported", fail.Reason)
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
		{name: "API key", env: "META_API_KEY=fixture", reason: ReasonAPIKey},
		{name: "endpoint", env: "MUSE_API_BASE_URL=https://example.test", reason: reasonCustomEndpoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := credentialSource{host: testCredentialHost(t, missingKeyring), env: []string{"XDG_CONFIG_HOME=" + xdg, tc.env}}
			if tc.linux {
				s.host.museKeyring = nil
			}
			if tc.detached {
				s.file = path
			}
			_, fail := museCredential(s)
			assert.Equal(t, tc.reason, fail.Reason)
		})
	}
}

func TestQuotaMuseKeychainAPIKey(t *testing.T) {
	xdg := t.TempDir()
	writeFixture(t, filepath.Join(xdg, agentMuse, authFilename), `{"providers":{"meta":{"mechanism":"api_key","storage":"keychain"}}}`)
	_, fail := museCredential(credentialSource{host: testCredentialHost(t, missingKeyring), env: []string{"XDG_CONFIG_HOME=" + xdg}})
	assert.Equal(t, StatusNonSubscription, fail.Status)
	assert.Equal(t, ReasonAPIKey, fail.Reason)
	assert.Equal(t, ptr(false), fail.Reauth)
}

func TestMuseKeychainRunNative(t *testing.T) {
	host := testCredentialHost(t, missingKeyring)
	const usage = `{"schemaVersion":1,"allowance":{"tier":"power"}}`
	req, attempts := renewalTestRequest(t, agentMuse, agentMuse, ".config/muse/auth.json", museMetadata, "")
	req.Env = providerenv.SetUniqueEnv(req.Env, "HOME", filepath.Join(req.WorkDir, "missing"))
	req.Env = append(req.Env, "HTTPS_PROXY=fixture", "MUSE_NO_AUTO_UPDATE=0", "MUSE_LOGIN=1")
	req.Project.Env["AL_TEST_QUOTA_ERROR"] = usage
	auth, fail := host.load(t.Context(), req)
	require.Empty(t, fail.Status)
	require.Empty(t, auth.token)
	require.Nil(t, auth.expires)
	require.NotNil(t, auth.native)
	assert.Equal(t, host.osUserHome(), auth.native.lockDir)
	assert.Equal(t, localIdentity(agentMuse, "local@example.test", ""), auth.Identity)
	release, err := auth.native.lock(t.Context())
	require.NoError(t, err)
	blocked, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, _, err = auth.RunNative(blocked, agentMuse, "usage", "--json")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NoFileExists(t, attempts, "a held renewal lock must keep the client from starting")
	release()
	raw, exitCode, err := auth.RunNative(t.Context(), agentMuse, "usage", "--json")
	require.NoError(t, err)
	assert.Zero(t, exitCode)
	assert.FileExists(t, attempts)
	assert.JSONEq(t, usage, string(raw))

	_, _, err = Credential{}.RunNative(t.Context(), agentMuse)
	require.Error(t, err)
	raw, exitCode, err = auth.RunNative(t.Context(), "/bin/sh", "-c", "printf partial; exit 3")
	require.NoError(t, err)
	assert.Equal(t, 3, exitCode)
	assert.Equal(t, "partial", string(raw))
	raw, _, err = auth.RunNative(t.Context(), "/bin/sh", "-c", "printf partial; kill -TERM $$")
	require.Error(t, err)
	assert.Empty(t, raw)
}

func TestLoadMatchesLoginKeysExactly(t *testing.T) {
	file := filepath.Join(t.TempDir(), authFilename)
	for _, tc := range []struct{ agent, body, token, reason string }{
		{agentMuse, `{"providers":{"meta":{"mechanism":"oauth","access_token":"selected"},"META":{"access_token":"other"}}}`, "selected", ""},
		{agentClaude, `{"claudeAiOauth":{"accessToken":"selected","ACCESSTOKEN":"other"}}`, "", "invalid_credentials"},
		{agentCodex, `{"tokens":{"access_token":"selected"},"TOKENS":{"access_token":"other"}}`, "", ReasonCredentialScopeMismatch},
		{agentCodex, `{"tokens":{"access_token":"replaced"},"tokens":{}}`, "", "invalid_credentials"},
		{agentCodex, `{"tokens":{"access_token":"replaced"},"tokens":null}`, "", "invalid_credentials"},
		{agentCodex, `{"auth_mode":"apikey","OPENAI_API_KEY":"fixture","tokens":null}`, "", ReasonAPIKey},
		{agentAntigravity, `{"auth_method":"enterprise","token":null}`, "", reasonCustomAuth},
		{agentClaude, `{"claudeAiOauth":{"accessToken":"replaced","accessToken":null}}`, "", reasonMissingCredential},
	} {
		writeFixture(t, file, tc.body)
		auth, fail := Load(t.Context(), Request{Agent: tc.agent, File: file})
		assert.Equal(t, tc.reason, fail.Reason, tc.agent)
		assert.Equal(t, tc.token, auth.Token(), tc.agent)
	}
}

func TestGrokHomeSelection(t *testing.T) {
	work := t.TempDir()
	home, link := filepath.Join(work, "user"), filepath.Join(work, "link")
	t.Setenv("HOME", home)
	stored := filepath.Join(home, ".grok", authFilename)
	writeFixture(t, stored, `{"https://auth.x.ai::client":{"key":"fixture-token","auth_mode":"oidc"}}`)
	// The kernel resolves link/.. to home, while lexical cleaning would yield work.
	require.NoError(t, os.Symlink(filepath.Dir(stored), link))
	req := Request{Agent: agentGrok, Project: &config.ProjectConfig{Root: work}, WorkDir: work}
	for _, test := range []struct{ settings, token, reason string }{
		{"", fakeToken, ""},
		{"[endpoints]\ndeployment_key = 'fixture'\n", "", reasonCustomEndpoint},
	} {
		writeFixture(t, filepath.Join(home, ".grok", nativeConfig), test.settings)
		for _, env := range []string{"HOME=user", "HOME=" + link + "/..", "GROK_HOME=" + link + "/../.grok", "HOME= ", "UNRELATED="} {
			req.Env = []string{env}
			auth, fail := Load(t.Context(), req)
			assert.Equal(t, test.reason, fail.Reason, env)
			assert.Equal(t, test.token, auth.Token(), env)
		}
	}
	// The kernel cannot traverse a missing directory, so neither file is in use.
	req.Env = []string{"GROK_HOME=" + home + "/missing/../.grok"}
	_, fail := Load(t.Context(), req)
	assert.Equal(t, reasonMissingCredential, fail.Reason)

	require.NoError(t, os.Symlink(stored, filepath.Join(home, "login.json")))
	_, entry := GrokAuthPaths([]string{"GROK_AUTH_PATH=link/../login.json"}, work)
	info, err := os.Lstat(entry)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSymlink, info.Mode().Type(), entry)
	t.Setenv("HOME", "")
	_, entry = GrokAuthPaths([]string{"HOME= "}, work)
	assert.Empty(t, entry)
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
			status: StatusUnsupported,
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
			status: StatusUnsupported,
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
			status: StatusUnsupported,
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
			status: StatusUnsupported,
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
			status: StatusUnsupported,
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
			status: StatusCredentialsUnavailable,
			reason: reasonMissingCredential,
		},
		{
			name: "absent default collection alias proves absence",
			store: syntheticSecretService{
				defaultCollection: "/",
			},
			status: StatusCredentialsUnavailable,
			reason: reasonMissingCredential,
		},
		{
			name: "locked empty default collection fails closed",
			store: syntheticSecretService{
				defaultCollection: defCol,
				lockedCollections: map[string]bool{defCol: true},
			},
			status: StatusUnsupported,
			reason: keyringUnavailable,
		},
		{
			name: "transport error fails closed as unavailable",
			store: syntheticSecretService{
				err: errors.New("session bus unavailable"),
			},
			status: StatusUnsupported,
			reason: keyringUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			got, fail := readCodexSecretService(t.Context(), t.Context(), &store, service, account)
			assert.Equal(t, tc.status, fail.Status)
			assert.Equal(t, tc.reason, fail.Reason)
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
	raw, fail := codexStoredCredential(t.Context(), settings, func(ctx context.Context, svc, acct string) ([]byte, Failure) {
		return readCodexSecretService(ctx, ctx, emptyUnlocked, svc, acct)
	})
	require.Empty(t, fail.Status)
	assert.Equal(t, fileAuth, string(raw))

	lockedCol := &syntheticSecretService{defaultCollection: defCol, lockedCollections: map[string]bool{defCol: true}}
	raw, fail = codexStoredCredential(t.Context(), settings, func(ctx context.Context, svc, acct string) ([]byte, Failure) {
		return readCodexSecretService(ctx, ctx, lockedCol, svc, acct)
	})
	assert.Empty(t, raw)
	assert.Equal(t, keyringUnavailable, fail.Reason)
}

func missingKeyring(context.Context, string, string) ([]byte, Failure) {
	return nil, missingCredentials()
}

// testCredentialHost never consults host settings, the OS account home or keyrings.
func testCredentialHost(t *testing.T, read keyringReader) credentialHost {
	t.Helper()
	dir := t.TempDir()
	h := credentialHost{
		codexSystemConfig:     filepath.Join(dir, nativeConfig),
		claudeManagedSettings: filepath.Join(dir, "managed-settings.json"),
		osUserHome:            func() string { return dir },
		claudeKeyring:         read,
		museKeyring:           read,
		renewalMaxBudget:      nativeRenewalMaxBudget,
	}
	if read == nil {
		read = missingKeyring
	}
	h.codexKeyring, h.antigravityKeyring = read, read
	return h
}

func TestQuotaAntigravityKeychain(t *testing.T) {
	const unified, legacy = "antigravity-unified", "antigravity"
	check := func(goos string, failures map[string]Failure, reason string, want ...string) {
		t.Helper()
		var calls []string
		read := func(_ context.Context, service, account string) ([]byte, Failure) {
			assert.Equal(t, "gemini", service)
			calls = append(calls, account)
			if fail, ok := failures[account]; ok {
				return nil, fail
			}
			return []byte(account), Failure{}
		}
		raw, fail := readAntigravityKeyring(t.Context(), goos, read)
		assert.Equal(t, want, calls)
		assert.Equal(t, reason, fail.Reason)
		if reason == "" {
			assert.Equal(t, want[len(want)-1], string(raw))
		}
	}
	check(platformDarwin, nil, "", unified)
	check(platformDarwin, map[string]Failure{unified: missingCredentials()}, "", unified, legacy)
	check(platformDarwin, map[string]Failure{unified: unsupportedAuth(keyringUnavailable)}, keyringUnavailable, unified)
	check(platformDarwin, map[string]Failure{unified: missingCredentials(), legacy: missingCredentials()}, reasonMissingCredential, unified, legacy)
	check("linux", nil, "", legacy)
}

func TestSelectIsolatedCredential(t *testing.T) {
	const (
		secret     = "sentinel-secret-999"
		invalid    = "invalid_credentials"
		claudeFile = "home/.claude/.credentials.json"
		codexFile  = "home/.codex/auth.json"
		agyFile    = "root/.agy/antigravity-cli/antigravity-oauth-token"
		grokFile   = "home/.grok/auth.json"
		museFile   = "home/.config/muse/auth.json"
	)
	type files = map[string]string
	t.Setenv("PATH", t.TempDir()) // No installed client may renew these fixtures.
	now := fixedTime()
	fresh, soon, boundary := now.Add(2*time.Hour), now.Add(30*time.Minute), now.Add(2*time.Minute)
	freshRFC, freshJWT := fresh.Format(time.RFC3339), quotaFixtureJWT(fresh)
	threeMinuteJWT := quotaFixtureJWT(now.Add(3 * time.Minute))
	idToken := func(account string) string {
		return "a." + base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"`+account+`"}}`)) + ".b"
	}
	claudeLogin := func(token string, expiresAt any) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"claude-ref","refreshTokenExpiresAt":4102444800000,"expiresAt":%v,"scopes":["user:inference"],"subscriptionType":"max","subscriptionTypeSource":"src-drop","accountUuid":"acct-drop","organizationUuid":"org-drop"},"mcpOAuth":{"s|1":{"serverUrl":"https://u:p@mcp.test?key=mcp-secret","accessToken":"mcp-tok","refreshToken":"mcp-ref"}},"extra":{"apiKey":"sk-extra"}}`, token, expiresAt)
	}
	codexLogin := func(access, tokens string) string {
		return fmt.Sprintf(`{"auth_mode":"chatgpt","OPENAI_API_KEY":"sk-openai","tokens":{"access_token":%q,"refresh_token":"codex-ref"%s},"extra":"drop"}`, access, tokens)
	}
	threeMinuteLogin := codexLogin(threeMinuteJWT, `,"id_token":"`+idToken("")+`"`)
	agyLogin := func(token, fields string) string {
		return fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":%q,"refresh_token":"agy-ref","expiry":%q},"extra":"drop"%s}`, token, freshRFC, fields)
	}
	grokSlot := func(client, key string, expires time.Time) string {
		return fmt.Sprintf(`"https://auth.x.ai::%s":{"auth_mode":"oidc","key":%q,"refresh_token":"grok-ref","expires_at":%q,"first_name":"GrokFirst","profile_image_asset_id":"img-123","email":"grok@example.test","user_id":"u-1","principal_id":"p-1","team_id":"t-1"}`, client, key, expires.Format(time.RFC3339))
	}
	museLogin := func(meta string) string { return `{"schema_version":1,"providers":{"meta":{` + meta + `}}}` }
	museKeychain := files{museFile: museLogin(`"mechanism":"oauth","storage":"keychain","access_token":"disk-tok","user_email":"kc@example.test","expires_at":"` + freshRFC + `"`)}
	museSecret := func(secret string) keyringReader {
		return func(_ context.Context, service, account string) ([]byte, Failure) {
			assert.Equal(t, "ai.meta.dev.credentials", service)
			assert.Equal(t, "meta", account)
			return []byte(secret), Failure{}
		}
	}

	for _, tc := range []struct {
		name, agent string
		files       files
		env         []string
		keyring     keyringReader
		rel, reason string
		keep, drop  []string
	}{
		{
			name: "claude strips MCP logins, refresh token, and extra keys", agent: agentClaude, rel: ".claude/.credentials.json",
			files: files{claudeFile: claudeLogin("claude-tok", fresh.UnixMilli())},
			keep:  []string{"claude-tok", `"subscriptionType":"max"`, fmt.Sprintf(`"expiresAt":%d`, fresh.UnixMilli())},
			drop:  []string{"claude-ref", "refreshToken", "mcpOAuth", "mcp-secret", "mcp-tok", "mcp-ref", "sk-extra", "src-drop", "acct-drop", "org-drop"},
		},
		{
			name: "codex strips API key and refresh token", agent: agentCodex, rel: ".codex/auth.json",
			files: files{codexFile: codexLogin(freshJWT, `,"account_id":"ws-1","id_token":"`+idToken("ws-1")+`"`)},
			keep:  []string{freshJWT, idToken("ws-1"), `"refresh_token":""`, `"last_refresh":"2026-11-26T12:00:00Z"`, `"account_id":"ws-1"`},
			drop:  []string{"sk-openai", "OPENAI_API_KEY", "codex-ref", "drop"},
		},
		{
			name: "external Codex login with three minutes left", agent: agentCodex, rel: ".codex/auth.json",
			files: files{codexFile: strings.Replace(threeMinuteLogin, "chatgpt", "chatgptAuthTokens", 1)},
			keep:  []string{threeMinuteJWT, "chatgptAuthTokens"}, drop: []string{"codex-ref"},
		},
		{
			name: "Codex login without refresh token with three minutes left", agent: agentCodex, rel: ".codex/auth.json",
			files: files{codexFile: strings.Replace(threeMinuteLogin, "codex-ref", "", 1)},
			keep:  []string{threeMinuteJWT, `"auth_mode":"chatgpt"`},
		},
		{
			name: "antigravity unified wins over legacy and strips refresh", agent: agentAntigravity, rel: ".agy/antigravity-cli/antigravity-oauth-token-unified",
			files: files{agyFile + "-unified": agyLogin("agy-new", `,"unified":true,"id_token_email":"u@example.test"`), agyFile: agyLogin("agy-old", "")},
			keep:  []string{"agy-new", `"unified":true`, `"token_type":"Bearer"`}, drop: []string{"agy-ref", "agy-old", "drop", "id_token_email", "u@example.test"},
		},
		{
			name: "antigravity legacy file", agent: agentAntigravity, rel: ".agy/antigravity-cli/antigravity-oauth-token",
			files: files{agyFile: agyLogin("agy-leg", "")}, keep: []string{"agy-leg"}, drop: []string{"agy-ref"},
		},
		{
			name: "antigravity keyring", agent: agentAntigravity, rel: ".agy/antigravity-cli/antigravity-oauth-token-unified",
			keyring: func(context.Context, string, string) ([]byte, Failure) {
				return []byte(agyLogin("kr-tok", `,"unified":true`)), Failure{}
			},
			keep: []string{"kr-tok"}, drop: []string{"agy-ref"},
		},
		{
			name: "grok strips unrelated API slot and refresh", agent: agentGrok, rel: ".grok/auth.json",
			files: files{grokFile: "{" + grokSlot("cli", "grok-tok", fresh) + `,"api":{"auth_mode":"api_key","key":"xai-secret"},"https://other.test::x":{"auth_mode":"oidc","key":"other-tok"}}`},
			keep:  []string{"grok-tok", `"https://auth.x.ai::cli"`, `"oidc_client_id":"cli"`, `"create_time":"1970-01-01T00:00:00Z"`, `"user_id":"00000000-0000-0000-0000-000000000000"`}, drop: []string{"grok-ref", "xai-secret", "other-tok", `"api"`, "GrokFirst", "img-123", "grok@example.test", "u-1", "p-1", "t-1"},
		},
		{
			name: "grok explicit client ID selects one of two slots", agent: agentGrok, rel: ".grok/auth.json", env: []string{"GROK_OIDC_CLIENT_ID=cli-a"},
			files: files{grokFile: "{" + grokSlot("cli-a", "tok-a", fresh) + "," + grokSlot("cli-b", "tok-b", fresh) + "}"},
			keep:  []string{"tok-a"}, drop: []string{"tok-b", "grok-ref"},
		},
		{
			name: "grok uses earlier JWT expiry when explicit expires_at is later", agent: agentGrok, rel: ".grok/auth.json",
			files: files{grokFile: "{" + grokSlot("cli", quotaFixtureJWT(soon), fresh) + "}"},
			keep:  []string{quotaFixtureJWT(soon), fmt.Sprintf(`"expires_at":%q`, soon.Format(time.RFC3339))}, drop: []string{freshRFC},
		},
		{
			name: "muse opaque non-refreshable strips extra provider and case sibling", agent: agentMuse, rel: ".config/muse/auth.json",
			files: files{museFile: `{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","access_token":"muse-tok","api_key":"meta-key","api_base_url":"https://api.meta.ai/v1","user_full_name":"Muse Full","user_email":"muse@example.test","obtained_via":"device_flow","subs_active":true},"META":{"access_token":"meta-upper-tok"},"openai":{"api_key":"sk-other"}},"extra":{"secret":"val"}}`},
			keep:  []string{"muse-tok", `"schema_version":1`, `"obtained_via":"device_flow"`}, drop: []string{"meta-upper-tok", "meta-key", "sk-other", "openai", "extra", "expires_at", "Muse Full", "muse@example.test", "subs_active"},
		},
		{
			name: "muse refreshable with fresh expiry strips refresh", agent: agentMuse, rel: ".config/muse/auth.json", env: []string{"XDG_CONFIG_HOME=xdg"},
			files: files{"root/xdg/muse/auth.json": museLogin(fmt.Sprintf(`"mechanism":"oauth","access_token":"muse-tok2","refresh_token":"muse-ref","expires_at":%q`, freshRFC))},
			keep:  []string{"muse-tok2", "expires_at"}, drop: []string{"muse-ref"},
		},
		{
			name: "muse Keychain projects minimal file login", agent: agentMuse, rel: ".config/muse/auth.json",
			files: museKeychain, keyring: museSecret(`{"secret_schema_version":1,"access_token":"kc-tok","refresh_token":"kc-ref","api_key":"kc-key"}`),
			keep: []string{"kc-tok", `"expires_at":"` + freshRFC + `"`}, drop: []string{"disk-tok", "kc-ref", "kc-key", "storage", "kc@example.test"},
		},
		{
			name: "grok numeric epoch expires_at stays integer", agent: agentGrok, rel: ".grok/auth.json",
			files: files{grokFile: fmt.Sprintf(`{"https://auth.x.ai::cli":{"auth_mode":"oidc","key":"grok-num","expires_at":%d}}`, fresh.Unix())},
			keep:  []string{"grok-num", fmt.Sprintf(`"expires_at":%d`, fresh.Unix())},
			drop:  []string{freshRFC},
		},
		{
			name: "muse numeric epoch expires_at stays integer", agent: agentMuse, rel: ".config/muse/auth.json",
			files: files{museFile: museLogin(fmt.Sprintf(`"mechanism":"oauth","access_token":"muse-num","refresh_token":"muse-ref","expires_at":%d`, fresh.Unix()))},
			keep:  []string{"muse-num", fmt.Sprintf(`"expires_at":%d`, fresh.Unix())},
			drop:  []string{freshRFC, "muse-ref"},
		},
		{name: "claude missing", agent: agentClaude, reason: reasonMissingCredential},
		{name: "claude noncanonical field casing", agent: agentClaude, files: files{claudeFile: fmt.Sprintf(`{"claudeAiOauth":{"ACCESSTOKEN":%q,"expiresAt":%d}}`, secret, fresh.UnixMilli())}, reason: invalid},
		{name: "claude casing collision", agent: agentClaude, files: files{claudeFile: fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"ok","ACCESSTOKEN":%q,"expiresAt":%d}}`, secret, fresh.UnixMilli())}, reason: invalid},
		{name: "claude profile-only scope", agent: agentClaude, files: files{claudeFile: fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d,"scopes":["user:profile"]}}`, secret, fresh.UnixMilli())}, reason: ReasonOAuthScopeUnavailable},
		{name: "claude expiring at boundary", agent: agentClaude, files: files{claudeFile: claudeLogin(secret, boundary.UnixMilli())}, reason: ReasonAccessTokenExpired},
		{name: "claude expiring at boundary in RFC 3339", agent: agentClaude, files: files{claudeFile: claudeLogin(secret, strconv.Quote(boundary.Format(time.RFC3339)))}, reason: ReasonAccessTokenExpired},
		{name: "claude malformed expiry", agent: agentClaude, files: files{claudeFile: claudeLogin(secret, `"bad"`)}, reason: invalid},
		{name: "claude inline OAuth env", agent: agentClaude, files: files{claudeFile: claudeLogin("ok", fresh.UnixMilli())}, env: []string{"CLAUDE_CODE_OAUTH_TOKEN=" + secret}, reason: reasonCustomAuth},
		{name: "codex missing id_token", agent: agentCodex, files: files{codexFile: codexLogin(freshJWT, `,"account_id":"ws-1"`)}, reason: invalid},
		{name: "codex malformed id_token", agent: agentCodex, files: files{codexFile: codexLogin(freshJWT, `,"id_token":"not-a-jwt"`)}, reason: invalid},
		{name: "codex tokens casing collision", agent: agentCodex, files: files{codexFile: fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"account_id":"ws-a","id_token":%q},"TOKENS":{"access_token":%q,"account_id":"ws-b","id_token":%q}}`, freshJWT, idToken("ws-a"), freshJWT, idToken("ws-b"))}, reason: ReasonCredentialScopeMismatch},
		{name: "codex replaced token set", agent: agentCodex, files: files{codexFile: strings.TrimSuffix(codexLogin(freshJWT, `,"id_token":"`+idToken("")+`"`), "}") + `,"tokens":{}}`}, reason: invalid},
		{name: "antigravity replaced token", agent: agentAntigravity, files: files{agyFile: agyLogin(secret, `,"token":{}`)}, reason: invalid},
		{name: "codex expiring JWT", agent: agentCodex, files: files{codexFile: codexLogin(quotaFixtureJWT(boundary), `,"id_token":"`+idToken("")+`"`)}, reason: ReasonAccessTokenExpired},
		{name: "codex expiring JWT without id_token", agent: agentCodex, files: files{codexFile: codexLogin(quotaFixtureJWT(boundary), "")}, reason: invalid},
		{name: "codex opaque token", agent: agentCodex, files: files{codexFile: codexLogin(secret, `,"id_token":"`+idToken("")+`"`)}, reason: invalid},
		{name: "codex conflicting account_id and id_token", agent: agentCodex, files: files{codexFile: codexLogin(freshJWT, `,"account_id":"ws-a","id_token":"`+idToken("ws-b")+`"`)}, reason: ReasonCredentialScopeMismatch},
		{name: "grok null auth file stays invalid with ambient API key", agent: agentGrok, files: files{grokFile: "null"}, env: []string{"XAI_API_KEY=" + secret}, reason: invalid},
		{name: "grok ambiguous slots", agent: agentGrok, files: files{grokFile: "{" + grokSlot("a", secret, fresh) + "," + grokSlot("b", "tok-b", fresh) + "}"}, reason: reasonAmbiguousSlot},
		{name: "grok valid plus mismatched slot stays ambiguous in isolation", agent: agentGrok, files: files{grokFile: "{" + grokSlot("valid", secret, fresh) + `,"https://auth.x.ai::stale":{"auth_mode":"oidc","oidc_client_id":"other","key":"stale-tok","expires_at":"` + freshRFC + `"}}`}, reason: reasonAmbiguousSlot},
		{name: "grok client ID mismatch", agent: agentGrok, files: files{grokFile: `{"https://auth.x.ai::a":{"auth_mode":"oidc","oidc_client_id":"b","key":"` + secret + `","expires_at":"` + freshRFC + `"}}`}, reason: invalid},
		{name: "grok inline env blocked", agent: agentGrok, files: files{grokFile: "{" + grokSlot("a", "ok", fresh) + "}"}, env: []string{`GROK_AUTH={"auth_mode":"oidc","key":"` + secret + `"}`}, reason: reasonCustomAuth},
		{name: "grok future expires_at with expired JWT key", agent: agentGrok, files: files{grokFile: "{" + grokSlot("a", quotaFixtureJWT(now.Add(-time.Hour)), fresh) + "}"}, reason: ReasonAccessTokenExpired},
		{
			name: "muse Keychain hex output", agent: agentMuse, rel: ".config/muse/auth.json",
			files: museKeychain, keyring: museSecret(hex.EncodeToString([]byte(`{"access_token":"kc-hex","refresh_token":"kc-ref"}`))),
			keep: []string{"kc-hex"}, drop: []string{"kc-ref"},
		},
		{name: "muse keychain opaque token without expiry", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"oauth","storage":"keychain"`)}, keyring: museSecret(`{"access_token":"` + secret + `"}`), reason: invalid},
		{name: "codex forced ChatGPT login conflicts with API key", agent: agentCodex, files: files{codexFile: codexLogin(freshJWT, ""), "home/.codex/config.toml": `forced_login_method = "chatgpt"`}, env: []string{"CODEX_API_KEY=" + secret}, reason: "codex_login_method_conflict"},
		{name: "muse keychain empty secret ignores disk token", agent: agentMuse, files: museKeychain, keyring: museSecret("{}"), reason: invalid},
		{name: "muse keychain forced file backend", agent: agentMuse, files: museKeychain, env: []string{"TBH_CREDENTIAL_BACKEND=file"}, keyring: museSecret(`{"access_token":"kc-tok"}`), reason: keyringUnavailable},
		{name: "muse keychain unsupported secret schema", agent: agentMuse, files: museKeychain, keyring: museSecret(`{"secret_schema_version":2,"access_token":"` + secret + `"}`), reason: reasonCustomAuth},
		{name: "muse keychain API-key-only secret", agent: agentMuse, files: museKeychain, keyring: museSecret(`{"secret_schema_version":1,"api_key":"` + secret + `"}`), reason: ReasonAPIKey},
		{name: "muse keychain expiring login", agent: agentMuse, files: museKeychain, keyring: museSecret(`{"access_token":"` + quotaFixtureJWT(boundary) + `"}`), reason: ReasonAccessTokenExpired},
		{name: "muse keychain storage", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"oauth","storage":"keychain","access_token":"` + secret + `"`)}, reason: keyringUnavailable},
		{name: "muse refreshable missing expiry", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"oauth","refresh_token":"ref","access_token":"` + secret + `"`)}, reason: invalid},
		{name: "muse API key mechanism", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"api_key","api_key":"` + secret + `"`)}, reason: ReasonAPIKey},
		{name: "muse custom transport", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"oauth","access_token":"` + secret + `"`), "home/.config/muse/settings.json": `{"endpoint_transport":{"url":"https://proxy.test"}}`}, reason: reasonCustomEndpoint},
		{name: "muse uppercase sibling only", agent: agentMuse, files: files{museFile: `{"schema_version":1,"providers":{"META":{"mechanism":"oauth","access_token":"` + secret + `"}}}`}, reason: reasonMissingCredential},
		{name: "muse noncanonical field casing", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"oauth","ACCESS_TOKEN":` + fmt.Sprintf("%q", secret))}, reason: invalid},
		{name: "muse field casing collision", agent: agentMuse, files: files{museFile: museLogin(`"mechanism":"oauth","access_token":"selected","ACCESS_TOKEN":` + fmt.Sprintf("%q", secret))}, reason: invalid},
		{name: "unsupported agent", agent: "copilot", reason: "provider_not_supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := testCredentialHost(t, tc.keyring)
			dir := t.TempDir()
			root, home := filepath.Join(dir, "root"), filepath.Join(dir, "home")
			require.NoError(t, os.MkdirAll(root, 0o700))
			for rel, body := range tc.files {
				writeFixture(t, filepath.Join(dir, rel), body)
			}
			cred, err := host.selectIsolatedCredential(t.Context(), IsolatedCredentialRequest{
				Agent: tc.agent, Project: &config.ProjectConfig{Root: root}, WorkDir: root,
				Env: append([]string{"HOME=" + home}, tc.env...), MinRemaining: 2 * time.Minute, Now: now,
			})
			for rel, body := range tc.files {
				after, readErr := os.ReadFile(filepath.Join(dir, rel)) // #nosec G304 -- synthetic test fixture path.
				require.NoError(t, readErr)
				assert.Equal(t, body, string(after))
			}
			if tc.reason != "" {
				var failed *IsolatedCredentialError
				require.ErrorAs(t, err, &failed)
				assert.Equal(t, tc.reason, failed.Reason)
				assert.NotContains(t, fmt.Sprintf("%v %#v", err, err), secret)
				needsLogin := tc.reason == invalid || tc.reason == reasonMissingCredential || tc.reason == ReasonCredentialScopeMismatch || tc.reason == ReasonAccessTokenExpired && tc.agent == agentMuse
				assert.Equal(t, needsLogin, failed.IsAuthRequired())
				if tc.reason == ReasonAccessTokenExpired && !needsLogin {
					assert.ErrorContains(t, err, "client executable not found")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.rel, cred.RelativePath)
			data := cred.Bytes()
			assert.True(t, json.Valid(data))
			for _, want := range tc.keep {
				assert.Contains(t, string(data), want)
			}
			for _, unwanted := range tc.drop {
				assert.NotContains(t, string(data), unwanted)
			}
			jsonBytes, err := json.Marshal(cred)
			require.NoError(t, err)
			var logBuf bytes.Buffer
			slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("selected", "cred", cred)
			for _, serialized := range []string{fmt.Sprintf("%v %+v %#v %s %d", cred, cred, cred, cred, cred), string(jsonBytes), logBuf.String()} {
				assert.NotContains(t, serialized, tc.keep[0])
			}
		})
	}

	// Ordinary host Grok selection skips an unrelated mismatched slot when one valid login exists.
	dir := t.TempDir()
	root, home := filepath.Join(dir, "root"), filepath.Join(dir, "home")
	require.NoError(t, os.MkdirAll(root, 0o700))
	writeFixture(t, filepath.Join(dir, grokFile), "{"+grokSlot("valid", "grok-valid", fresh)+`,"https://auth.x.ai::stale":{"auth_mode":"oidc","oidc_client_id":"other","key":"stale-tok","expires_at":"`+freshRFC+`"}}`)
	hostAuth, hostFail := Load(t.Context(), Request{Agent: agentGrok, Project: &config.ProjectConfig{Root: root}, WorkDir: root, Env: []string{"HOME=" + home}})
	assert.Empty(t, hostFail.Status)
	assert.Equal(t, "grok-valid", hostAuth.Token())

	req := IsolatedCredentialRequest{Agent: agentClaude, Project: &config.ProjectConfig{Root: root}, WorkDir: root, Env: []string{"HOME=" + home}}
	for _, bad := range []IsolatedCredentialRequest{{Agent: agentClaude}, {Agent: agentClaude, Project: req.Project, MinRemaining: -time.Second}} {
		_, err := SelectIsolatedCredential(t.Context(), bad)
		require.Error(t, err)
	}

	assert.True(t, (&IsolatedCredentialError{Status: StatusLoginExpired}).IsAuthRequired())

	// A lookup cancelled while reading the keyring stops without falling back to disk.
	writeFixture(t, filepath.Join(home, ".claude", claudeCredentials), claudeLogin(secret, fresh.UnixMilli()))
	ctx, cancel := context.WithCancel(t.Context())
	host := testCredentialHost(t, func(context.Context, string, string) ([]byte, Failure) {
		cancel()
		return nil, missingCredentials()
	})
	_, claudeFail := claudeCredential(ctx, credentialSource{host: host, root: root, workDir: root, env: req.Env})
	assert.Equal(t, ReasonCanceled, claudeFail.Reason)
	_, err := host.selectIsolatedCredential(ctx, req)
	require.ErrorIs(t, err, context.Canceled)
	var failed *IsolatedCredentialError
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, ReasonCanceled, failed.Reason)

	writeFixture(t, filepath.Join(dir, museFile), museKeychain[museFile])
	req.Agent = agentMuse
	ctx, cancel = context.WithCancel(t.Context()) // The keyring stub cancels the current lookup.
	defer cancel()
	_, err = host.selectIsolatedCredential(ctx, req)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, ReasonCanceled, failed.Reason)
	assert.False(t, failed.IsAuthRequired())
}

func TestAuthUsesLaunchEnvironmentWithoutCreatingHomes(t *testing.T) {
	host := testCredentialHost(t, nil)
	root := t.TempDir()
	foreign := t.TempDir()
	foreignGrok := t.TempDir()
	project := &config.ProjectConfig{Root: root}
	project.Config.Agents.Codex.LocalConfigDir = ptr(true)
	project.Config.Agents.Claude.LocalConfigDir = ptr(true)
	project.Config.Agents.Grok.LocalConfigDir = ptr(true)
	codexFile := filepath.Join(foreign, authFilename)
	writeFixture(t, codexFile, codexCredentialFixture("foreign"))
	modelAuthFile := filepath.Join(foreignGrok, nativeConfig)
	writeFixture(t, modelAuthFile, "[model.external]\nenv_key = 'OTHER_API_KEY'\n")
	grokFile := filepath.Join(foreignGrok, authFilename)
	writeFixture(t, grokFile, `{"https://auth.x.ai::primary":{"key":"fixture-token","auth_mode":"oidc"}}`)
	req := Request{Project: project, WorkDir: root, Env: []string{
		codexHomeEnv + "=" + foreign, "OPENAI_API_KEY=unselected",
		"GROK_HOME=" + foreignGrok, "XAI_API_KEY=unselected", "GEMINI_API_KEY=unselected",
	}}
	req.Agent = agentCodex
	auth, fail := host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Equal(t, "foreign", auth.Account)
	assert.NoDirExists(t, filepath.Join(root, ".codex"))

	req.Agent = agentGrok
	auth, fail = host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Equal(t, fakeToken, auth.Token())
	req.ConfiguredModel = "external"
	_, fail = host.load(t.Context(), req)
	assert.Equal(t, StatusNonSubscription, fail.Status)
	assert.NoDirExists(t, filepath.Join(root, ".grok-config"))
	req.Agent, req.ConfiguredModel = agentClaude, ""
	_, fail = host.load(t.Context(), req)
	assert.Equal(t, reasonMissingCredential, fail.Reason)
	assert.NoDirExists(t, filepath.Join(root, ".claude-config"))

	agy := filepath.Join(root, ".agy", agyProfileDirectory)
	writeFixture(t, filepath.Join(agy, "antigravity-oauth-token"), `{"auth_method":"consumer","token":{"access_token":"fixture-token"}}`)
	req.Agent = agentAntigravity
	auth, fail = host.load(t.Context(), req)
	assert.Empty(t, fail.Status)
	assert.Equal(t, fakeToken, auth.Token())
	writeFixture(t, filepath.Join(agy, "settings.json"), `{"modelProvider":"gemini"}`)
	_, fail = host.load(t.Context(), req)
	assert.Equal(t, StatusNonSubscription, fail.Status)

	req.Agent = agentCodex
	req.Env = append(req.Env, "CODEX_API_KEY=selected")
	_, fail = host.load(t.Context(), req)
	assert.Equal(t, StatusNonSubscription, fail.Status)
}

func TestExpiredLoginAndAccessToken(t *testing.T) {
	now := fixedTime()
	for _, tc := range []struct {
		name           string
		credential     Credential
		status, reason string
		reauth         *bool
	}{
		{"no renewal", Credential{}, StatusLoginExpired, ReasonExpiredCredentials, ptr(true)},
		{"renewal expired", Credential{refreshable: true, refreshExpires: ptr(now)}, StatusLoginExpired, ReasonExpiredCredentials, ptr(true)},
		{"renewal lifetime known", Credential{refreshable: true, refreshExpires: ptr(now.Add(time.Hour))}, StatusCredentialsUnavailable, ReasonAccessTokenExpired, ptr(false)},
		{"renewal lifetime unknown", Credential{refreshable: true}, StatusCredentialsUnavailable, ReasonAccessTokenExpired, nil},
		{"external token source", Credential{renewalUnknown: true}, StatusCredentialsUnavailable, ReasonAccessTokenExpired, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fail := tc.credential.AuthenticationFailure(ReasonExpiredCredentials, now)
			assert.Equal(t, tc.status, fail.Status)
			assert.Equal(t, tc.reason, fail.Reason)
			assert.Equal(t, tc.reauth, fail.Reauth)
			assert.False(t, fail.Retryable)
		})
	}
}

func TestCappedWriterEnforcesLimitUnderIOCopy(t *testing.T) {
	var w cappedWriter
	_, err := io.Copy(&w, io.LimitReader(strings.NewReader(strings.Repeat("a", maxPayloadSize+1)), int64(maxPayloadSize)+1))
	require.Error(t, err)
	assert.Empty(t, w.Bytes(), "overflow must discard the captured prefix")

	var ok cappedWriter
	n, err := io.Copy(&ok, io.LimitReader(strings.NewReader("fixture"), 7))
	require.NoError(t, err)
	assert.Equal(t, int64(7), n)
	assert.Equal(t, "fixture", string(ok.Bytes()))
}

func TestCredentialFormatRedactsToken(t *testing.T) {
	cred := Credential{token: "sentinel-bearer-secret", Account: "private-account"}
	jsonBytes, err := json.Marshal(cred)
	require.NoError(t, err)
	for _, serialized := range []string{
		fmt.Sprintf("%v %+v %#v %s", cred, cred, cred, cred),
		string(jsonBytes),
	} {
		assert.NotContains(t, serialized, cred.token)
		assert.NotContains(t, serialized, cred.Account)
	}
}

func TestCheckFreshLoginMuseEndpointTransport(t *testing.T) {
	for settings, want := range map[string]string{
		`{}`:                           reasonMissingCredential,
		`{"endpoint_transport":null}`:  "",
		`{"endpoint_transport":{}}`:    "",
		`{"endpoint_transport":broken`: "",
	} {
		dir := t.TempDir()
		writeFixture(t, filepath.Join(dir, "muse", "settings.json"), settings)
		fail := CheckFreshLogin(agentMuse, "", &config.ProjectConfig{Root: dir}, dir, []string{"XDG_CONFIG_HOME=" + dir, "TBH_CREDENTIAL_BACKEND=file"})
		assert.Equal(t, want, fail.Reason, settings)
	}
}
