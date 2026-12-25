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

	"github.com/conn-castle/agent-layer/internal/clients/codex"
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
	if e.renewal != "" {
		message += "; could not renew it on the host: " + e.renewal
	} else if e.IsAuthRequired() {
		message += fmt.Sprintf("; sign in to %s on the host", e.Agent)
	}
	return message
}

// Unwrap returns any underlying context cancellation or deadline cause.
func (e *IsolatedCredentialError) Unwrap() error { return e.err }

// IsAuthRequired reports whether the native client needs a new login. An
// explicit no-reauth failure, such as a login method conflict, is not. Neither
// is a renewal that could not finish.
func (e *IsolatedCredentialError) IsAuthRequired() bool {
	if e.reauth != nil {
		return *e.reauth
	}
	return e.renewal == "" && failure{status: e.Status}.isAuth()
}

// isolatedRenewalTimeout bounds one renewal, including the wait for another
// process renewing the same login.
const isolatedRenewalTimeout = time.Minute

// SelectIsolatedCredential locates the selected native client's subscription
// login using Agent Layer's current credential resolution, validates that it is
// usable and sufficiently fresh, and returns the minimum subscription login
// material in memory with its path relative to a private home directory. A login
// that is not fresh enough is renewed once on the host and selected again.
func SelectIsolatedCredential(ctx context.Context, req IsolatedCredentialRequest) (IsolatedCredential, error) {
	cred, fail := selectIsolatedCredential(ctx, req)
	// Muse cannot renew a login, so an expired one needs a new sign-in.
	if fail.reason == reasonAccessExpired && req.Agent != agentMuse {
		if fail = renewIsolatedLogin(ctx, req); fail.status == "" {
			cred, fail = selectIsolatedCredential(ctx, req)
		}
		if fail.reason == reasonAccessExpired || fail.reason == reasonTimeout {
			fail.renewal = textFrom(fail.renewal, "no renewed login was returned; check network access and try again")
		}
	}
	ctxErr := ctx.Err()
	if ctxErr != nil {
		fail = contextFailure(ctx)
	}
	if fail.status != "" {
		return IsolatedCredential{}, &IsolatedCredentialError{Agent: req.Agent, Status: fail.status, Reason: fail.reason, renewal: fail.renewal, reauth: fail.reauth, err: ctxErr}
	}
	return cred, nil
}

// renewIsolatedLogin renews the host login the way a quota check does, except
// that a login expires once it is too close to its expiry to launch with.
func renewIsolatedLogin(ctx context.Context, req IsolatedCredentialRequest) failure {
	ctx, cancel := context.WithTimeout(ctx, isolatedRenewalTimeout)
	defer cancel()
	now := func() time.Time {
		if req.Now.IsZero() {
			return time.Now().Add(req.MinRemaining)
		}
		return req.Now.Add(req.MinRemaining)
	}
	source := Source{Agent: req.Agent, ConfiguredModel: req.Model}
	if req.Agent == agentGrok {
		source.ConfiguredModel = textFrom(req.Model, req.Project.Config.Agents.Grok.Model)
	}
	launch := Request{Project: req.Project, WorkDir: req.WorkDir, Env: req.Env}
	auth, fail := loadCredential(ctx, launch, source)
	switch {
	case fail.status != "" && fail.reauth == nil:
		return failure{status: statusCredentials, reason: reasonAccessExpired, renewal: "its login could not be read for renewal (" + fail.reason + ")"}
	case fail.status == "" && auth.expired(now()): // Another process may have just renewed it.
		_, fail = renewCredential(ctx, launch, source, auth, now)
	}
	return fail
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
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	check := isolatedFreshness{now: now.UTC(), deadline: now.Add(req.MinRemaining)}
	model := req.Model
	if req.Agent == agentGrok {
		model = textFrom(model, req.Project.Config.Agents.Grok.Model)
	}
	s := launchCredentialSource(req.Project, req.WorkDir, req.Env, req.Agent, model)
	switch req.Agent {
	case agentClaude:
		return isolatedClaude(ctx, s, check)
	case agentCodex:
		return isolatedCodex(ctx, s, check)
	case agentAntigravity:
		return isolatedAntigravity(ctx, s, check)
	case agentGrok:
		return isolatedGrok(s, check)
	case agentMuse:
		return isolatedMuse(ctx, s, check)
	default:
		return IsolatedCredential{}, unsupportedAuth("provider_not_supported")
	}
}

// isolatedFreshness is the time of selection and the instant a login must outlive.
type isolatedFreshness struct{ now, deadline time.Time }

// expiry returns the earlier of the stored expiry and the token's own claim.
// It fails unless the token is present and known to outlive the deadline.
func (c isolatedFreshness) expiry(stored json.RawMessage, token string) (time.Time, failure) {
	exp := jwtExpiry(token)
	if !rawJSONAbsent(stored) {
		at := optionalTime(stored)
		if at == nil {
			return time.Time{}, invalidCredentials()
		}
		if exp == nil || at.Before(*exp) {
			exp = at
		}
	}
	if exp == nil || strings.TrimSpace(token) == "" {
		return time.Time{}, invalidCredentials()
	}
	if !exp.After(c.deadline) {
		return time.Time{}, failure{status: statusCredentials, reason: reasonAccessExpired}
	}
	return *exp, failure{}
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
func isolatedJSON(relativePath string, payload any) (IsolatedCredential, failure) {
	data, err := json.Marshal(payload)
	if err != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	return IsolatedCredential{RelativePath: relativePath, data: data}, failure{}
}

func isolatedClaude(ctx context.Context, s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	auth, raw, fail := claudeStoredCredential(ctx, s, claudeKeyringRead())
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if auth.token != "" {
		// CLAUDE_CODE_OAUTH_TOKEN replaces the stored subscription login.
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	var oauth struct {
		AccessToken      string          `json:"accessToken"`
		ExpiresAt        json.RawMessage `json:"expiresAt"`
		Scopes           []string        `json:"scopes,omitempty"`
		SubscriptionType string          `json:"subscriptionType,omitempty"`
		RateLimitTier    string          `json:"rateLimitTier,omitempty"`
	}
	if fail := decodeMember(raw, &oauth, "claudeAiOauth"); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if oauth.AccessToken == "" {
		return IsolatedCredential{}, missingCredentials()
	}
	if len(oauth.Scopes) > 0 && !slices.Contains(oauth.Scopes, "user:inference") {
		return IsolatedCredential{}, unsupportedAuth("oauth_scope_unavailable")
	}
	exp, fail := check.expiry(oauth.ExpiresAt, oauth.AccessToken)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	oauth.ExpiresAt = strconv.AppendInt(nil, exp.UnixMilli(), 10)
	return isolatedJSON(path.Join(".claude", claudeCredentials), map[string]any{"claudeAiOauth": oauth})
}

func isolatedCodex(ctx context.Context, s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	auth, raw, fail := codexCredential(ctx, s)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	// account_id, the ID token, and the access token must name one account.
	accounts := slices.DeleteFunc([]string{auth.account, auth.workspaceClaim, codexJWTAccount(auth.token)},
		func(id string) bool { return id == "" })
	if len(slices.Compact(accounts)) > 1 {
		return IsolatedCredential{}, failure{status: statusCredentials, reason: reasonScopeMismatch}
	}
	if _, fail := check.expiry(nil, auth.token); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	var mode string
	if fail := decodeMember(raw, &mode, "auth_mode"); fail.status != "" && fail.reason != reasonMissingCredential {
		return IsolatedCredential{}, fail
	}
	var tokens struct {
		Access  string `json:"access_token"`
		IDToken string `json:"id_token"`
		Account string `json:"account_id"`
	}
	if fail := decodeMember(raw, &tokens, "tokens"); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if tokens.Access != auth.token {
		return IsolatedCredential{}, invalidCredentials()
	}
	var idClaims map[string]any
	if strings.TrimSpace(tokens.IDToken) == "" || !decodeJWTClaims(tokens.IDToken, &idClaims) || idClaims == nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	if tokens.Account != auth.account || codexJWTAccount(tokens.IDToken) != auth.workspaceClaim {
		return IsolatedCredential{}, failure{status: statusCredentials, reason: reasonScopeMismatch}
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
	login.Mode, login.LastRefresh = textFrom(mode, codexChatGPT), check.now.Format(time.RFC3339)
	login.Tokens.Access, login.Tokens.IDToken, login.Tokens.Account = auth.token, tokens.IDToken, auth.account
	return isolatedJSON(path.Join(codex.HomeDirName, authFilename), login)
}

func isolatedAntigravity(ctx context.Context, s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	_, raw, name, fail := antigravityCredential(ctx, s)
	if fail.status != "" {
		return IsolatedCredential{}, fail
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
		return IsolatedCredential{}, fail
	}
	if login.Method != agyAuthMethodConsumer {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	if fail := decodeMember(raw, &login.Unified, "unified"); fail.status != "" && fail.reason != reasonMissingCredential {
		return IsolatedCredential{}, fail
	}
	if fail := decodeMember(raw, &login.Token, "token"); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	exp, fail := check.expiry(login.Token.Expiry, login.Token.Access)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	login.Token.TokenType = textFrom(login.Token.TokenType, "Bearer")
	login.Token.Expiry = formatExpiry(login.Token.Expiry, exp)
	if name == "" {
		// A keyring login records which native file it stands in for.
		name = "antigravity-oauth-token"
		if login.Unified != nil && *login.Unified {
			name += "-unified"
		}
	}
	return isolatedJSON(path.Join(".agy", agyProfileDirectory, name), login)
}

func isolatedGrok(s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	var cred IsolatedCredential
	stored := false
	_, fail := grokCredential(s, func(file, client string) (credential, failure) {
		stored = true
		var fail failure
		cred, fail = isolatedGrokFile(file, client, check)
		return credential{}, fail
	})
	if fail.status == "" && !stored {
		// An inline GROK_AUTH session replaces the stored subscription login.
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	return cred, fail
}

func isolatedGrokFile(file, client string, check isolatedFreshness) (IsolatedCredential, failure) {
	raw, fail := credentialFile(file)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return IsolatedCredential{}, invalidCredentials()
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
			return IsolatedCredential{}, unsupportedAuth(reasonAmbiguousSlot)
		}
		slot, clientID = candidate, id
	}
	if slot == "" {
		if client == "" && len(entries) > 0 {
			return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
		}
		return IsolatedCredential{}, missingCredentials()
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
		return IsolatedCredential{}, fail
	}
	if session.ClientID != "" && session.ClientID != clientID || customEndpoint(session.Issuer, grokIssuer) {
		return IsolatedCredential{}, invalidCredentials()
	}
	if _, fail := parseGrokSession(grokSession{Key: session.Key, Mode: session.Mode}); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	exp, fail := check.expiry(session.ExpiresAt, session.Key)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	session.ExpiresAt = formatExpiry(session.ExpiresAt, exp)
	session.Issuer, session.ClientID = grokIssuer, clientID
	session.CreateTime, session.UserID = "1970-01-01T00:00:00Z", "00000000-0000-0000-0000-000000000000"
	return isolatedJSON(path.Join(".grok", authFilename), map[string]any{slot: session})
}

func isolatedMuse(ctx context.Context, s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	read := museKeyringRead()
	file, allowKeychain, fail := museCredentialPath(s, read != nil)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	// A custom transport can authenticate independently of Muse's login file.
	var settings struct {
		EndpointTransport json.RawMessage `json:"endpoint_transport"`
	}
	if fail := settingsFile(filepath.Join(filepath.Dir(file), "settings.json"), &settings); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if !rawJSONAbsent(settings.EndpointTransport) {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	raw, fail := credentialFile(file)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	var version int
	if fail := decodeMember(raw, &version, "schema_version"); fail.status != "" && fail.reason != reasonMissingCredential {
		return IsolatedCredential{}, fail
	}
	if version != 0 && version != 1 {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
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
	}
	if fail := decodeMember(raw, &meta, "providers", "meta"); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if meta.Mechanism != "oauth" {
		if meta.Mechanism == reasonAPIKey || meta.Key != "" {
			return IsolatedCredential{}, nonSubscription(reasonAPIKey)
		}
		return IsolatedCredential{}, missingCredentials()
	}
	if meta.Base != "" && customEndpoint(meta.Base, museBase) && customEndpoint(meta.Base, museBase+"/v1") {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	if meta.Storage == credentialStoreKeychain && allowKeychain {
		raw, fail := read(ctx, "ai.meta.dev.credentials", "meta")
		if fail.status != "" {
			return IsolatedCredential{}, fail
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
			return IsolatedCredential{}, fail
		}
		if secret.Version != 0 && secret.Version != 1 {
			return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
		}
		if strings.TrimSpace(secret.Access) == "" && strings.TrimSpace(secret.Key) != "" {
			return IsolatedCredential{}, nonSubscription(reasonAPIKey)
		}
		meta.Access, meta.Key, meta.Refresh = secret.Access, secret.Key, secret.Refresh
	} else if meta.Storage != "" && meta.Storage != credentialStoreFile {
		return IsolatedCredential{}, unsupportedAuth(keyringUnavailable)
	}
	if strings.TrimSpace(meta.Access) == "" {
		return IsolatedCredential{}, invalidCredentials()
	}
	// Native file-backed Muse OAuth logins without refresh_token store an opaque
	// bearer token with no local expires_at and cannot rotate a host refresh
	// token. Keychain and refreshable logins, and files carrying an expiry,
	// require freshness.
	stored := meta.ExpiresAt
	meta.ExpiresAt = nil
	if meta.Storage == credentialStoreKeychain || !rawJSONAbsent(stored) || jwtExpiry(meta.Access) != nil || strings.TrimSpace(meta.Refresh) != "" {
		exp, fail := check.expiry(stored, meta.Access)
		if fail.status != "" {
			return IsolatedCredential{}, fail
		}
		meta.ExpiresAt = formatExpiry(stored, exp)
	}
	return isolatedJSON(path.Join(".config", agentMuse, authFilename), map[string]any{
		"schema_version": 1, "providers": map[string]any{"meta": meta.login},
	})
}
