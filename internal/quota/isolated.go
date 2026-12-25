package quota

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
)

// IsolatedCredentialRequest identifies the native subscription client login to
// select for isolated dispatch.
type IsolatedCredentialRequest struct {
	Agent        string
	Project      *config.ProjectConfig
	WorkDir      string
	Env          []string
	Model        string
	MinRemaining time.Duration
	Now          time.Time
}

// IsolatedCredential holds a client's minimum in-memory subscription login
// material and its location relative to a private home directory. The payload
// is unexported so encoders skip it.
type IsolatedCredential struct {
	RelativePath string
	data         []byte
}

// Bytes returns the projected credential payload.
func (c IsolatedCredential) Bytes() []byte { return c.data }

// Format redacts the payload under every formatting verb.
func (c IsolatedCredential) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "IsolatedCredential{%s, %d bytes}", c.RelativePath, len(c.data))
}

// IsolatedCredentialError reports why isolated credential selection failed
// using only a result status, reason, and renewal outcome, never credential content.
type IsolatedCredentialError struct {
	Agent, Status, Reason string
	renewal               string
	reauth                *bool
	err                   error
}

// Error returns the sanitized failure description.
func (e *IsolatedCredentialError) Error() string {
	message := fmt.Sprintf("%s subscription login cannot be used for isolated dispatch: %s (%s)", e.Agent, e.Status, e.Reason)
	switch {
	case e.renewal != "":
		message += "; could not renew it on the host: " + e.renewal
	case e.IsAuthRequired():
		message += fmt.Sprintf("; sign in to %s on the host", e.Agent)
	}
	return message
}

// Unwrap returns any underlying context cancellation or deadline cause.
func (e *IsolatedCredentialError) Unwrap() error { return e.err }

// IsAuthRequired reports whether the native client needs a new login. An
// explicit no-reauth failure, such as a login method conflict, is not. Neither
// is an expired access token whose renewal did not reach a verdict.
func (e *IsolatedCredentialError) IsAuthRequired() bool {
	if e.reauth != nil {
		return *e.reauth
	}
	return e.Reason != reasonAccessExpired && failure{status: e.Status}.isAuth()
}

// isolatedRenewalTimeout bounds one selection's renewal, including the wait for
// another process renewing the same login.
const isolatedRenewalTimeout = time.Minute

// SelectIsolatedCredential locates the selected native client's subscription
// login using Agent Layer's current credential resolution and validates that it
// is usable. A login that does not outlive MinRemaining is first renewed on the
// host by its native client. There is no fallback to another login. It returns
// the minimum subscription login material in memory, without the refresh token,
// with its path relative to a private home directory.
func SelectIsolatedCredential(ctx context.Context, req IsolatedCredentialRequest) (IsolatedCredential, error) {
	cred, fail := selectIsolatedCredential(ctx, req)
	ctxErr := ctx.Err()
	if ctxErr != nil {
		fail = contextFailure(ctx)
	}
	if fail.status != "" {
		return IsolatedCredential{}, &IsolatedCredentialError{Agent: req.Agent, Status: fail.status, Reason: fail.reason, renewal: fail.renewal, reauth: fail.reauth, err: ctxErr}
	}
	return cred, nil
}

func selectIsolatedCredential(ctx context.Context, req IsolatedCredentialRequest) (IsolatedCredential, failure) {
	if req.Project == nil || req.Project.Root == "" {
		return IsolatedCredential{}, unsupportedAuth(reasonCredentialPath)
	}
	if req.MinRemaining < 0 {
		return IsolatedCredential{}, unsupportedAuth("invalid_min_remaining")
	}
	if config.UsesAPIKeyAuth(req.Project.Config, req.Agent) {
		return IsolatedCredential{}, nonSubscription(reasonAPIKey)
	}
	now := time.Now
	if !req.Now.IsZero() {
		now = func() time.Time { return req.Now }
	}
	source := Source{Agent: req.Agent, ConfiguredModel: req.Model, isolated: &isolatedFreshness{now: now, minRemaining: req.MinRemaining}}
	if req.Agent == agentGrok {
		source.ConfiguredModel = textFrom(req.Model, req.Project.Config.Agents.Grok.Model)
	}
	launch := Request{Project: req.Project, WorkDir: req.WorkDir, Env: req.Env}
	auth, fail := loadCredential(ctx, launch, source)
	if fail.status == "" && auth.expired(now()) {
		selected := auth
		source.isolated.selected = &selected
		renewalCtx, cancel := context.WithTimeout(ctx, isolatedRenewalTimeout)
		defer cancel()
		auth, fail = renewCredential(renewalCtx, launch, source, auth, now)
	}
	return auth.isolated, fail
}

// isolatedFreshness is how long a login must stay valid from the current time.
type isolatedFreshness struct {
	now          func() time.Time
	minRemaining time.Duration
	selected     *credential // The login being renewed, once selection has chosen one.
}

// load reads the selected login under the strict rules for isolated dispatch
// and projects it. The credential expires once the login is too close to its
// real expiry to launch with, so selection and renewal share one definition.
func (c isolatedFreshness) load(ctx context.Context, s credentialSource, agent string) (credential, failure) {
	var auth credential
	var fail failure
	switch agent {
	case agentClaude:
		auth, fail = isolatedClaude(ctx, s)
	case agentCodex:
		auth, fail = isolatedCodex(ctx, s, c.now())
	case agentAntigravity:
		auth, fail = isolatedAntigravity(ctx, s)
	case agentGrok:
		auth, fail = isolatedGrok(s, c.selected != nil)
	case agentMuse:
		auth, fail = isolatedMuse(ctx, s)
	default:
		return credential{}, unsupportedAuth("provider_not_supported")
	}
	// A client can move the login it renews to a store it prefers. A less
	// preferred store holds another login, so the selected one is gone.
	if c.selected != nil && fail.status == "" && auth.fallback > c.selected.fallback {
		return credential{}, missingCredentials()
	}
	if auth.expires != nil {
		auth.expires = ptr(auth.expires.Add(-c.minRemaining))
	}
	return auth, fail
}

// isolatedExpiry returns the earlier of the stored expiry and the token's own
// claim. It fails unless the token is present and its expiry is known.
func isolatedExpiry(stored json.RawMessage, token string) (*time.Time, failure) {
	exp := jwtExpiry(token)
	if !rawJSONAbsent(stored) {
		at := optionalTime(stored)
		if at == nil {
			return nil, invalidCredentials()
		}
		if exp == nil || at.Before(*exp) {
			exp = at
		}
	}
	if exp == nil || strings.TrimSpace(token) == "" {
		return nil, invalidCredentials()
	}
	return exp, failure{}
}

// decodeMember decodes the value at an exact key path of a JSON object.
// Decoding into structs alone would also accept case variants of each field
// key, letting a noncanonical entry override or stand in for the selected one.
func decodeMember(raw []byte, out any, keys ...string) failure {
	for _, key := range keys {
		var members map[string]json.RawMessage
		if json.Unmarshal(raw, &members) != nil || members == nil {
			return invalidCredentials()
		}
		if raw = members[key]; rawJSONAbsent(raw) {
			return missingCredentials()
		}
	}
	if t := reflect.TypeOf(out); t != nil && t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || fields == nil {
			return invalidCredentials()
		}
		canonical := structJSONFields(t.Elem())
		for k := range fields {
			for _, want := range canonical {
				if strings.EqualFold(k, want) && k != want {
					return invalidCredentials()
				}
			}
		}
	}
	if json.Unmarshal(raw, out) != nil {
		return invalidCredentials()
	}
	return failure{}
}

func structJSONFields(t reflect.Type) []string {
	var fields []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			fields = append(fields, structJSONFields(f.Type)...)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields = append(fields, name)
	}
	return fields
}

// formatExpiry formats exp in the same JSON representation (integer seconds,
// integer milliseconds, or RFC3339 string) as stored.
func formatExpiry(stored json.RawMessage, exp time.Time) json.RawMessage {
	var epoch int64
	if !rawJSONAbsent(stored) && json.Unmarshal(stored, &epoch) == nil {
		if epoch >= 100_000_000_000 {
			return strconv.AppendInt(nil, exp.UnixMilli(), 10)
		}
		return strconv.AppendInt(nil, exp.Unix(), 10)
	}
	encoded, _ := exp.MarshalJSON()
	return encoded
}

// isolatedJSON encodes a payload whose type names every field it carries, so
// anything else in the native login record is dropped by construction.
func isolatedJSON(auth credential, relativePath string, payload any) (credential, failure) {
	data, err := json.Marshal(payload)
	if err != nil {
		return credential{}, invalidCredentials()
	}
	auth.isolated = IsolatedCredential{RelativePath: relativePath, data: data}
	return auth, failure{}
}

func isolatedClaude(ctx context.Context, s credentialSource) (credential, failure) {
	auth, raw, fail := claudeStoredCredential(ctx, s, claudeKeyringRead())
	if fail.status != "" {
		return credential{}, fail
	}
	if auth.token != "" {
		// CLAUDE_CODE_OAUTH_TOKEN replaces the stored subscription login.
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	var oauth struct {
		AccessToken      string          `json:"accessToken"`
		ExpiresAt        json.RawMessage `json:"expiresAt"`
		Scopes           []string        `json:"scopes,omitempty"`
		SubscriptionType string          `json:"subscriptionType,omitempty"`
		RateLimitTier    string          `json:"rateLimitTier,omitempty"`
	}
	if fail := decodeMember(raw, &oauth, "claudeAiOauth"); fail.status != "" {
		return credential{}, fail
	}
	native, fallback := auth.native, auth.fallback
	auth, fail = parseClaudeCredential(raw, claudeInferenceScope)
	if fail.status != "" {
		return credential{}, fail
	}
	auth.native, auth.fallback = native, fallback
	auth.expires, fail = isolatedExpiry(oauth.ExpiresAt, oauth.AccessToken)
	if fail.status != "" {
		return credential{}, fail
	}
	oauth.ExpiresAt = strconv.AppendInt(nil, auth.expires.UnixMilli(), 10)
	return isolatedJSON(auth, path.Join(".claude", claudeCredentials), map[string]any{"claudeAiOauth": oauth})
}

func isolatedCodex(ctx context.Context, s credentialSource, now time.Time) (credential, failure) {
	auth, raw, fail := codexCredential(ctx, s)
	if fail.status != "" {
		return credential{}, fail
	}
	// account_id, the ID token, and the access token must name one account.
	accounts := slices.DeleteFunc([]string{auth.account, auth.workspaceClaim, codexJWTAccount(auth.token)},
		func(id string) bool { return id == "" })
	if len(slices.Compact(accounts)) > 1 {
		return credential{}, failure{status: statusCredentials, reason: reasonScopeMismatch}
	}
	if auth.expires, fail = isolatedExpiry(nil, auth.token); fail.status != "" {
		return credential{}, fail
	}
	var mode string
	if fail := decodeMember(raw, &mode, "auth_mode"); fail.status != "" && fail.reason != reasonMissingCredential {
		return credential{}, fail
	}
	var tokens struct {
		Access  string `json:"access_token"`
		IDToken string `json:"id_token"`
		Account string `json:"account_id"`
	}
	if fail := decodeMember(raw, &tokens, "tokens"); fail.status != "" {
		return credential{}, fail
	}
	if tokens.Access != auth.token {
		return credential{}, invalidCredentials()
	}
	var idClaims map[string]any
	if strings.TrimSpace(tokens.IDToken) == "" || !decodeJWTClaims(tokens.IDToken, &idClaims) || idClaims == nil {
		return credential{}, invalidCredentials()
	}
	if tokens.Account != auth.account || codexJWTAccount(tokens.IDToken) != auth.workspaceClaim {
		return credential{}, failure{status: statusCredentials, reason: reasonScopeMismatch}
	}
	var login struct {
		Mode        string `json:"auth_mode"`
		LastRefresh string `json:"last_refresh"`
		Tokens      struct {
			Access  string `json:"access_token"`
			IDToken string `json:"id_token"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id,omitempty"`
		} `json:"tokens"`
	}
	login.Mode, login.LastRefresh = textFrom(mode, codexChatGPT), now.UTC().Format(time.RFC3339)
	login.Tokens.Access, login.Tokens.IDToken, login.Tokens.Account = auth.token, tokens.IDToken, auth.account
	if len(accounts) > 0 {
		auth.account = accounts[0] // Renewal must keep this account even if only a token names it.
	}
	return isolatedJSON(auth, path.Join(codex.HomeDirName, authFilename), login)
}

func isolatedAntigravity(ctx context.Context, s credentialSource) (credential, failure) {
	auth, raw, name, fail := antigravityCredential(ctx, s)
	if fail.status != "" {
		return credential{}, fail
	}
	var login struct {
		Method  string `json:"auth_method"`
		Unified *bool  `json:"unified,omitempty"`
		Token   struct {
			Access    string          `json:"access_token"`
			TokenType string          `json:"token_type"`
			Expiry    json.RawMessage `json:"expiry"`
		} `json:"token"`
	}
	if fail := decodeMember(raw, &login.Method, "auth_method"); fail.status != "" {
		return credential{}, fail
	}
	if login.Method != agyAuthMethodConsumer {
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	if fail := decodeMember(raw, &login.Unified, "unified"); fail.status != "" && fail.reason != reasonMissingCredential {
		return credential{}, fail
	}
	if fail := decodeMember(raw, &login.Token, "token"); fail.status != "" {
		return credential{}, fail
	}
	auth.expires, fail = isolatedExpiry(login.Token.Expiry, login.Token.Access)
	if fail.status != "" {
		return credential{}, fail
	}
	login.Token.TokenType = textFrom(login.Token.TokenType, "Bearer")
	login.Token.Expiry = formatExpiry(login.Token.Expiry, *auth.expires)
	if name == "" {
		// A keyring login records which native file it stands in for.
		name = "antigravity-oauth-token"
		if login.Unified != nil && *login.Unified {
			name += "-unified"
		}
	}
	return isolatedJSON(auth, path.Join(".agy", agyProfileDirectory, name), login)
}

// isolatedGrok hides ambient API keys from renewal. They explain a missing login
// only before one is selected; afterwards its absence means Grok removed it.
func isolatedGrok(s credentialSource, selected bool) (credential, failure) {
	apiKey := s.has(grok.EnvAPIKey, grok.EnvCodeAPIKey)
	s.env = clients.UnsetEnv(clients.UnsetEnv(s.env, grok.EnvAPIKey), grok.EnvCodeAPIKey)
	auth, fail := grokCredential(s, isolatedGrokFile)
	if apiKey && !selected && fail.reason == reasonMissingCredential {
		return credential{}, nonSubscription(reasonAPIKey)
	}
	if fail.status == "" && auth.isolated.RelativePath == "" {
		// An inline GROK_AUTH session replaces the stored subscription login.
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	return auth, fail
}

func isolatedGrokFile(file, client string) (credential, failure) {
	raw, fail := credentialFile(file)
	if fail.status != "" {
		return credential{}, fail
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return credential{}, invalidCredentials()
	}
	// Isolation is strict: a second first-party slot is ambiguous even when its
	// metadata is mismatched and ordinary selection would skip it.
	var slot, clientID string
	for candidate := range entries {
		issuer, id, ok := strings.Cut(candidate, "::")
		if !ok || issuer != grokIssuer || id == "" || client != "" && id != client {
			continue
		}
		if slot != "" {
			return credential{}, unsupportedAuth(reasonAmbiguousSlot)
		}
		slot, clientID = candidate, id
	}
	if slot == "" {
		if client == "" && len(entries) > 0 {
			return credential{}, unsupportedAuth(reasonCustomAuth)
		}
		return credential{}, missingCredentials()
	}
	var session struct {
		Key       string          `json:"key"`
		Mode      string          `json:"auth_mode"`
		Issuer    string          `json:"oidc_issuer"`
		ClientID  string          `json:"oidc_client_id"`
		ExpiresAt json.RawMessage `json:"expires_at"`
		// The pinned Grok CLI rejects a login store without these two fields.
		// Placeholders satisfy it without copying account identity.
		CreateTime string `json:"create_time"`
		UserID     string `json:"user_id"`
	}
	if fail := decodeMember(raw, &session, slot); fail.status != "" {
		return credential{}, fail
	}
	if session.ClientID != "" && session.ClientID != clientID || customEndpoint(session.Issuer, grokIssuer) {
		return credential{}, invalidCredentials()
	}
	var stored grokSession
	if fail := decodeMember(raw, &stored, slot); fail.status != "" {
		return credential{}, fail
	}
	auth, fail := parseGrokSession(stored)
	if fail.status != "" {
		return credential{}, fail
	}
	auth.expires, fail = isolatedExpiry(session.ExpiresAt, session.Key)
	if fail.status != "" {
		return credential{}, fail
	}
	session.ExpiresAt = formatExpiry(session.ExpiresAt, *auth.expires)
	session.Issuer, session.ClientID = grokIssuer, clientID
	session.CreateTime, session.UserID = "1970-01-01T00:00:00Z", "00000000-0000-0000-0000-000000000000"
	return isolatedJSON(auth, path.Join(".grok", authFilename), map[string]any{slot: session})
}

func isolatedMuse(ctx context.Context, s credentialSource) (credential, failure) {
	read := museKeyringRead()
	file, allowKeychain, fail := museCredentialPath(s, read != nil)
	if fail.status != "" {
		return credential{}, fail
	}
	// A custom transport can authenticate independently of Muse's login file.
	var settings struct {
		EndpointTransport json.RawMessage `json:"endpoint_transport"`
	}
	if fail := settingsFile(filepath.Join(filepath.Dir(file), "settings.json"), &settings); fail.status != "" {
		return credential{}, fail
	}
	if !rawJSONAbsent(settings.EndpointTransport) {
		return credential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	raw, fail := credentialFile(file)
	if fail.status != "" {
		return credential{}, fail
	}
	var version int
	if fail := decodeMember(raw, &version, "schema_version"); fail.status != "" && fail.reason != reasonMissingCredential {
		return credential{}, fail
	}
	if version != 0 && version != 1 {
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	type login struct {
		Access    string          `json:"access_token"`
		Base      string          `json:"api_base_url,omitempty"`
		Mechanism string          `json:"mechanism"`
		ExpiresAt json.RawMessage `json:"expires_at,omitempty"`
		// The pinned Muse CLI rejects a login without this non-secret label.
		ObtainedVia string `json:"obtained_via,omitempty"`
	}
	var meta struct {
		login
		Key     string `json:"api_key"`
		Refresh string `json:"refresh_token"`
		Storage string `json:"storage"`
		Email   string `json:"user_email"`
	}
	if fail := decodeMember(raw, &meta, "providers", "meta"); fail.status != "" {
		return credential{}, fail
	}
	if meta.Mechanism != "oauth" {
		if meta.Mechanism == reasonAPIKey || meta.Key != "" {
			return credential{}, nonSubscription(reasonAPIKey)
		}
		return credential{}, missingCredentials()
	}
	if meta.Base != "" && customEndpoint(meta.Base, museBase) && customEndpoint(meta.Base, museBase+"/v1") {
		return credential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	if meta.Storage == credentialStoreKeychain && allowKeychain {
		raw, fail := read(ctx, "ai.meta.dev.credentials", "meta")
		if fail.status != "" {
			return credential{}, fail
		}
		// Apple's security tool prints passwords containing control bytes as hex.
		if len(raw) > 0 && raw[0] != '{' {
			if decoded, err := hex.DecodeString(string(raw)); err == nil {
				raw = decoded
			}
		}
		// Decode separately so missing secrets never inherit values from disk.
		var secret struct {
			Version int    `json:"secret_schema_version"`
			Key     string `json:"api_key"`
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
		}
		if fail := decodeMember(raw, &secret); fail.status != "" {
			return credential{}, fail
		}
		if secret.Version != 0 && secret.Version != 1 {
			return credential{}, unsupportedAuth(reasonCustomAuth)
		}
		if strings.TrimSpace(secret.Access) == "" && strings.TrimSpace(secret.Key) != "" {
			return credential{}, nonSubscription(reasonAPIKey)
		}
		meta.Access, meta.Key, meta.Refresh = secret.Access, secret.Key, secret.Refresh
	} else if meta.Storage != "" && meta.Storage != credentialStoreFile {
		return credential{}, unsupportedAuth(keyringUnavailable)
	}
	if strings.TrimSpace(meta.Access) == "" {
		return credential{}, invalidCredentials()
	}
	keychainLogin := meta.Storage == credentialStoreKeychain
	auth := credential{
		token: meta.Access, refreshable: strings.TrimSpace(meta.Refresh) != "",
		identity: subscription(agentMuse, meta.Email, "", false), native: s.museNative(file, keychainLogin),
	}
	// Native file-backed Muse OAuth logins without refresh_token store an opaque
	// bearer token with no local expires_at and cannot rotate a host refresh
	// token. Keychain and refreshable logins, and files carrying an expiry,
	// require freshness.
	stored := meta.ExpiresAt
	meta.ExpiresAt = nil
	if keychainLogin || !rawJSONAbsent(stored) || jwtExpiry(meta.Access) != nil || auth.refreshable {
		auth.expires, fail = isolatedExpiry(stored, meta.Access)
		if fail.status != "" {
			return credential{}, fail
		}
		meta.ExpiresAt = formatExpiry(stored, *auth.expires)
	}
	return isolatedJSON(auth, path.Join(".config", agentMuse, authFilename), map[string]any{
		"schema_version": 1, "providers": map[string]any{"meta": meta.login},
	})
}
