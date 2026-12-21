package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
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
// material and its location relative to a private home directory. Its payload
// bytes are unexported and redacted from formatting, logging, and serialization.
type IsolatedCredential struct {
	RelativePath string
	data         []byte
}

// Bytes returns a copy of the projected credential payload.
func (c IsolatedCredential) Bytes() []byte {
	return bytes.Clone(c.data)
}

// Clear overwrites the in-memory credential payload.
func (c *IsolatedCredential) Clear() {
	clear(c.data)
	c.data = nil
}

// String redacts credential bytes so formatting never exposes secrets.
func (c IsolatedCredential) String() string {
	return fmt.Sprintf("IsolatedCredential{RelativePath:%q, Bytes:%d}", c.RelativePath, len(c.data))
}

// GoString redacts credential bytes so %#v formatting never exposes secrets.
func (c IsolatedCredential) GoString() string { return c.String() }

// MarshalJSON serializes only non-secret metadata so JSON encoding never exposes secrets.
func (c IsolatedCredential) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		RelativePath string `json:"relative_path"`
		Bytes        int    `json:"bytes"`
	}{RelativePath: c.RelativePath, Bytes: len(c.data)})
}

// MarshalText serializes only the redacted summary so text encoders never expose secrets.
func (c IsolatedCredential) MarshalText() ([]byte, error) {
	return []byte(c.String()), nil
}

// LogValue redacts credential bytes for structured slog logging.
func (c IsolatedCredential) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("relative_path", c.RelativePath),
		slog.Int("bytes", len(c.data)),
	)
}

// IsolatedCredentialError reports why isolated credential selection failed
// using only a result status and reason, never credential content.
type IsolatedCredentialError struct {
	Agent, Status, Reason string
	err                   error
}

// Error returns the sanitized failure description.
func (e *IsolatedCredentialError) Error() string {
	return fmt.Sprintf("%s subscription login cannot be used for isolated dispatch: %s (%s)", e.Agent, e.Status, e.Reason)
}

// Unwrap returns any underlying context cancellation or deadline cause.
func (e *IsolatedCredentialError) Unwrap() error { return e.err }

// SelectIsolatedCredential locates the selected native client's subscription
// login using Agent Layer's current credential resolution, validates that it is
// usable and sufficiently fresh without renewing or falling back, and returns
// the minimum subscription login material in memory with its path relative to
// a private home directory.
func SelectIsolatedCredential(ctx context.Context, req IsolatedCredentialRequest) (IsolatedCredential, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		fail := contextFailure(ctx)
		return IsolatedCredential{}, &IsolatedCredentialError{Agent: req.Agent, Status: fail.status, Reason: fail.reason, err: ctxErr}
	}
	cred, fail := selectIsolatedCredential(ctx, req)
	if ctxErr := ctx.Err(); ctxErr != nil {
		cred.Clear()
		fail = contextFailure(ctx)
		return IsolatedCredential{}, &IsolatedCredentialError{Agent: req.Agent, Status: fail.status, Reason: fail.reason, err: ctxErr}
	}
	if fail.status != "" {
		cred.Clear()
		return IsolatedCredential{}, &IsolatedCredentialError{Agent: req.Agent, Status: fail.status, Reason: fail.reason}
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
		return isolatedMuse(s, check)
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
// Decoding into nested structs alone would also accept case variants of each
// key, letting an unrelated sibling entry stand in for the selected one.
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
	if json.Unmarshal(raw, out) != nil {
		return invalidCredentials()
	}
	return failure{}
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
	stored, fail := claudeStoredCredential(ctx, s, claudeKeyringRead())
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if stored.token != "" {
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
	if fail := decodeMember(stored.raw, &oauth, "claudeAiOauth"); fail.status != "" {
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
	auth, raw, fail := codexCredentialWithRaw(ctx, s)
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
	var login struct {
		Mode        string `json:"auth_mode"`
		LastRefresh string `json:"last_refresh"`
		Tokens      struct {
			Access  string `json:"access_token"`
			IDToken string `json:"id_token,omitempty"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id,omitempty"`
		} `json:"tokens"`
	}
	login.Mode, login.LastRefresh = textFrom(mode, codexChatGPT), check.now.Format(time.RFC3339)
	login.Tokens.Access, login.Tokens.IDToken, login.Tokens.Account = auth.token, tokens.IDToken, auth.account
	return isolatedJSON(path.Join(codex.HomeDirName, authFilename), login)
}

func isolatedAntigravity(ctx context.Context, s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	_, raw, name, fail := antigravityCredentialWithRaw(ctx, s)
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
	login.Token.Expiry, _ = exp.MarshalJSON()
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
	src, fail := resolveGrokSource(s)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if src.inline != "" {
		// An inline GROK_AUTH session replaces the stored subscription login.
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	raw, fail := credentialFile(src.path)
	if fail.status != "" {
		if fail.reason == reasonMissingCredential && s.has("XAI_API_KEY", "GROK_CODE_XAI_API_KEY") {
			return IsolatedCredential{}, nonSubscription(reasonAPIKey)
		}
		return IsolatedCredential{}, fail
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	var slot string
	if src.client != "" {
		slot = grokIssuer + "::" + src.client
		if rawJSONAbsent(entries[slot]) {
			if s.has("XAI_API_KEY", "GROK_CODE_XAI_API_KEY") {
				return IsolatedCredential{}, nonSubscription(reasonAPIKey)
			}
			return IsolatedCredential{}, missingCredentials()
		}
	} else {
		// Isolation is strict: any ambiguity among first-party OIDC slots fails
		// closed, even when another slot under the issuer has mismatched metadata.
		for candidate := range entries {
			issuer, id, ok := strings.Cut(candidate, "::")
			if !ok || issuer != grokIssuer || id == "" {
				continue
			}
			if slot != "" {
				return IsolatedCredential{}, unsupportedAuth(reasonAmbiguousSlot)
			}
			slot = candidate
		}
		if slot == "" {
			if len(entries) > 0 {
				return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
			}
			if s.has("XAI_API_KEY", "GROK_CODE_XAI_API_KEY") {
				return IsolatedCredential{}, nonSubscription(reasonAPIKey)
			}
			return IsolatedCredential{}, missingCredentials()
		}
	}
	var session struct {
		Key       string          `json:"key"`
		Mode      string          `json:"auth_mode"`
		Issuer    string          `json:"oidc_issuer"`
		ClientID  string          `json:"oidc_client_id"`
		ExpiresAt json.RawMessage `json:"expires_at"`
	}
	if rawJSONAbsent(entries[slot]) || json.Unmarshal(entries[slot], &session) != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	_, clientID, _ := strings.Cut(slot, "::")
	if session.ClientID != "" && session.ClientID != clientID || customEndpoint(session.Issuer, grokIssuer) {
		return IsolatedCredential{}, invalidCredentials()
	}
	if _, fail := parseGrokSession(grokSession{
		Key: session.Key, Mode: session.Mode, Issuer: session.Issuer, Client: session.ClientID,
	}); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	exp, fail := check.expiry(session.ExpiresAt, session.Key)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	session.ExpiresAt, _ = exp.MarshalJSON()
	session.Issuer = grokIssuer
	session.ClientID = clientID
	return isolatedJSON(path.Join(".grok", authFilename), map[string]any{slot: session})
}

func isolatedMuse(s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	file, _, fail := museCredentialPath(s, false)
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
	if meta.Storage != "" && meta.Storage != credentialStoreFile {
		return IsolatedCredential{}, unsupportedAuth(keyringUnavailable)
	}
	if meta.Mechanism != "oauth" {
		if meta.Mechanism == reasonAPIKey || meta.Key != "" {
			return IsolatedCredential{}, nonSubscription(reasonAPIKey)
		}
		return IsolatedCredential{}, missingCredentials()
	}
	if strings.TrimSpace(meta.Access) == "" {
		return IsolatedCredential{}, invalidCredentials()
	}
	if meta.Base != "" && customEndpoint(meta.Base, museBase) && customEndpoint(meta.Base, museBase+"/v1") {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	// Native file-backed Muse OAuth logins without refresh_token store an opaque
	// bearer token with no local expires_at and cannot rotate a host refresh
	// token. Refreshable logins or files carrying an expiry require freshness.
	stored := meta.ExpiresAt
	meta.ExpiresAt = nil
	if !rawJSONAbsent(stored) || jwtExpiry(meta.Access) != nil || strings.TrimSpace(meta.Refresh) != "" {
		exp, fail := check.expiry(stored, meta.Access)
		if fail.status != "" {
			return IsolatedCredential{}, fail
		}
		meta.ExpiresAt, _ = exp.MarshalJSON()
	}
	return isolatedJSON(path.Join(".config", agentMuse, authFilename), map[string]any{
		"schema_version": 1, "providers": map[string]any{"meta": meta.login},
	})
}
