package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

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
// material and its location relative to a private home directory.
type IsolatedCredential struct {
	RelativePath string
	Data         []byte
}

// String redacts Data so formatting an IsolatedCredential never exposes secrets.
func (c IsolatedCredential) String() string {
	return fmt.Sprintf("IsolatedCredential{RelativePath:%q, Bytes:%d}", c.RelativePath, len(c.Data))
}

// GoString redacts Data so %#v formatting never exposes secrets.
func (c IsolatedCredential) GoString() string {
	return c.String()
}

// IsolatedCredentialError reports why isolated credential selection failed
// without including raw credential bytes, account identifiers, or secret values.
type IsolatedCredentialError struct {
	Agent   string
	Status  string
	Reason  string
	Message string
}

// Error returns the sanitized failure description.
func (e *IsolatedCredentialError) Error() string {
	return e.Message
}

var (
	isolatedClaudeKeyringRead = func() keyringReader {
		if runtime.GOOS == platformDarwin {
			return readKeyring
		}
		return nil
	}()
	isolatedCodexKeyringRead = readCodexKeyring
)

type isolatedFreshness struct {
	now      time.Time
	deadline time.Time
}

// SelectIsolatedCredential locates the selected native client's subscription
// login using Agent Layer's current credential resolution, validates that it is
// usable and sufficiently fresh without renewing or falling back, and returns
// the minimum subscription login material in memory with its path relative to
// a private home directory.
func SelectIsolatedCredential(ctx context.Context, req IsolatedCredentialRequest) (IsolatedCredential, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return IsolatedCredential{}, isolatedCredentialError(req.Agent, contextFailure(ctx))
	}
	if req.Project == nil || strings.TrimSpace(req.Project.Root) == "" {
		return IsolatedCredential{}, &IsolatedCredentialError{
			Agent:   req.Agent,
			Status:  statusUnsupported,
			Reason:  reasonCredentialPath,
			Message: "project configuration with root is required to select isolated credentials",
		}
	}
	if req.MinRemaining < 0 {
		return IsolatedCredential{}, &IsolatedCredentialError{
			Agent:   req.Agent,
			Status:  statusUnsupported,
			Reason:  "invalid_min_remaining",
			Message: "minimum remaining credential lifetime must be non-negative",
		}
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	check := isolatedFreshness{now: now, deadline: now.Add(req.MinRemaining)}
	model := req.Model
	if model == "" && req.Agent == agentGrok {
		model = req.Project.Config.Agents.Grok.Model
	}
	s := newCredentialSource(req.Project, req.WorkDir, req.Env, req.Agent, model)

	var cred IsolatedCredential
	var fail failure
	switch req.Agent {
	case agentClaude:
		cred, fail = selectClaudeIsolatedCredential(ctx, s, isolatedClaudeKeyringRead, check)
	case agentCodex:
		cred, fail = selectCodexIsolatedCredential(ctx, s, isolatedCodexKeyringRead, check)
	case agentAntigravity:
		cred, fail = selectAntigravityIsolatedCredential(ctx, s, antigravityKeyringRead, check)
	case agentGrok:
		cred, fail = selectGrokIsolatedCredential(s, check)
	case agentMuse:
		cred, fail = selectMuseIsolatedCredential(s, check)
	default:
		return IsolatedCredential{}, &IsolatedCredentialError{
			Agent:   req.Agent,
			Status:  statusUnsupported,
			Reason:  "provider_not_supported",
			Message: fmt.Sprintf("unsupported isolated credential provider %q", req.Agent),
		}
	}
	if ctx.Err() != nil {
		return IsolatedCredential{}, isolatedCredentialError(req.Agent, contextFailure(ctx))
	}
	if fail.status != "" {
		return IsolatedCredential{}, isolatedCredentialError(req.Agent, fail)
	}
	return cred, nil
}

func (c isolatedFreshness) resolve(raw json.RawMessage, token string) (time.Time, failure) {
	var exp *time.Time
	if !rawJSONAbsent(raw) {
		exp = optionalTime(raw)
		if exp == nil {
			return time.Time{}, invalidCredentials()
		}
	}
	if tokenExp := jwtExpiry(token); tokenExp != nil && (exp == nil || tokenExp.Before(*exp)) {
		exp = tokenExp
	}
	if exp == nil {
		return time.Time{}, invalidCredentials()
	}
	if !exp.After(c.deadline) {
		return time.Time{}, failure{status: statusCredentials, reason: reasonAccessExpired}
	}
	return exp.UTC(), failure{}
}

func marshalIsolatedCredential(relPath string, payload any) (IsolatedCredential, failure) {
	data, err := json.Marshal(payload)
	if err != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	return IsolatedCredential{RelativePath: relPath, Data: data}, failure{}
}

func selectClaudeIsolatedCredential(ctx context.Context, s credentialSource, read keyringReader, check isolatedFreshness) (IsolatedCredential, failure) {
	store, fail := claudeStoredCredential(ctx, s, read, false)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if store.envToken != "" {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	type claudeProjectedOAuth struct {
		AccessToken            string   `json:"accessToken"`
		ExpiresAt              int64    `json:"expiresAt"`
		Scopes                 []string `json:"scopes,omitempty"`
		SubscriptionType       string   `json:"subscriptionType,omitempty"`
		SubscriptionTypeSource string   `json:"subscriptionTypeSource,omitempty"`
		RateLimitTier          string   `json:"rateLimitTier,omitempty"`
		AccountUUID            string   `json:"accountUuid,omitempty"`
		OrganizationUUID       string   `json:"organizationUuid,omitempty"`
	}
	var top map[string]json.RawMessage
	if rawJSONAbsent(store.raw) || json.Unmarshal(store.raw, &top) != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	rawOAuth, ok := top["claudeAiOauth"]
	if !ok || rawJSONAbsent(rawOAuth) {
		return IsolatedCredential{}, missingCredentials()
	}
	var oauth struct {
		claudeProjectedOAuth
		ExpiresRaw json.RawMessage `json:"expiresAt"`
	}
	if json.Unmarshal(rawOAuth, &oauth) != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	if oauth.AccessToken == "" {
		return IsolatedCredential{}, missingCredentials()
	}
	if strings.TrimSpace(oauth.AccessToken) == "" {
		return IsolatedCredential{}, invalidCredentials()
	}
	exp, fail := check.resolve(oauth.ExpiresRaw, oauth.AccessToken)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	out := oauth.claudeProjectedOAuth
	out.ExpiresAt = exp.UnixMilli()
	return marshalIsolatedCredential(path.Join(".claude", claudeCredentials), struct {
		OAuth claudeProjectedOAuth `json:"claudeAiOauth"`
	}{OAuth: out})
}

func selectCodexIsolatedCredential(ctx context.Context, s credentialSource, read keyringReader, check isolatedFreshness) (IsolatedCredential, failure) {
	settings, fail := codexLaunchSettings(s)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	raw, fail := codexStoredCredential(ctx, settings, read)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	auth, parsed, fail := validateCodexCredential(settings, raw)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if !consistentAccountIDs(auth.account, auth.workspaceClaim, codexJWTAccountID(auth.token)) {
		return IsolatedCredential{}, failure{status: statusCredentials, reason: reasonScopeMismatch}
	}
	if _, fail := check.resolve(nil, auth.token); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	var doc struct {
		Mode        string `json:"auth_mode"`
		LastRefresh string `json:"last_refresh"`
		Tokens      struct {
			Access  string `json:"access_token"`
			IDToken string `json:"id_token,omitempty"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id,omitempty"`
		} `json:"tokens"`
	}
	doc.Mode = textFrom(parsed.Mode, codexChatGPT)
	doc.LastRefresh = check.now.Format(time.RFC3339)
	doc.Tokens.Access = parsed.Access
	doc.Tokens.IDToken = parsed.IDToken
	doc.Tokens.Account = parsed.Account
	return marshalIsolatedCredential(path.Join(codex.HomeDirName, authFilename), doc)
}

func selectAntigravityIsolatedCredential(ctx context.Context, s credentialSource, read keyringReader, check isolatedFreshness) (IsolatedCredential, failure) {
	store, fail := antigravityStoredCredential(ctx, s, read)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	type agyProjectedToken struct {
		Access    string `json:"access_token"`
		TokenType string `json:"token_type"`
		Expiry    string `json:"expiry"`
	}
	var parsed struct {
		Method  string `json:"auth_method"`
		Unified *bool  `json:"unified"`
		Email   string `json:"id_token_email"`
		Token   struct {
			Access    string          `json:"access_token"`
			TokenType string          `json:"token_type"`
			Expires   json.RawMessage `json:"expiry"`
		} `json:"token"`
	}
	if rawJSONAbsent(store.raw) || json.Unmarshal(store.raw, &parsed) != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	if parsed.Method != agyAuthMethodConsumer {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	if strings.TrimSpace(parsed.Token.Access) == "" {
		return IsolatedCredential{}, invalidCredentials()
	}
	exp, fail := check.resolve(parsed.Token.Expires, parsed.Token.Access)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	filename := store.filename
	if filename == "" {
		if parsed.Unified != nil && *parsed.Unified {
			filename = agyUnifiedTokenFile
		} else {
			filename = agyLegacyTokenFile
		}
	}
	doc := struct {
		Method  string            `json:"auth_method"`
		Unified *bool             `json:"unified,omitempty"`
		Email   string            `json:"id_token_email,omitempty"`
		Token   agyProjectedToken `json:"token"`
	}{
		Method:  parsed.Method,
		Unified: parsed.Unified,
		Email:   parsed.Email,
		Token: agyProjectedToken{
			Access:    parsed.Token.Access,
			TokenType: textFrom(parsed.Token.TokenType, "Bearer"),
			Expiry:    exp.Format(time.RFC3339Nano),
		},
	}
	return marshalIsolatedCredential(path.Join(".agy", agyProfileDirectory, filename), doc)
}

func selectGrokIsolatedCredential(s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	home, client, _, fail := grokLaunchSettings(s)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if inline := s.value(grok.EnvAuth); inline != "" {
		var data struct {
			Mode string `json:"auth_mode"`
		}
		if json.Unmarshal([]byte(inline), &data) == nil && (data.Mode == reasonAPIKey || data.Mode == authModeAPIKey) {
			return IsolatedCredential{}, nonSubscription(reasonAPIKey)
		}
		return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
	}
	filePath := grokAuthFilePath(s, home)
	slot, clientID, session, fail := selectGrokFileSession(filePath, client)
	if fail.reason == reasonMissingCredential && s.has(grok.EnvAPIKey, grok.EnvCodeAPIKey) {
		return IsolatedCredential{}, nonSubscription(reasonAPIKey)
	}
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if _, fail := parseGrokSession(session); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	exp, fail := check.resolve(session.Expires, session.Key)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	type grokProjectedSession struct {
		Key                 string `json:"key"`
		Mode                string `json:"auth_mode"`
		Issuer              string `json:"oidc_issuer,omitempty"`
		ClientID            string `json:"oidc_client_id,omitempty"`
		ExpiresAt           string `json:"expires_at"`
		UserID              string `json:"user_id,omitempty"`
		PrincipalID         string `json:"principal_id,omitempty"`
		PrincipalType       string `json:"principal_type,omitempty"`
		TeamID              string `json:"team_id,omitempty"`
		Email               string `json:"email,omitempty"`
		FirstName           string `json:"first_name,omitempty"`
		CreateTime          string `json:"create_time,omitempty"`
		CodingDataOptOut    *bool  `json:"coding_data_retention_opt_out,omitempty"`
		ProfileImageAssetID string `json:"profile_image_asset_id,omitempty"`
	}
	projected := map[string]grokProjectedSession{
		slot: {
			Key:                 session.Key,
			Mode:                session.Mode,
			Issuer:              grokIssuer,
			ClientID:            clientID,
			ExpiresAt:           exp.Format(time.RFC3339Nano),
			UserID:              session.User,
			PrincipalID:         session.Principal,
			PrincipalType:       session.PrincipalType,
			TeamID:              session.Team,
			Email:               session.Email,
			FirstName:           session.FirstName,
			CreateTime:          session.CreateTime,
			CodingDataOptOut:    session.CodingDataOptOut,
			ProfileImageAssetID: session.ProfileImageAssetID,
		},
	}
	return marshalIsolatedCredential(path.Join(".grok", authFilename), projected)
}

func selectMuseIsolatedCredential(s credentialSource, check isolatedFreshness) (IsolatedCredential, failure) {
	filePath, _, fail := museCredentialPath(s, false)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	var settings struct {
		EndpointTransport json.RawMessage `json:"endpoint_transport"`
	}
	if fail := settingsFile(filepath.Join(filepath.Dir(filePath), "settings.json"), &settings); fail.status != "" {
		return IsolatedCredential{}, fail
	}
	if !rawJSONAbsent(settings.EndpointTransport) {
		return IsolatedCredential{}, unsupportedAuth(reasonCustomEndpoint)
	}
	raw, fail := credentialFile(filePath)
	if fail.status != "" {
		return IsolatedCredential{}, fail
	}
	type museProjectedMeta struct {
		Access       string `json:"access_token"`
		Base         string `json:"api_base_url,omitempty"`
		Mechanism    string `json:"mechanism"`
		ObtainedVia  string `json:"obtained_via,omitempty"`
		SubsActive   *bool  `json:"subs_active,omitempty"`
		UserEmail    string `json:"user_email,omitempty"`
		UserFullName string `json:"user_full_name,omitempty"`
		ExpiresAt    string `json:"expires_at,omitempty"`
	}
	var top map[string]json.RawMessage
	if rawJSONAbsent(raw) || json.Unmarshal(raw, &top) != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	if rawVer, ok := top["schema_version"]; ok && !rawJSONAbsent(rawVer) {
		var version int
		if json.Unmarshal(rawVer, &version) != nil {
			return IsolatedCredential{}, invalidCredentials()
		}
		if version != 0 && version != 1 {
			return IsolatedCredential{}, unsupportedAuth(reasonCustomAuth)
		}
	}
	rawProviders, ok := top["providers"]
	if !ok || rawJSONAbsent(rawProviders) {
		return IsolatedCredential{}, missingCredentials()
	}
	var providers map[string]json.RawMessage
	if json.Unmarshal(rawProviders, &providers) != nil {
		return IsolatedCredential{}, invalidCredentials()
	}
	rawMeta, ok := providers["meta"]
	if !ok || rawJSONAbsent(rawMeta) {
		return IsolatedCredential{}, missingCredentials()
	}
	var meta struct {
		museProjectedMeta
		Key        string          `json:"api_key"`
		Refresh    string          `json:"refresh_token"`
		Storage    string          `json:"storage"`
		ExpiresRaw json.RawMessage `json:"expires_at"`
	}
	if json.Unmarshal(rawMeta, &meta) != nil {
		return IsolatedCredential{}, invalidCredentials()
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
	outMeta := meta.museProjectedMeta
	// Native file-backed Muse OAuth logins without refresh_token store an opaque
	// bearer token with no local expires_at and cannot rotate a host refresh
	// token. Refreshable logins or files carrying an expiry require freshness.
	if !rawJSONAbsent(meta.ExpiresRaw) || jwtExpiry(meta.Access) != nil || strings.TrimSpace(meta.Refresh) != "" {
		exp, fail := check.resolve(meta.ExpiresRaw, meta.Access)
		if fail.status != "" {
			return IsolatedCredential{}, fail
		}
		outMeta.ExpiresAt = exp.Format(time.RFC3339Nano)
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		Providers     struct {
			Meta museProjectedMeta `json:"meta"`
		} `json:"providers"`
	}
	doc.SchemaVersion = 1
	doc.Providers.Meta = outMeta
	return marshalIsolatedCredential(path.Join(".config", agentMuse, authFilename), doc)
}

func consistentAccountIDs(ids ...string) bool {
	var want string
	for _, id := range ids {
		if id == "" {
			continue
		}
		if want == "" {
			want = id
		} else if id != want {
			return false
		}
	}
	return true
}

func isolatedCredentialError(agent string, fail failure) error {
	var msg string
	switch fail.reason {
	case reasonMissingCredential:
		msg = fmt.Sprintf("%s subscription login is missing; sign in on the host before running isolated dispatch", agent)
	case reasonAccessExpired, reasonExpiredCredentials:
		msg = fmt.Sprintf("%s subscription access token is expired or expiring soon; refresh or sign in on the host before running isolated dispatch", agent)
	case "invalid_credentials":
		msg = fmt.Sprintf("%s subscription login does not contain a valid subscription access token", agent)
	case reasonAmbiguousSlot:
		msg = fmt.Sprintf("%s login store contains multiple matching subscription accounts; select one account before running isolated dispatch", agent)
	case "credential_workspace_mismatch":
		msg = fmt.Sprintf("%s subscription login does not match the configured workspace", agent)
	case reasonScopeMismatch:
		msg = fmt.Sprintf("%s subscription login contains conflicting account identifiers", agent)
	case "codex_chatgpt_login_required", "codex_login_method_conflict":
		msg = fmt.Sprintf("%s configuration conflicts with the selected subscription login", agent)
	case keyringUnavailable, codexVaultUnavailable, "credential_store_timeout":
		msg = fmt.Sprintf("%s credential store is unavailable (%s)", agent, fail.reason)
	case reasonCustomEndpoint, "enterprise_oidc":
		msg = fmt.Sprintf("%s is configured with a custom authentication endpoint (%s)", agent, fail.reason)
	case reasonCustomAuth, "custom_model_provider", "model_custom_auth":
		msg = fmt.Sprintf("%s is configured with unsupported authentication (%s)", agent, fail.reason)
	case reasonCredentialPath, "credential_file_unreadable", "provider_settings_unreadable",
		"codex_vault_unreadable", "codex_vault_version_unsupported", "codex_vault_work_factor_unsupported":
		msg = fmt.Sprintf("%s credential configuration could not be read (%s)", agent, fail.reason)
	case "canceled", reasonTimeout:
		msg = fmt.Sprintf("%s credential selection interrupted (%s)", agent, fail.reason)
	default:
		if fail.status == statusNonSubscription {
			msg = fmt.Sprintf("%s is configured for non-subscription authentication (%s)", agent, fail.reason)
		} else {
			msg = fmt.Sprintf("%s subscription login cannot be used for isolated dispatch (%s)", agent, fail.reason)
		}
	}
	return &IsolatedCredentialError{
		Agent:   agent,
		Status:  fail.status,
		Reason:  fail.reason,
		Message: msg,
	}
}
