package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	hostPath, sandboxPath, missingMsg, err := resolveIsolatedAuthFilePath(agent, project, hostEnv)
	if err != nil {
		return IsolatedAuthProjection{}, err
	}
	raw, readErr := readBoundedFile(hostPath)
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return IsolatedAuthProjection{}, errors.New(missingMsg)
		}
		return IsolatedAuthProjection{}, fmt.Errorf("read %s auth file: %w", agent, readErr)
	}
	return ProjectIsolatedSubscriptionAuthBytes(agent, sandboxPath, raw, minRemaining, now)
}

func resolveIsolatedAuthFilePath(agent string, project *config.ProjectConfig, hostEnv []string) (hostPath, sandboxPath, missingMsg string, err error) {
	workspaceRoot := project.EffectiveWorkspaceRoot()
	baseEnv := clients.BuildEnv(hostEnv, project.Env, nil)
	userHome := isolatedHostHomeDir(baseEnv)

	switch agent {
	case agentClaude:
		cEnv := claude.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Claude, nil)
		dir, _ := clients.GetEnv(cEnv, claudeConfigEnv)
		if dir == "" {
			if userHome == "" {
				return "", "", "", errors.New("claude login file could not be located (HOME is unset)")
			}
			dir = filepath.Join(userHome, ".claude")
		}
		return filepath.Join(dir, claudeCredentials),
			"/sandbox/home/.claude-config/" + claudeCredentials,
			"claude subscription credentials file (.credentials.json) is missing; sign in on the host before running isolated dispatch",
			nil

	case agentCodex:
		cEnv := codex.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Codex, nil)
		dir, _ := clients.GetEnv(cEnv, codexHomeEnv)
		if dir == "" {
			if userHome == "" {
				return "", "", "", errors.New("codex login file could not be located (HOME is unset)")
			}
			dir = filepath.Join(userHome, codex.HomeDirName)
		}
		return filepath.Join(dir, authFilename),
			"/sandbox/home/.codex/" + authFilename,
			"codex file-based subscription auth (auth.json) is missing; sign in with file credential storage on the host before running isolated dispatch",
			nil

	case agentAntigravity:
		profile := filepath.Join(project.Root, ".agy", agyProfileDirectory)
		for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
			candidate := filepath.Join(profile, name)
			if _, statErr := os.Lstat(candidate); errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			return candidate,
				"/sandbox/home/.agy/" + agyProfileDirectory + "/" + name,
				"antigravity subscription OAuth token file is missing under .agy/antigravity-cli; sign in on the host before running isolated dispatch",
				nil
		}
		return "", "", "", errors.New("antigravity subscription OAuth token file is missing under .agy/antigravity-cli; sign in on the host before running isolated dispatch")

	case agentGrok:
		gEnv := grok.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Grok, nil)
		dir, _ := clients.GetEnv(gEnv, "GROK_HOME")
		if dir == "" {
			dir = filepath.Join(project.Root, ".grok-config")
		}
		return filepath.Join(dir, authFilename),
			"/sandbox/home/.grok/" + authFilename,
			"grok subscription credentials file (auth.json) is missing; sign in on the host before running isolated dispatch",
			nil

	case agentMuse:
		xdg, _ := clients.GetEnv(baseEnv, config.EnvXDGConfigHome)
		if xdg == "" {
			if userHome == "" {
				return "", "", "", errors.New("muse login file could not be located (HOME is unset)")
			}
			xdg = filepath.Join(userHome, ".config")
		}
		return filepath.Join(xdg, agentMuse, authFilename),
			"/sandbox/home/.config/muse/" + authFilename,
			"muse subscription credentials file (auth.json) is missing; sign in on the host before running isolated dispatch",
			nil

	default:
		return "", "", "", fmt.Errorf("unsupported isolated dispatch provider %q", agent)
	}
}

func isolatedHostHomeDir(env []string) string {
	if h, ok := clients.GetEnv(env, "HOME"); ok && strings.TrimSpace(h) != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// ProjectIsolatedSubscriptionAuthBytes validates raw host credential bytes for
// agent and returns a minimal in-memory JSON projection containing only the
// subscription access credential. Errors never echo secret material.
func ProjectIsolatedSubscriptionAuthBytes(
	agent string,
	sandboxPath string,
	raw []byte,
	minRemaining time.Duration,
	now time.Time,
) (IsolatedAuthProjection, error) {
	var data []byte
	var err error
	switch agent {
	case agentClaude:
		data, err = projectIsolatedClaudeAuth(raw, minRemaining, now)
	case agentCodex:
		data, err = projectIsolatedCodexAuth(raw, minRemaining, now)
	case agentAntigravity:
		data, err = projectIsolatedAntigravityAuth(raw, minRemaining, now)
	case agentGrok:
		data, err = projectIsolatedGrokAuth(raw, minRemaining, now)
	case agentMuse:
		data, err = projectIsolatedMuseAuth(raw, minRemaining, now)
	default:
		return IsolatedAuthProjection{}, fmt.Errorf("unsupported isolated dispatch provider %q", agent)
	}
	if err != nil {
		return IsolatedAuthProjection{}, err
	}
	return IsolatedAuthProjection{SandboxPath: sandboxPath, Data: data}, nil
}

func isolatedAuthInvalid(agent string) error {
	return fmt.Errorf("%s subscription credentials file does not contain a valid subscription access token; sign in on the host before running isolated dispatch", agent)
}

func isolatedAuthExpired(agent string) error {
	return fmt.Errorf("%s subscription access token is expired or expiring soon; refresh or sign in on the host before running isolated dispatch", agent)
}

func isolatedHasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func resolveIsolatedExpiry(raw json.RawMessage, token string) (*time.Time, bool) {
	if isolatedHasJSONValue(raw) {
		exp := optionalTime(raw)
		return exp, exp != nil
	}
	return jwtExpiry(token), true
}

func requireIsolatedFresh(agent string, exp *time.Time, minRemaining time.Duration, now time.Time) error {
	if exp == nil {
		return isolatedAuthInvalid(agent)
	}
	if !exp.After(now.Add(minRemaining)) {
		return isolatedAuthExpired(agent)
	}
	return nil
}

func projectIsolatedClaudeAuth(raw []byte, minRemaining time.Duration, now time.Time) ([]byte, error) {
	var parsed struct {
		OAuth *struct {
			AccessToken            string          `json:"accessToken"`
			ExpiresAt              json.RawMessage `json:"expiresAt"`
			Scopes                 []string        `json:"scopes"`
			SubscriptionType       string          `json:"subscriptionType"`
			SubscriptionTypeSource string          `json:"subscriptionTypeSource"`
			RateLimitTier          string          `json:"rateLimitTier"`
			AccountUUID            string          `json:"accountUuid"`
			OrganizationUUID       string          `json:"organizationUuid"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.OAuth == nil || strings.TrimSpace(parsed.OAuth.AccessToken) == "" {
		return nil, isolatedAuthInvalid(agentClaude)
	}
	exp, ok := resolveIsolatedExpiry(parsed.OAuth.ExpiresAt, parsed.OAuth.AccessToken)
	if !ok {
		return nil, isolatedAuthInvalid(agentClaude)
	}
	if err := requireIsolatedFresh(agentClaude, exp, minRemaining, now); err != nil {
		return nil, err
	}
	// Project ONLY claudeAiOauth access fields (excluding mcpOAuth, refreshToken,
	// and any other top-level entries by construction).
	projected := struct {
		OAuth struct {
			AccessToken            string   `json:"accessToken"`
			ExpiresAt              int64    `json:"expiresAt"`
			Scopes                 []string `json:"scopes,omitempty"`
			SubscriptionType       string   `json:"subscriptionType,omitempty"`
			SubscriptionTypeSource string   `json:"subscriptionTypeSource,omitempty"`
			RateLimitTier          string   `json:"rateLimitTier,omitempty"`
			AccountUUID            string   `json:"accountUuid,omitempty"`
			OrganizationUUID       string   `json:"organizationUuid,omitempty"`
		} `json:"claudeAiOauth"`
	}{}
	projected.OAuth.AccessToken = parsed.OAuth.AccessToken
	projected.OAuth.ExpiresAt = exp.UnixMilli()
	projected.OAuth.Scopes = parsed.OAuth.Scopes
	projected.OAuth.SubscriptionType = parsed.OAuth.SubscriptionType
	projected.OAuth.SubscriptionTypeSource = parsed.OAuth.SubscriptionTypeSource
	projected.OAuth.RateLimitTier = parsed.OAuth.RateLimitTier
	projected.OAuth.AccountUUID = parsed.OAuth.AccountUUID
	projected.OAuth.OrganizationUUID = parsed.OAuth.OrganizationUUID
	return json.Marshal(projected)
}

func projectIsolatedCodexAuth(raw []byte, minRemaining time.Duration, now time.Time) ([]byte, error) {
	// Reuse parseCodexCredential so legacy OPENAI_API_KEY files and non-subscription
	// auth_modes follow the exact same classification as `al dispatch quota`.
	cred, fail := parseCodexCredential(raw)
	if fail.status != "" {
		return nil, isolatedAuthInvalid(agentCodex)
	}
	if err := requireIsolatedFresh(agentCodex, cred.expires, minRemaining, now); err != nil {
		return nil, err
	}
	var parsed struct {
		Mode   string `json:"auth_mode"`
		Tokens struct {
			Access  string `json:"access_token"`
			IDToken string `json:"id_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil, isolatedAuthInvalid(agentCodex)
	}
	mode := parsed.Mode
	if mode == "" {
		mode = codexChatGPT
	}
	// Project ONLY the ChatGPT subscription token fields, omitting OPENAI_API_KEY
	// and the host refresh_token by construction.
	projected := struct {
		Mode        string `json:"auth_mode"`
		LastRefresh string `json:"last_refresh"`
		Tokens      struct {
			Access  string `json:"access_token"`
			IDToken string `json:"id_token,omitempty"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id,omitempty"`
		} `json:"tokens"`
	}{
		Mode:        mode,
		LastRefresh: now.UTC().Format(time.RFC3339),
	}
	projected.Tokens.Access = parsed.Tokens.Access
	projected.Tokens.IDToken = parsed.Tokens.IDToken
	projected.Tokens.Refresh = ""
	projected.Tokens.Account = parsed.Tokens.Account
	return json.Marshal(projected)
}

func projectIsolatedAntigravityAuth(raw []byte, minRemaining time.Duration, now time.Time) ([]byte, error) {
	var parsed struct {
		Method string `json:"auth_method"`
		Email  string `json:"id_token_email"`
		Token  struct {
			Access    string          `json:"access_token"`
			TokenType string          `json:"token_type"`
			Expires   json.RawMessage `json:"expiry"`
		} `json:"token"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Method != isolatedAuthMethodConsumer || strings.TrimSpace(parsed.Token.Access) == "" {
		return nil, isolatedAuthInvalid(agentAntigravity)
	}
	exp, ok := resolveIsolatedExpiry(parsed.Token.Expires, parsed.Token.Access)
	if !ok {
		return nil, isolatedAuthInvalid(agentAntigravity)
	}
	if err := requireIsolatedFresh(agentAntigravity, exp, minRemaining, now); err != nil {
		return nil, err
	}
	tokenType := parsed.Token.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}
	// Project ONLY the consumer access token and expiry (omitting refresh_token).
	projected := struct {
		Method string `json:"auth_method"`
		Email  string `json:"id_token_email,omitempty"`
		Token  struct {
			Access    string `json:"access_token"`
			TokenType string `json:"token_type"`
			Expiry    string `json:"expiry"`
		} `json:"token"`
	}{
		Method: parsed.Method,
		Email:  parsed.Email,
	}
	projected.Token.Access = parsed.Token.Access
	projected.Token.TokenType = tokenType
	projected.Token.Expiry = exp.UTC().Format(time.RFC3339Nano)
	return json.Marshal(projected)
}

func projectIsolatedGrokAuth(raw []byte, minRemaining time.Duration, now time.Time) ([]byte, error) {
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
	if json.Unmarshal(raw, &entries) != nil || len(entries) == 0 {
		return nil, isolatedAuthInvalid(agentGrok)
	}
	// Match grokFileCredential's unambiguous single first-party OIDC slot rule:
	// fail closed if multiple first-party OIDC slots exist (ambiguous account),
	// and exclude any unrelated API-key or foreign-issuer slots by construction.
	var chosenSlot string
	var chosen *grokProjectedSession
	for slot, entry := range entries {
		issuer, clientID, ok := strings.Cut(slot, "::")
		if !ok || issuer != grokIssuer || clientID == "" {
			continue
		}
		if entry.Mode != "oidc" || strings.TrimSpace(entry.Key) == "" {
			continue
		}
		if entry.ClientID != "" && entry.ClientID != clientID {
			return nil, isolatedAuthInvalid(agentGrok)
		}
		if customEndpoint(entry.Issuer, grokIssuer) {
			return nil, isolatedAuthInvalid(agentGrok)
		}
		if chosen != nil {
			return nil, errors.New("grok credentials file contains multiple first-party OIDC accounts; isolate one subscription account before running isolated dispatch")
		}
		copied := entry
		if copied.Issuer == "" {
			copied.Issuer = grokIssuer
		}
		if copied.ClientID == "" {
			copied.ClientID = clientID
		}
		chosenSlot = slot
		chosen = &copied
	}
	if chosen == nil {
		return nil, isolatedAuthInvalid(agentGrok)
	}
	exp, ok := resolveIsolatedExpiry(chosen.Expires, chosen.Key)
	if !ok {
		return nil, isolatedAuthInvalid(agentGrok)
	}
	if err := requireIsolatedFresh(agentGrok, exp, minRemaining, now); err != nil {
		return nil, err
	}
	expJSON, err := json.Marshal(exp.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	chosen.Expires = expJSON
	// Project ONLY the single validated OIDC slot without refresh_token.
	return json.Marshal(map[string]grokProjectedSession{chosenSlot: *chosen})
}

func projectIsolatedMuseAuth(raw []byte, minRemaining time.Duration, now time.Time) ([]byte, error) {
	var parsed struct {
		Providers struct {
			Meta *struct {
				Access       string          `json:"access_token"`
				Refresh      string          `json:"refresh_token"`
				Base         string          `json:"api_base_url"`
				Mechanism    string          `json:"mechanism"`
				Storage      string          `json:"storage"`
				ObtainedVia  string          `json:"obtained_via"`
				SubsActive   *bool           `json:"subs_active"`
				UserEmail    string          `json:"user_email"`
				UserFullName string          `json:"user_full_name"`
				Expires      json.RawMessage `json:"expires_at"`
			} `json:"meta"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Providers.Meta == nil {
		return nil, isolatedAuthInvalid(agentMuse)
	}
	meta := parsed.Providers.Meta
	if meta.Mechanism != "oauth" || meta.Storage == isolatedStorageKeychain || strings.TrimSpace(meta.Access) == "" {
		return nil, isolatedAuthInvalid(agentMuse)
	}
	if meta.Base != "" && customEndpoint(meta.Base, museBase) && customEndpoint(meta.Base, museBase+"/v1") {
		return nil, isolatedAuthInvalid(agentMuse)
	}
	exp, ok := resolveIsolatedExpiry(meta.Expires, meta.Access)
	if !ok {
		return nil, isolatedAuthInvalid(agentMuse)
	}
	// Native file-backed Muse OAuth logins without refresh_token store an opaque
	// bearer token with no local expires_at and cannot rotate a host refresh
	// token. Refreshable logins or files carrying expires_at require freshness.
	if exp != nil || strings.TrimSpace(meta.Refresh) != "" {
		if err := requireIsolatedFresh(agentMuse, exp, minRemaining, now); err != nil {
			return nil, err
		}
	}
	// Project ONLY providers.meta OAuth subscription fields (omitting foreign
	// providers.*, api_key, refresh_token, and any extra top-level entries).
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
	outMeta := projectedMeta{
		Access:       meta.Access,
		Base:         meta.Base,
		Mechanism:    meta.Mechanism,
		ObtainedVia:  meta.ObtainedVia,
		SubsActive:   meta.SubsActive,
		UserEmail:    meta.UserEmail,
		UserFullName: meta.UserFullName,
	}
	if exp != nil {
		outMeta.ExpiresAt = exp.UTC().Format(time.RFC3339Nano)
	}
	projected := struct {
		SchemaVersion int `json:"schema_version"`
		Providers     struct {
			Meta projectedMeta `json:"meta"`
		} `json:"providers"`
	}{
		SchemaVersion: 1,
	}
	projected.Providers.Meta = outMeta
	return json.Marshal(projected)
}
