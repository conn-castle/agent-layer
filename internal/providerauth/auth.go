// Package providerauth loads, renews, and projects native subscription
// credentials for dispatch and quota telemetry.
package providerauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/jsontime"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/root"
)

const (
	// StatusUnsupported reports an unsupported provider or authentication configuration.
	StatusUnsupported = "unsupported"
	// StatusNonSubscription reports an API-key or non-subscription authentication mode.
	StatusNonSubscription = "non_subscription"
	// StatusCredentialsUnavailable reports missing, invalid, or expired access credentials.
	StatusCredentialsUnavailable = "credentials_unavailable"
	// StatusLoginExpired reports a login that can no longer be renewed without signing in again.
	StatusLoginExpired = "login_expired"
	// StatusAccountMismatch reports that a rotated or observed credential belongs to another account.
	StatusAccountMismatch = "account_mismatch"
	// StatusUnavailable reports a transient or operational failure reading credentials.
	StatusUnavailable = "unavailable"

	// ReasonAPIKey reports API-key authentication instead of a subscription login.
	ReasonAPIKey = "api_key"
	// ReasonExpiredCredentials reports an expired login that requires re-authentication.
	ReasonExpiredCredentials = "expired_credentials" // #nosec G101 -- public result reason.
	// ReasonAccessTokenExpired reports an expired access token whose renewal state is renewable or unknown.
	ReasonAccessTokenExpired = "access_token_expired" // #nosec G101 -- public result reason.
	// ReasonRevokedCredentials reports a login explicitly revoked by the provider.
	ReasonRevokedCredentials = "revoked_credentials" // #nosec G101 -- public result reason.
	// ReasonCredentialScopeMismatch reports an account or workspace mismatch across credential fields or reloads.
	ReasonCredentialScopeMismatch = "credential_scope_mismatch" // #nosec G101 -- public result reason.
	// ReasonOAuthScopeUnavailable reports that the login lacks the OAuth scope required for the operation.
	ReasonOAuthScopeUnavailable = "oauth_scope_unavailable"
	// ReasonTimeout reports that an operation exceeded its context deadline.
	ReasonTimeout = "timeout"
	// ReasonCanceled reports that an operation stopped due to context cancellation.
	ReasonCanceled = "canceled"
)

const (
	agentCodex              = "codex"
	agentClaude             = "claude"
	agentGrok               = "grok"
	agentMuse               = "muse"
	agentAntigravity        = "antigravity"
	maxPayloadSize          = 2 << 20
	jsonExt                 = ".json"
	authFilename            = "auth.json"
	nativeConfig            = "config.toml"
	claudeCredentials       = ".credentials.json"
	claudeConfigEnv         = "CLAUDE_CONFIG_DIR"
	codexHomeEnv            = "CODEX_HOME"
	codexChatGPT            = "chatgpt"
	grokIssuer              = "https://auth.x.ai"
	platformDarwin          = "darwin"
	reasonMissingCredential = "missing_credentials"
	reasonCustomEndpoint    = "custom_endpoint"
	reasonCustomAuth        = "custom_auth"
	reasonCredentialPath    = "credential_path_unavailable" // #nosec G101 -- sanitized status reason.
	keyringUnavailable      = "credential_store_unavailable"
	credentialStoreFile     = "file"
	credentialStoreKeychain = "keychain"
	credentialStoreAuto     = "auto"
	keyringServiceAttr      = "service"
	keyringUsernameAttr     = "username"
	flagYes                 = "yes"
)

// Request identifies a native subscription credential source to load or renew.
type Request struct {
	Agent           string
	Project         *config.ProjectConfig
	WorkDir         string
	Env             []string
	File            string
	ConfiguredModel string
}

// Identity holds a hashed, unverified principal derived from local login metadata.
type Identity struct {
	ID   string
	Tier string
}

// Credential holds a loaded subscription credential and its renewal metadata.
// The bearer token is unexported so formatters and encoders omit it.
type Credential struct {
	token          string
	Account        string `json:"-"`
	workspaceClaim string
	expires        *time.Time
	refreshExpires *time.Time
	refreshable    bool
	renewalUnknown bool
	LoginExpiresAt *time.Time // Set by Load.
	Identity       *Identity
	ModelAuth      map[string]string
	UseCredits     *bool
	native         *nativeCredential
	NoQuotaScope   bool // The login can run sessions but not read usage.
}

// Token returns the bearer access token.
func (c Credential) Token() string { return c.token }

// Format redacts the bearer token under every formatting verb.
func (c Credential) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "Credential{token: %d bytes}", len(c.token))
}

// Expired reports whether the credential's access token has expired at now.
func (c Credential) Expired(now time.Time) bool {
	return c.expires != nil && !now.Before(*c.expires)
}

// CanRenewNative reports whether the credential supports host-side native renewal at now.
func (c Credential) CanRenewNative(now time.Time) bool {
	return c.native != nil && c.canRenew(now)
}

// AuthenticationFailure classifies a credential rejection or expiration using
// local renewal metadata.
func (c Credential) AuthenticationFailure(reason string, now time.Time) Failure {
	hasRenewal := c.canRenew(now)
	if reason == ReasonExpiredCredentials {
		if !hasRenewal && !c.renewalUnknown {
			return Failure{Status: StatusLoginExpired, Reason: reason, Reauth: ptr(true)}
		}
		fail := Failure{Status: StatusCredentialsUnavailable, Reason: ReasonAccessTokenExpired}
		if hasRenewal && c.refreshExpires != nil {
			fail.Reauth = ptr(false)
		}
		return fail
	}
	if hasRenewal || c.renewalUnknown {
		// Rejection alone does not establish whether the refresh grant survives.
		return Failure{Status: StatusCredentialsUnavailable, Reason: reason}
	}
	if reason == ReasonRevokedCredentials {
		return Failure{Status: StatusLoginExpired, Reason: reason, Reauth: ptr(true)}
	}
	return Failure{Status: StatusCredentialsUnavailable, Reason: reason, Reauth: ptr(true)}
}

func (c Credential) canRenew(now time.Time) bool {
	return c.refreshable && (c.refreshExpires == nil || now.Before(*c.refreshExpires))
}

// loginDeadline returns when a person must sign in again, if known. A renewable
// login ends at its renewal limit, or with an access token that outlives it.
func (c Credential) loginDeadline() *time.Time {
	if c.renewalUnknown || c.refreshable && c.refreshExpires == nil {
		return nil
	}
	if c.refreshable && (c.expires == nil || c.refreshExpires.After(*c.expires)) {
		return c.refreshExpires
	}
	return c.expires
}

// Failure describes a sanitized credential loading or renewal failure without
// exposing credential content.
type Failure struct {
	Status    string
	Reason    string
	Reauth    *bool
	Retryable bool
	renewal   string // Why native renewal could not finish, without credential content.
}

// HashPrincipal returns the canonical hashed principal identifier for an agent.
func HashPrincipal(agent, principal string) string {
	if principal == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(principal))
	return fmt.Sprintf("%s:%x", agent, sum[:])
}

func localIdentity(agent, principal, tier string) *Identity {
	return &Identity{ID: HashPrincipal(agent, principal), Tier: tier}
}

func missingCredentials() Failure {
	return Failure{Status: StatusCredentialsUnavailable, Reason: reasonMissingCredential, Reauth: ptr(true)}
}

func invalidCredentials() Failure {
	return Failure{Status: StatusCredentialsUnavailable, Reason: "invalid_credentials", Reauth: ptr(true)}
}

func nonSubscription(reason string) Failure {
	return Failure{Status: StatusNonSubscription, Reason: reason, Reauth: ptr(false)}
}

func unsupportedAuth(reason string) Failure {
	return Failure{Status: StatusUnsupported, Reason: reason}
}

func unavailable(reason string) Failure {
	return Failure{Status: StatusUnavailable, Reason: reason}
}

func transientFailure(reason string) Failure {
	return Failure{Status: StatusUnavailable, Reason: reason, Retryable: true}
}

func contextFailure(ctx context.Context) Failure {
	if ctx.Err() == context.DeadlineExceeded {
		return transientFailure(ReasonTimeout)
	}
	return transientFailure(ReasonCanceled)
}

// credentialHost supplies the host inputs for one operation and all its rereads.
// A nil Claude or Muse reader means the platform has no Keychain support.
type credentialHost struct {
	codexSystemConfig     string
	claudeManagedSettings string
	osUserHome            func() string
	codexKeyring          keyringReader
	claudeKeyring         keyringReader
	antigravityKeyring    keyringReader
	museKeyring           keyringReader
	renewalMaxBudget      time.Duration
}

func systemCredentialHost() credentialHost {
	return credentialHost{
		codexSystemConfig:     "/etc/codex/config.toml",
		claudeManagedSettings: claudeManagedSettingsPath(),
		osUserHome:            osUserHome,
		codexKeyring:          readCodexKeyring,
		claudeKeyring:         macOSKeyring(),
		antigravityKeyring:    readKeyring,
		museKeyring:           macOSKeyring(),
		renewalMaxBudget:      nativeRenewalMaxBudget,
	}
}

type credentialSource struct {
	host                                      credentialHost
	root, workspaceRoot, workDir, file, model string
	env                                       []string
	config                                    map[string]any
}

func (h credentialHost) launchCredentialSource(project *config.ProjectConfig, workDir string, env []string, agent, model string) credentialSource {
	s := credentialSource{
		host: h,
		root: project.Root, workspaceRoot: project.EffectiveWorkspaceRoot(), workDir: workDir, model: model,
		env: clients.BuildEnv(env, project.Env, nil),
	}
	switch agent {
	case agentCodex:
		s.env = codex.ConfigureEnvironmentForWorkspace(s.root, s.workspaceRoot, s.env, project.Config.Agents.Codex, nil)
		s.config = project.Config.Agents.Codex.AgentSpecific
	case agentClaude:
		s.env = claude.ConfigureEnvironmentForWorkspace(s.root, s.workspaceRoot, s.env, project.Config.Agents.Claude, nil)
		s.config = project.Config.Agents.Claude.AgentSpecific
	case agentGrok:
		s.env = grok.ConfigureEnvironmentForWorkspace(s.root, s.workspaceRoot, s.env, project.Config.Agents.Grok, nil)
	case agentAntigravity:
		s.config = project.Config.Agents.Antigravity.AgentSpecific
	}
	return s
}

// Load reads the selected native or detached subscription credential for req.
func Load(ctx context.Context, req Request) (Credential, Failure) {
	return systemCredentialHost().load(ctx, req)
}

func (h credentialHost) load(ctx context.Context, req Request) (Credential, Failure) {
	if ctx.Err() != nil {
		return Credential{}, contextFailure(ctx)
	}
	s := credentialSource{host: h, file: req.File, workDir: req.WorkDir}
	if req.File == "" {
		if req.Project == nil {
			return Credential{}, unsupportedAuth(reasonCredentialPath)
		}
		s = h.launchCredentialSource(req.Project, req.WorkDir, req.Env, req.Agent, req.ConfiguredModel)
	}
	var auth Credential
	var fail Failure
	switch req.Agent {
	case agentCodex:
		auth, _, fail = codexCredential(ctx, s)
	case agentClaude:
		auth, fail = claudeCredential(ctx, s)
	case agentGrok:
		auth, _, fail = grokCredential(s, false)
	case agentAntigravity:
		auth, _, _, fail = antigravityCredential(ctx, s)
	case agentMuse:
		auth, fail = museCredential(s)
	default:
		return Credential{}, unsupportedAuth("provider_not_supported")
	}
	if ctx.Err() != nil {
		return Credential{}, contextFailure(ctx)
	}
	auth.LoginExpiresAt = auth.loginDeadline()
	return auth, fail
}

func (s credentialSource) value(key string) string {
	value, _ := clients.GetEnv(s.env, key)
	return value
}

func (s credentialSource) has(names ...string) bool {
	for _, name := range names {
		if s.value(name) != "" {
			return true
		}
	}
	return false
}

func (s credentialSource) enabledFlag(names ...string) bool {
	for _, name := range names {
		switch strings.ToLower(strings.TrimSpace(s.value(name))) {
		case "1", "true", flagYes, "on":
			return true
		}
	}
	return false
}

func existingDirOrFallback(dir, fallback string) string {
	if dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return fallback
}

func (s credentialSource) home(override, defaultDirectory string) string {
	if value := s.value(override); value != "" {
		return s.absolute(value)
	}
	if value := s.value("HOME"); value != "" {
		return filepath.Join(s.absolute(value), defaultDirectory)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, defaultDirectory)
}

func (s credentialSource) absolute(path string) string {
	if filepath.IsAbs(path) || s.workDir == "" {
		return providerhome.ResolveHome(path)
	}
	return providerhome.ResolvePath(s.workDir + string(os.PathSeparator) + path)
}

func readBoundedFile(path string) ([]byte, error) {
	file, err := fsutil.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxPayloadSize+1))
	if len(raw) > maxPayloadSize {
		return nil, errors.New("file exceeds read limit")
	}
	return raw, err
}

func credentialFile(path string) ([]byte, Failure) {
	if path == "" {
		return nil, unsupportedAuth(reasonCredentialPath)
	}
	raw, err := readBoundedFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, missingCredentials()
	case err != nil:
		return nil, Failure{Status: StatusCredentialsUnavailable, Reason: "credential_file_unreadable"}
	default:
		return raw, Failure{}
	}
}

func settingsFile(path string, output any) Failure {
	raw, err := readBoundedFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Failure{}
	}
	if err == nil {
		if filepath.Ext(path) == jsonExt {
			err = json.Unmarshal(raw, output)
		} else {
			err = toml.Unmarshal(raw, output)
		}
	}
	if err != nil {
		return unsupportedAuth("provider_settings_unreadable")
	}
	return Failure{}
}

func table(values map[string]any, key string) map[string]any {
	out, _ := values[key].(map[string]any)
	return out
}

func setting(values map[string]any, key string) string {
	out, _ := values[key].(string)
	return out
}

func textFrom(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func ptr[T any](v T) *T { return &v }

func rawJSONAbsent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

// decodeMember decodes the value at an exact key path of a JSON object. Every
// login file and keyring record is decoded here, so ordinary and isolated
// selection read the same fields.
func decodeMember(raw []byte, out any, keys ...string) Failure {
	for _, key := range keys {
		var members map[string]json.RawMessage
		if json.Unmarshal(raw, &members) != nil || members == nil {
			return invalidCredentials()
		}
		if raw = members[key]; rawJSONAbsent(raw) {
			return missingCredentials()
		}
	}
	if t := reflect.TypeOf(out).Elem(); t.Kind() == reflect.Struct {
		var fail Failure
		if raw, fail = exactObject(raw, t); fail.Status != "" {
			return fail
		}
	}
	if json.Unmarshal(raw, out) != nil {
		return invalidCredentials()
	}
	return Failure{}
}

// exactObject returns the object in raw with only the last value of each key,
// and rejects keys that match a field of t only when case is ignored. Decoding
// raw itself would merge repeated objects and accept case variants, so another
// entry could supply or override part of the selected login.
func exactObject(raw []byte, t reflect.Type) ([]byte, Failure) {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return nil, invalidCredentials()
	}
	for _, field := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" {
			continue // An embedded struct, whose own fields are also visited.
		}
		nested := field.Type.Kind() == reflect.Struct
		for key := range members {
			switch {
			case key == name || !strings.EqualFold(key, name):
			case nested: // A second token set may belong to another account.
				return nil, Failure{Status: StatusCredentialsUnavailable, Reason: ReasonCredentialScopeMismatch}
			default:
				return nil, invalidCredentials()
			}
		}
		if nested && !rawJSONAbsent(members[name]) {
			object, fail := exactObject(members[name], field.Type)
			if fail.Status != "" {
				return nil, fail
			}
			members[name] = object
		}
	}
	object, err := json.Marshal(members)
	if err != nil {
		return nil, invalidCredentials()
	}
	return object, Failure{}
}

func decodeJWTClaims(token string, claims any) bool {
	_, rest, ok := strings.Cut(token, ".")
	payload, _, end := strings.Cut(rest, ".")
	if !ok || !end {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	return err == nil && json.Unmarshal(raw, claims) == nil
}

func jwtExpiry(token string) *time.Time {
	var data struct{ Exp int64 }
	if !decodeJWTClaims(token, &data) {
		return nil
	}
	// Unverified claims check local eligibility. The provider verifies identity.
	return jsontime.UnixSeconds(data.Exp)
}

func macOSKeyring() keyringReader {
	if runtime.GOOS == platformDarwin {
		return readKeyring
	}
	return nil
}

func readKeyring(ctx context.Context, service, account string) ([]byte, Failure) {
	var path string
	var args []string
	lookupTimeout := 2 * time.Second
	switch runtime.GOOS {
	case platformDarwin:
		path = "/usr/bin/security"
		// Allow time to answer the system's one-time access prompt.
		lookupTimeout = 10 * time.Second
		args = []string{"find-generic-password", "-s", service, "-w"}
		if account != "" {
			args = append(args, "-a", account)
		}
	case "linux":
		path = "/usr/bin/secret-tool"
		args = []string{"lookup", keyringServiceAttr, service, keyringUsernameAttr, account}
	default:
		return nil, unsupportedAuth(keyringUnavailable)
	}
	// Only the OS-installed executable and fixed read operations are used.
	callCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	cmd := exec.CommandContext(callCtx, path, args...) // #nosec G204 -- absolute OS utility paths and fixed lookup arguments.
	cmd.WaitDelay = 100 * time.Millisecond
	var output cappedWriter
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil || output.Len() == 0 {
		if ctx.Err() != nil {
			return nil, contextFailure(ctx)
		}
		if callCtx.Err() != nil {
			return nil, unsupportedAuth("credential_store_timeout")
		}
		var status *exec.ExitError
		// The security tool returns errSecItemNotFound (-25300) as its
		// eight-bit process exit status. Other errors do not prove absence.
		if runtime.GOOS == platformDarwin && errors.As(err, &status) && status.ExitCode() == 44 {
			return nil, missingCredentials()
		}
		return nil, unsupportedAuth(keyringUnavailable)
	}
	raw := bytes.TrimSpace(output.Bytes())
	const prefix = "go-keyring-base64:"
	if bytes.HasPrefix(raw, []byte(prefix)) {
		decoded, err := base64.StdEncoding.DecodeString(string(raw[len(prefix):]))
		if err != nil {
			return nil, invalidCredentials()
		}
		raw = decoded
	}
	return raw, Failure{}
}

type cappedWriter struct{ buf bytes.Buffer }

func (w *cappedWriter) Write(data []byte) (int, error) {
	if len(data) > maxPayloadSize-w.buf.Len() {
		w.buf.Reset() // A truncated prefix may itself be valid JSON.
		return 0, errors.New("credential command output exceeds limit")
	}
	return w.buf.Write(data)
}

func (w *cappedWriter) Len() int      { return w.buf.Len() }
func (w *cappedWriter) Bytes() []byte { return w.buf.Bytes() }

// codexLogin is Codex's stored login record.
type codexLogin struct {
	Mode   string      `json:"auth_mode"`
	APIKey string      `json:"OPENAI_API_KEY"`
	Tokens codexTokens `json:"tokens"`
}

type codexTokens struct {
	Access  string `json:"access_token"`
	IDToken string `json:"id_token"`
	Refresh string `json:"refresh_token"`
	Account string `json:"account_id,omitempty"`
}

// codexCredential also returns the selected login record.
func codexCredential(ctx context.Context, s credentialSource) (Credential, codexLogin, Failure) {
	if s.file != "" {
		var raw []byte
		var fail Failure
		if filepath.Base(s.file) == codexVaultFilename && filepath.Base(filepath.Dir(s.file)) == codexSecretsDirectory {
			raw, fail = readCodexVault(ctx, s.file, filepath.Dir(filepath.Dir(s.file)), s.host.codexKeyring)
		} else {
			raw, fail = credentialFile(s.file)
		}
		if fail.Status != "" {
			return Credential{}, codexLogin{}, fail
		}
		return parseCodexCredential(raw)
	}
	settings, fail := codexLaunchSettings(s)
	if fail.Status != "" {
		return Credential{}, codexLogin{}, fail
	}
	raw, fail := codexStoredCredential(ctx, settings, s.host.codexKeyring)
	if fail.Status != "" {
		return Credential{}, codexLogin{}, fail
	}
	auth, login, fail := parseCodexCredential(raw)
	if fail.Status != "" {
		if settings.forceChatGPT && fail.Status == StatusNonSubscription {
			return Credential{}, codexLogin{}, Failure{Status: StatusCredentialsUnavailable, Reason: "codex_chatgpt_login_required", Reauth: ptr(true)}
		}
		return Credential{}, codexLogin{}, fail
	}
	if settings.workspaces != nil && (!slices.Contains(settings.workspaces, auth.workspaceClaim) ||
		auth.Account != "" && auth.Account != auth.workspaceClaim) {
		return Credential{}, codexLogin{}, Failure{Status: StatusCredentialsUnavailable, Reason: "credential_workspace_mismatch", Reauth: ptr(true)}
	}
	lockDir := settings.home
	if settings.store == "keyring" || settings.store == credentialStoreAuto {
		lockDir = existingDirOrFallback(lockDir, s.host.osUserLockDir())
	}
	auth.native = s.native(lockDir, codexHomeEnv, settings.home)
	return auth, login, Failure{}
}

func parseCodexCredential(raw []byte) (Credential, codexLogin, Failure) {
	var login codexLogin
	if fail := decodeMember(raw, &login); fail.Status != "" {
		return Credential{}, codexLogin{}, fail
	}
	switch login.Mode {
	case "apikey", ReasonAPIKey:
		return Credential{}, codexLogin{}, nonSubscription(ReasonAPIKey)
	case "":
		if login.APIKey != "" {
			return Credential{}, codexLogin{}, nonSubscription(ReasonAPIKey)
		}
	case codexChatGPT, "chatgptAuthTokens", "chatgpt_auth_tokens":
	default:
		return Credential{}, codexLogin{}, unsupportedAuth(reasonCustomAuth)
	}
	tokens := login.Tokens
	if tokens.Access == "" {
		return Credential{}, codexLogin{}, invalidCredentials()
	}
	return Credential{
		token: tokens.Access, Account: tokens.Account, workspaceClaim: codexJWTAccount(tokens.IDToken),
		expires: jwtExpiry(tokens.Access), refreshable: tokens.Refresh != "" &&
			(login.Mode == "" || login.Mode == codexChatGPT),
		Identity: localIdentity(agentCodex, tokens.Account, ""),
	}, login, Failure{}
}

func codexJWTAccount(token string) string {
	var claims struct {
		Auth struct {
			Account string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	_ = decodeJWTClaims(token, &claims)
	return claims.Auth.Account
}

type codexSettings struct {
	home, store  string
	workspaces   []string
	forceChatGPT bool
	vault        bool
}

// CheckFreshLogin reports whether the provider at binary is signed out under
// the final dispatch environment. It runs the provider's own status command
// only when the selected login file is missing. Inconclusive checks return an
// empty Failure, which leaves the decision to the provider. Provider output is
// never exposed.
func CheckFreshLogin(agent, binary string, project *config.ProjectConfig, workDir string, env []string) Failure {
	if !systemCredentialHost().loginFileMissing(agent, project, workDir, env) {
		return Failure{}
	}
	var args []string
	switch agent {
	case agentCodex:
		args = []string{"login", "status"}
	case agentClaude:
		args = []string{"auth", "status", "--json"}
	default: // Muse has no status command.
		return missingCredentials()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...) // #nosec G204 -- same provider as dispatch.
	cmd.Dir, cmd.Env, cmd.WaitDelay = workDir, env, time.Second
	if agent == agentCodex {
		output, err := cmd.CombinedOutput()
		if err == nil || ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
			return Failure{}
		}
		for line := range strings.Lines(string(output)) {
			if strings.TrimSpace(line) == "Not logged in" {
				return missingCredentials()
			}
		}
		return unavailable("login_status_failed")
	}
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	output, err := cmd.Output()
	if ctx.Err() == nil && (err == nil || cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1) &&
		json.Unmarshal(output, &status) == nil && status.LoggedIn != nil && !*status.LoggedIn {
		return missingCredentials()
	}
	return Failure{}
}

// loginFileMissing checks the selected file route. Alternate or uncertain
// routes always defer to the provider. Only check file metadata, never open the
// credential store.
func (h credentialHost) loginFileMissing(agent string, project *config.ProjectConfig, workDir string, env []string) bool {
	if project == nil || config.UsesAPIKeyAuth(project.Config, agent) {
		return false
	}
	s := credentialSource{host: h, root: project.Root, workspaceRoot: project.EffectiveWorkspaceRoot(), workDir: workDir, env: env}
	var path string
	switch agent {
	case agentCodex:
		if s.has("OPENAI_API_KEY") || !s.has(codexHomeEnv, "HOME") {
			return false
		}
		s.config = project.Config.Agents.Codex.AgentSpecific
		settings, fail := codexLaunchSettings(s)
		if fail.Status != "" || settings.vault || (settings.store != "" && settings.store != credentialStoreFile) {
			return false
		}
		path = filepath.Join(settings.home, authFilename)
	case agentClaude:
		if !s.has(claudeConfigEnv, "HOME") {
			return false
		}
		home := s.home(claudeConfigEnv, ".claude")
		launch, settings, fail := claudeLaunchSettings(s, home, true)
		if fail.Status != "" {
			return false
		}
		if token, fail := claudeValidateSettings(s, home, s.value(claudeConfigEnv), launch, settings); token != "" || fail.Status != "" {
			return false
		}
		if dir, ok := clients.GetEnv(launch, claudeSecureStorageEnv); ok {
			home = claudeSecureStorageDir(s, dir)
		}
		if home == "" {
			return false
		}
		path = filepath.Join(home, claudeCredentials)
	case agentMuse:
		if !s.has("XDG_CONFIG_HOME", "HOME") {
			return false
		}
		file, keychain, fail := museCredentialPath(s)
		if keychain || fail.Status != "" {
			return false
		}
		// A custom transport can authenticate independently of Muse's login file.
		var settings struct {
			EndpointTransport json.RawMessage `json:"endpoint_transport"`
		}
		if fail := settingsFile(filepath.Join(filepath.Dir(file), "settings.json"), &settings); fail.Status != "" || settings.EndpointTransport != nil {
			return false
		}
		path = file
	default:
		return false
	}
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func codexLaunchSettings(s credentialSource) (codexSettings, Failure) {
	home := s.home(codexHomeEnv, codex.HomeDirName)
	if home == "" {
		return codexSettings{}, unsupportedAuth(reasonCredentialPath)
	}
	var system, native map[string]any
	if runtime.GOOS != "windows" {
		if fail := settingsFile(s.host.codexSystemConfig, &system); fail.Status != "" {
			return codexSettings{}, fail
		}
	}
	if fail := settingsFile(filepath.Join(home, nativeConfig), &native); fail.Status != "" {
		return codexSettings{}, fail
	}
	// The managed project file serves as user config only when it is also
	// CODEX_HOME. Otherwise Codex loads it as a project layer if trusted.
	if providerhome.SamePath(home, filepath.Join(s.root, codex.HomeDirName)) {
		native = mergeSettings(native, s.config)
	}
	native = mergeSettings(system, native)
	profile, ok := codexProfile(native)
	if !ok {
		return codexSettings{}, unsupportedAuth(reasonCustomAuth)
	}
	native = mergeSettings(native, profile)
	native, fail := codexProjectSettings(s, home, native)
	if fail.Status != "" {
		return codexSettings{}, fail
	}
	return parseCodexSettings(s, home, native)
}

func codexProfile(native map[string]any) (map[string]any, bool) {
	raw, exists := native["profile"]
	if !exists {
		return nil, true
	}
	id, ok := raw.(string)
	profile := table(table(native, "profiles"), id)
	return profile, ok && profile != nil
}

func parseCodexSettings(s credentialSource, home string, native map[string]any) (codexSettings, Failure) {
	for _, key := range []string{"forced_login_method", "chatgpt_base_url", "model_provider", "openai_base_url", "cli_auth_credentials_store"} {
		if value, exists := native[key]; exists {
			if _, ok := value.(string); !ok {
				return codexSettings{}, unsupportedAuth(reasonCustomAuth)
			}
		}
	}
	method := setting(native, "forced_login_method")
	switch method {
	case "api":
		return codexSettings{}, nonSubscription(ReasonAPIKey)
	case "", codexChatGPT:
	default:
		return codexSettings{}, unsupportedAuth(reasonCustomAuth)
	}
	if customEndpoint(setting(native, "chatgpt_base_url"), "https://chatgpt.com/backend-api") {
		return codexSettings{}, unsupportedAuth(reasonCustomEndpoint)
	}
	if selected := setting(native, "model_provider"); selected != "" && selected != "openai" {
		return codexSettings{}, unsupportedAuth("custom_model_provider")
	}
	if s.has("OPENAI_FEDERATION_RULE_ID", "OPENAI_IDENTITY_TOKEN_FILE", "CODEX_AUTH_TOKEN", "CODEX_PROFILE") {
		return codexSettings{}, unsupportedAuth(reasonCustomAuth)
	}
	if strings.TrimSpace(s.value("CODEX_API_KEY")) != "" {
		if method == codexChatGPT {
			// The supported Codex release selects the environment key, then
			// rejects it under forced ChatGPT. Avoid its logout side effect.
			return codexSettings{}, Failure{Status: StatusCredentialsUnavailable, Reason: "codex_login_method_conflict", Reauth: ptr(false)}
		}
		return codexSettings{}, nonSubscription(ReasonAPIKey)
	}
	if strings.TrimSpace(s.value("CODEX_ACCESS_TOKEN")) != "" {
		return codexSettings{}, unsupportedAuth(reasonCustomAuth)
	}
	if customEndpoint(textFrom(s.value("OPENAI_BASE_URL"), setting(native, "openai_base_url")), "https://api.openai.com/v1") {
		return codexSettings{}, unsupportedAuth(reasonCustomEndpoint)
	}
	workspaces, ok := codexWorkspaceIDs(native["forced_chatgpt_workspace_id"])
	if !ok {
		return codexSettings{}, unsupportedAuth(reasonCustomAuth)
	}
	vault := runtime.GOOS == "windows"
	if raw, exists := table(native, "features")["secret_auth_storage"]; exists {
		var ok bool
		if vault, ok = raw.(bool); !ok {
			return codexSettings{}, unsupportedAuth(reasonCustomAuth)
		}
	}
	return codexSettings{
		home: home, store: setting(native, "cli_auth_credentials_store"), workspaces: workspaces,
		forceChatGPT: method == codexChatGPT, vault: vault,
	}, Failure{}
}

func codexWorkspaceIDs(raw any) ([]string, bool) {
	switch values := raw.(type) {
	case nil:
		return nil, true
	case string:
		return []string{values}, values != ""
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			id, ok := value.(string)
			if !ok || id == "" {
				return nil, false
			}
			result = append(result, id)
		}
		return result, len(result) > 0
	default:
		return nil, false
	}
}

func codexProjectSettings(s credentialSource, home string, native map[string]any) (map[string]any, Failure) {
	workspaceRoot := textFrom(s.workspaceRoot, s.root)
	cwd := providerhome.ResolvePath(textFrom(s.workDir, workspaceRoot))
	projectRoot, found, err := root.FindGitRoot(cwd)
	if err != nil {
		return nil, unsupportedAuth("provider_settings_unreadable")
	}
	if !found {
		projectRoot = providerhome.ResolvePath(workspaceRoot)
	}
	dirs := []string{}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
		if dir == projectRoot || filepath.Dir(dir) == dir {
			break
		}
	}
	slices.Reverse(dirs)
	projects := table(native, "projects")
	trust := codexTrustLevel(projects, projectRoot)
	if trust == "" && found {
		// A home that trusts only the main checkout still loads a linked
		// worktree's project layers, matching the linked-worktree trust check.
		// Explicit entries for the worktree root or any closer directory win.
		trust = codexMainCheckoutTrust(s, projectRoot, projects)
	}
	for _, dir := range dirs {
		if explicit := codexTrustLevel(projects, dir); explicit != "" {
			trust = explicit
		}
		folder := filepath.Join(dir, codex.HomeDirName)
		if trust != "trusted" || providerhome.SamePath(home, folder) {
			continue
		}
		var layer map[string]any
		if fail := settingsFile(filepath.Join(folder, nativeConfig), &layer); fail.Status != "" {
			return nil, fail
		}
		if providerhome.SamePath(dir, workspaceRoot) {
			layer = mergeSettings(layer, s.config)
		}
		// These auth-routing fields are user/system-only in the native loader.
		for _, key := range []string{"openai_base_url", "chatgpt_base_url", "model_provider", "model_providers", "profile", "profiles"} {
			delete(layer, key)
		}
		native = mergeSettings(native, layer)
	}
	return native, Failure{}
}

// codexMainCheckoutTrust returns the trust level the selected Codex home
// records for the main checkout's Git root when projectRoot is the linked
// worktree's own Git root (not an independent nested Git repository), and ""
// otherwise.
func codexMainCheckoutTrust(s credentialSource, projectRoot string, projects map[string]any) string {
	if s.root == "" || s.workspaceRoot == "" || providerhome.SamePath(s.root, s.workspaceRoot) {
		return ""
	}
	wtGitRoot, found, err := root.FindGitRoot(providerhome.ResolvePath(s.workspaceRoot))
	if err != nil || !found || !providerhome.SamePath(projectRoot, wtGitRoot) {
		return ""
	}
	gitInfo, err := os.Stat(filepath.Join(projectRoot, ".git"))
	if err != nil || !gitInfo.Mode().IsRegular() {
		return ""
	}
	mainRoot := providerhome.ResolvePath(s.root)
	if gitRoot, found, err := root.FindGitRoot(mainRoot); err == nil && found {
		mainRoot = gitRoot
	}
	return codexTrustLevel(projects, mainRoot)
}

func codexTrustLevel(projects map[string]any, dir string) string {
	if level := setting(table(projects, dir), "trust_level"); level != "" {
		return level
	}
	var matched string
	for _, key := range slices.Sorted(maps.Keys(projects)) {
		if !providerhome.SamePath(key, dir) {
			continue
		}
		level := setting(table(projects, key), "trust_level")
		if level == "" {
			continue
		}
		if level != "trusted" {
			return level
		}
		matched = level
	}
	return matched
}

func codexStoredCredential(ctx context.Context, settings codexSettings, read keyringReader) ([]byte, Failure) {
	home := settings.home
	switch settings.store {
	case "", credentialStoreFile:
		return credentialFile(filepath.Join(home, authFilename))
	case "keyring", credentialStoreAuto:
		var raw []byte
		var fail Failure
		if settings.vault {
			raw, fail = readCodexVault(ctx, filepath.Join(home, codexSecretsDirectory, codexVaultFilename), home, read)
		} else {
			raw, fail = read(ctx, "Codex Auth", codexKeyringAccount(home, "cli"))
		}
		if ctx.Err() != nil {
			return nil, contextFailure(ctx)
		}
		if fail.Status == "" {
			return raw, Failure{}
		}
		if settings.store == credentialStoreAuto && fail.Reason == reasonMissingCredential {
			return credentialFile(filepath.Join(home, authFilename))
		}
		// Our helper cannot establish that Codex itself could not open an
		// inaccessible store. Falling back here could report an older login.
		return nil, fail
	default:
		return nil, unsupportedAuth(keyringUnavailable)
	}
}

func codexKeyringAccount(home, prefix string) string {
	home = providerhome.ResolvePath(home)
	sum := sha256.Sum256([]byte(strings.ToValidUTF8(home, "\uFFFD")))
	return fmt.Sprintf("%s|%x", prefix, sum[:8])
}

func customEndpoint(selected, official string) bool {
	return selected != "" && strings.TrimRight(selected, "/") != official
}

func mergeSettings(base, overlay map[string]any) map[string]any {
	if len(overlay) == 0 {
		return base
	}
	if base == nil {
		base = make(map[string]any, len(overlay))
	}
	for key, value := range overlay {
		if nested, ok := value.(map[string]any); ok {
			base[key] = mergeSettings(table(base, key), nested)
		} else {
			base[key] = value
		}
	}
	return base
}
