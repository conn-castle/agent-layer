package quota

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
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
