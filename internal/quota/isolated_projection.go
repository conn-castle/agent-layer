package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
)

const (
	isolatedAuthMethodConsumer = "consumer"
	isolatedStorageKeychain    = "keychain"
)

// IsolatedAuthProjection holds a minimal in-memory subscription-only credential
// payload intended for Bubblewrap --ro-bind-data. Unrelated host material (such
// as Claude mcpOAuth entries, refresh tokens, Codex OPENAI_API_KEY, extra Grok
// slots, or foreign Muse providers) is excluded by construction.
type IsolatedAuthProjection struct {
	SandboxPath string
	Data        []byte
}

// ProjectIsolatedSubscriptionAuth locates the selected provider's existing
// file-backed subscription credentials on the host, verifies freshness, and
// returns a minimal in-memory JSON projection containing only the subscription
// access credential needed by the isolated native client.
func ProjectIsolatedSubscriptionAuth(
	agent string,
	project *config.ProjectConfig,
	hostEnv []string,
	minRemaining time.Duration,
	now time.Time,
) (IsolatedAuthProjection, error) {
	if project == nil {
		return IsolatedAuthProjection{}, errors.New("project configuration is required to resolve isolated provider auth")
	}
	root, workspaceRoot := project.Root, project.EffectiveWorkspaceRoot()
	s := credentialSource{env: clients.BuildEnv(hostEnv, project.Env, nil)}
	// dir is the host directory holding the login file; sandboxDir is where the
	// isolated client looks for it under the sandbox home.
	var dir, sandboxDir string
	name := authFilename
	switch agent {
	case agentClaude:
		s.env = claude.ConfigureEnvironmentForWorkspace(root, workspaceRoot, s.env, project.Config.Agents.Claude, nil)
		dir, sandboxDir, name = s.home(claudeConfigEnv, ".claude"), ".claude-config", claudeCredentials
	case agentCodex:
		s.env = codex.ConfigureEnvironmentForWorkspace(root, workspaceRoot, s.env, project.Config.Agents.Codex, nil)
		dir, sandboxDir = s.home(codexHomeEnv, codex.HomeDirName), codex.HomeDirName
	case agentAntigravity:
		dir, sandboxDir, name = filepath.Join(root, ".agy", agyProfileDirectory), ".agy/"+agyProfileDirectory, "antigravity-oauth-token-unified"
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, fs.ErrNotExist) {
			name = "antigravity-oauth-token"
		}
	case agentGrok:
		s.env = grok.ConfigureEnvironmentForWorkspace(root, workspaceRoot, s.env, project.Config.Agents.Grok, nil)
		dir, sandboxDir = textFrom(s.value("GROK_HOME"), filepath.Join(root, ".grok-config")), ".grok"
	case agentMuse:
		if xdg := s.home(config.EnvXDGConfigHome, ".config"); xdg != "" {
			dir, sandboxDir = filepath.Join(xdg, agentMuse), ".config/"+agentMuse
		}
	default:
		return IsolatedAuthProjection{}, fmt.Errorf("unsupported isolated dispatch provider %q", agent)
	}
	if dir == "" {
		return IsolatedAuthProjection{}, fmt.Errorf("%s login file could not be located (HOME is unset)", agent)
	}
	raw, err := readBoundedFile(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return IsolatedAuthProjection{}, fmt.Errorf("%s file-backed subscription credentials (%s) are missing; sign in on the host before running isolated dispatch", agent, name)
	}
	if err != nil {
		return IsolatedAuthProjection{}, fmt.Errorf("read %s auth file: %w", agent, err)
	}
	return ProjectIsolatedSubscriptionAuthBytes(agent, "/sandbox/home/"+sandboxDir+"/"+name, raw, minRemaining, now)
}

// ProjectIsolatedSubscriptionAuthBytes validates raw host credential bytes for
// agent and returns a minimal in-memory JSON projection containing only the
// subscription access credential. Each provider is decoded into a struct that
// names only the projected fields, so anything else in the host file is
// dropped by construction. Errors never echo secret material.
func ProjectIsolatedSubscriptionAuthBytes(
	agent string,
	sandboxPath string,
	raw []byte,
	minRemaining time.Duration,
	now time.Time,
) (IsolatedAuthProjection, error) {
	project, ok := map[string]func(isolatedAuthCheck, []byte) (any, error){
		agentClaude:      projectIsolatedClaudeAuth,
		agentCodex:       projectIsolatedCodexAuth,
		agentAntigravity: projectIsolatedAntigravityAuth,
		agentGrok:        projectIsolatedGrokAuth,
		agentMuse:        projectIsolatedMuseAuth,
	}[agent]
	if !ok {
		return IsolatedAuthProjection{}, fmt.Errorf("unsupported isolated dispatch provider %q", agent)
	}
	projected, err := project(isolatedAuthCheck{agent: agent, deadline: now.Add(minRemaining), now: now}, raw)
	if err != nil {
		return IsolatedAuthProjection{}, err
	}
	data, err := json.Marshal(projected)
	if err != nil {
		return IsolatedAuthProjection{}, err
	}
	return IsolatedAuthProjection{SandboxPath: sandboxPath, Data: data}, nil
}

// isolatedAuthCheck carries the freshness requirement for one projection.
type isolatedAuthCheck struct {
	agent    string
	deadline time.Time
	now      time.Time
}

func (c isolatedAuthCheck) invalid() error {
	return fmt.Errorf("%s subscription credentials file does not contain a valid subscription access token; sign in on the host before running isolated dispatch", c.agent)
}

func isolatedHasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// expiry returns the credential expiry from the explicit field when present,
// otherwise from the token's JWT claims. It fails closed when the expiry is
// missing, unparseable, or not safely beyond the freshness deadline.
func (c isolatedAuthCheck) expiry(raw json.RawMessage, token string) (time.Time, error) {
	exp := jwtExpiry(token)
	if isolatedHasJSONValue(raw) {
		exp = optionalTime(raw)
	}
	if exp == nil {
		return time.Time{}, c.invalid()
	}
	if !exp.After(c.deadline) {
		return time.Time{}, fmt.Errorf("%s subscription access token is expired or expiring soon; refresh or sign in on the host before running isolated dispatch", c.agent)
	}
	return exp.UTC(), nil
}

func jsonString(value string) json.RawMessage {
	encoded, _ := json.Marshal(value)
	return encoded
}

// projectIsolatedClaudeAuth keeps only claudeAiOauth access fields (never
// mcpOAuth, refreshToken, or other top-level entries).
func projectIsolatedClaudeAuth(c isolatedAuthCheck, raw []byte) (any, error) {
	var doc struct {
		OAuth *struct {
			AccessToken            string          `json:"accessToken"`
			ExpiresAt              json.RawMessage `json:"expiresAt"`
			Scopes                 []string        `json:"scopes,omitempty"`
			SubscriptionType       string          `json:"subscriptionType,omitempty"`
			SubscriptionTypeSource string          `json:"subscriptionTypeSource,omitempty"`
			RateLimitTier          string          `json:"rateLimitTier,omitempty"`
			AccountUUID            string          `json:"accountUuid,omitempty"`
			OrganizationUUID       string          `json:"organizationUuid,omitempty"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.OAuth == nil || strings.TrimSpace(doc.OAuth.AccessToken) == "" {
		return nil, c.invalid()
	}
	exp, err := c.expiry(doc.OAuth.ExpiresAt, doc.OAuth.AccessToken)
	if err != nil {
		return nil, err
	}
	doc.OAuth.ExpiresAt = json.RawMessage(strconv.FormatInt(exp.UnixMilli(), 10))
	return doc, nil
}

// projectIsolatedCodexAuth keeps only the ChatGPT subscription token fields,
// never OPENAI_API_KEY or the host refresh_token.
func projectIsolatedCodexAuth(c isolatedAuthCheck, raw []byte) (any, error) {
	// Reuse parseCodexCredential so legacy OPENAI_API_KEY files and non-subscription
	// auth_modes follow the exact same classification as `al dispatch quota`.
	cred, fail := parseCodexCredential(raw)
	if fail.status != "" {
		return nil, c.invalid()
	}
	if _, err := c.expiry(nil, cred.token); err != nil {
		return nil, err
	}
	var parsed struct {
		Mode   string `json:"auth_mode"`
		Tokens struct {
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil, c.invalid()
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
	doc.LastRefresh = c.now.UTC().Format(time.RFC3339)
	doc.Tokens.Access, doc.Tokens.IDToken, doc.Tokens.Account = cred.token, parsed.Tokens.IDToken, cred.account
	return doc, nil
}

// projectIsolatedAntigravityAuth keeps only the consumer access token and
// expiry, never refresh_token.
func projectIsolatedAntigravityAuth(c isolatedAuthCheck, raw []byte) (any, error) {
	var doc struct {
		Method string `json:"auth_method"`
		Email  string `json:"id_token_email,omitempty"`
		Token  struct {
			Access    string          `json:"access_token"`
			TokenType string          `json:"token_type"`
			Expires   json.RawMessage `json:"expiry"`
		} `json:"token"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Method != isolatedAuthMethodConsumer || strings.TrimSpace(doc.Token.Access) == "" {
		return nil, c.invalid()
	}
	exp, err := c.expiry(doc.Token.Expires, doc.Token.Access)
	if err != nil {
		return nil, err
	}
	doc.Token.TokenType = textFrom(doc.Token.TokenType, "Bearer")
	doc.Token.Expires = jsonString(exp.Format(time.RFC3339Nano))
	return doc, nil
}

// projectIsolatedGrokAuth keeps only the single validated first-party OIDC
// slot without refresh_token.
func projectIsolatedGrokAuth(c isolatedAuthCheck, raw []byte) (any, error) {
	type grokProjectedSession struct {
		Key                 string          `json:"key"`
		Mode                string          `json:"auth_mode"`
		Issuer              string          `json:"oidc_issuer,omitempty"`
		ClientID            string          `json:"oidc_client_id,omitempty"`
		Expires             json.RawMessage `json:"expires_at,omitempty"`
		UserID              string          `json:"user_id,omitempty"`
		PrincipalID         string          `json:"principal_id,omitempty"`
		PrincipalType       string          `json:"principal_type,omitempty"`
		TeamID              string          `json:"team_id,omitempty"`
		Email               string          `json:"email,omitempty"`
		FirstName           string          `json:"first_name,omitempty"`
		CreateTime          string          `json:"create_time,omitempty"`
		CodingDataOptOut    *bool           `json:"coding_data_retention_opt_out,omitempty"`
		ProfileImageAssetID string          `json:"profile_image_asset_id,omitempty"`
	}
	var entries map[string]grokProjectedSession
	if json.Unmarshal(raw, &entries) != nil {
		return nil, c.invalid()
	}
	// Match grokFileCredential's unambiguous single first-party OIDC slot rule:
	// fail closed if multiple first-party OIDC slots exist (ambiguous account),
	// and exclude any unrelated API-key or foreign-issuer slots by construction.
	chosen := map[string]grokProjectedSession{}
	for slot, entry := range entries {
		issuer, clientID, ok := strings.Cut(slot, "::")
		if !ok || issuer != grokIssuer || clientID == "" || entry.Mode != "oidc" || strings.TrimSpace(entry.Key) == "" {
			continue
		}
		if entry.ClientID != "" && entry.ClientID != clientID || customEndpoint(entry.Issuer, grokIssuer) {
			return nil, c.invalid()
		}
		if len(chosen) > 0 {
			return nil, errors.New("grok credentials file contains multiple first-party OIDC accounts; isolate one subscription account before running isolated dispatch")
		}
		entry.Issuer, entry.ClientID = textFrom(entry.Issuer, grokIssuer), clientID
		chosen[slot] = entry
	}
	for slot, entry := range chosen {
		exp, err := c.expiry(entry.Expires, entry.Key)
		if err != nil {
			return nil, err
		}
		entry.Expires = jsonString(exp.Format(time.RFC3339Nano))
		chosen[slot] = entry
		return chosen, nil
	}
	return nil, c.invalid()
}

// projectIsolatedMuseAuth keeps only providers.meta OAuth subscription fields
// (never foreign providers.*, api_key, refresh_token, or other top-level entries).
func projectIsolatedMuseAuth(c isolatedAuthCheck, raw []byte) (any, error) {
	type projectedMeta struct {
		Access       string `json:"access_token"`
		Base         string `json:"api_base_url,omitempty"`
		Mechanism    string `json:"mechanism"`
		ObtainedVia  string `json:"obtained_via,omitempty"`
		SubsActive   *bool  `json:"subs_active,omitempty"`
		UserEmail    string `json:"user_email,omitempty"`
		UserFullName string `json:"user_full_name,omitempty"`
		ExpiresAt    string `json:"expires_at,omitempty"`
	}
	var parsed struct {
		Providers struct {
			Meta *struct {
				projectedMeta
				Refresh string          `json:"refresh_token"`
				Storage string          `json:"storage"`
				Expires json.RawMessage `json:"expires_at"`
			} `json:"meta"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Providers.Meta == nil {
		return nil, c.invalid()
	}
	meta := parsed.Providers.Meta
	if meta.Mechanism != "oauth" || meta.Storage == isolatedStorageKeychain || strings.TrimSpace(meta.Access) == "" {
		return nil, c.invalid()
	}
	if meta.Base != "" && customEndpoint(meta.Base, museBase) && customEndpoint(meta.Base, museBase+"/v1") {
		return nil, c.invalid()
	}
	// Native file-backed Muse OAuth logins without refresh_token store an opaque
	// bearer token with no local expires_at and cannot rotate a host refresh
	// token. Refreshable logins or files carrying an expiry require freshness.
	if isolatedHasJSONValue(meta.Expires) || jwtExpiry(meta.Access) != nil || strings.TrimSpace(meta.Refresh) != "" {
		exp, err := c.expiry(meta.Expires, meta.Access)
		if err != nil {
			return nil, err
		}
		meta.ExpiresAt = exp.Format(time.RFC3339Nano)
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		Providers     struct {
			Meta projectedMeta `json:"meta"`
		} `json:"providers"`
	}
	doc.SchemaVersion, doc.Providers.Meta = 1, meta.projectedMeta
	return doc, nil
}
