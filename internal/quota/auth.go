package quota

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
	"github.com/conn-castle/agent-layer/internal/root"
)

const (
	jsonExt                  = ".json"
	authFilename             = "auth.json"
	nativeConfig             = "config.toml"
	claudeCredentials        = ".credentials.json"
	claudeConfigEnv          = "CLAUDE_CONFIG_DIR"
	codexHomeEnv             = "CODEX_HOME"
	codexChatGPT             = "chatgpt"
	grokIssuer               = "https://auth.x.ai"
	keyringUnavailable       = "credential_store_unavailable"
	credentialStoreFile      = "file"
	credentialStoreKeychain  = "keychain"
	credentialStoreKeyring   = "keyring"
	credentialStoreAuto      = "auto"
	keyringServiceAttr       = "service"
	keyringUsernameAttr      = "username"
	flagYes                  = "yes"
	reasonExpiredCredentials = "expired_credentials"       // #nosec G101 -- public result reason.
	reasonAccessExpired      = "access_token_expired"      // #nosec G101 -- public result reason.
	reasonScopeMismatch      = "credential_scope_mismatch" // #nosec G101 -- public result reason.
)

type credential struct {
	token          string
	account        string
	workspaceClaim string
	expires        *time.Time
	refreshExpires *time.Time
	refreshable    bool
	renewalUnknown bool
	loginExpires   *time.Time // Set by loadCredential.
	identity       *Subscription
	modelAuth      map[string]string
	useCredits     *bool
	native         *nativeCredential
	isolated       IsolatedCredential // Projected from this same read for an isolated Source.
	fallback       int                // How many preferred stores had no login before this one.
	grokClient     string             // The Grok client whose slot holds an isolated login.
}

func (c credential) expired(now time.Time) bool {
	return c.expires != nil && !now.Before(*c.expires)
}

func (c credential) authenticationFailure(reason string, now time.Time) failure {
	hasRenewal := c.canRenew(now)
	if reason == reasonExpiredCredentials {
		if !hasRenewal && !c.renewalUnknown {
			return failure{status: statusLoginExpired, reason: reason, reauth: ptr(true)}
		}
		fail := failure{status: statusCredentials, reason: reasonAccessExpired}
		if hasRenewal && c.refreshExpires != nil {
			fail.reauth = ptr(false)
		}
		return fail
	}
	if hasRenewal || c.renewalUnknown {
		// Rejection alone does not establish whether the refresh grant survives.
		return failure{status: statusCredentials, reason: reason}
	}
	if reason == credentialRevoked {
		return failure{status: statusLoginExpired, reason: reason, reauth: ptr(true)}
	}
	return failure{status: statusCredentials, reason: reason, reauth: ptr(true)}
}

func (c credential) canRenew(now time.Time) bool {
	return c.refreshable && (c.refreshExpires == nil || now.Before(*c.refreshExpires))
}

// loginDeadline returns when a person must sign in again, if known. A renewable
// login ends at its renewal limit, or with an access token that outlives it.
func (c credential) loginDeadline() *time.Time {
	if c.renewalUnknown || c.refreshable && c.refreshExpires == nil {
		return nil
	}
	if c.refreshable && (c.expires == nil || c.refreshExpires.After(*c.expires)) {
		return c.refreshExpires
	}
	return c.expires
}

func missingCredentials() failure {
	return failure{status: statusCredentials, reason: reasonMissingCredential, reauth: ptr(true)}
}

func invalidCredentials() failure {
	return failure{status: statusCredentials, reason: "invalid_credentials", reauth: ptr(true)}
}

func nonSubscription(reason string) failure {
	return failure{status: statusNonSubscription, reason: reason, reauth: ptr(false)}
}

func unsupportedAuth(reason string) failure {
	return failure{status: statusUnsupported, reason: reason}
}

type credentialSource struct {
	root, workspaceRoot, workDir, file, model string
	env                                       []string
	config                                    map[string]any
	selected                                  *credential // The login an isolated launch is renewing.
}

// Replaced in tests.
var (
	codexSystemConfig = "/etc/codex/config.toml"
	codexKeyringRead  = readCodexKeyring
)

func launchCredentialSource(project *config.ProjectConfig, workDir string, env []string, agent, model string) credentialSource {
	s := credentialSource{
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

func loadCredential(ctx context.Context, req Request, source Source) (credential, failure) {
	if ctx.Err() != nil {
		return credential{}, contextFailure(ctx)
	}
	s := credentialSource{file: source.File, workDir: req.WorkDir}
	if source.File == "" {
		s = launchCredentialSource(req.Project, req.WorkDir, req.Env, source.Agent, source.ConfiguredModel)
	}
	var auth credential
	var fail failure
	switch {
	case source.isolated != nil:
		auth, fail = source.isolated.load(ctx, s, source.Agent)
	case source.Agent == agentCodex:
		auth, _, fail = codexCredential(ctx, s)
	case source.Agent == agentClaude:
		auth, fail = claudeCredential(ctx, s)
	case source.Agent == agentGrok:
		auth, fail = grokCredential(s, grokFileCredential)
	case source.Agent == agentAntigravity:
		auth, _, _, fail = antigravityCredential(ctx, s)
	case source.Agent == agentMuse:
		auth, fail = museCredential(s, runtime.GOOS == platformDarwin)
	}
	if ctx.Err() != nil {
		return credential{}, contextFailure(ctx)
	}
	auth.loginExpires = auth.loginDeadline()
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

// searches reports whether a search for the login may reach the store that
// comes after this many preferred ones. Renewing an isolated launch's login
// stops at the store it came from, because a later one holds another login. An
// earlier one stays allowed: a client can move a login it renews there.
func (s credentialSource) searches(fallback int) bool {
	return s.selected == nil || fallback <= s.selected.fallback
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
		return clients.ResolveHome(path)
	}
	return clients.ResolvePath(s.workDir + string(os.PathSeparator) + path)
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

func credentialFile(path string) ([]byte, failure) {
	if path == "" {
		return nil, unsupportedAuth(reasonCredentialPath)
	}
	raw, err := readBoundedFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, missingCredentials()
	case err != nil:
		return nil, failure{status: statusCredentials, reason: "credential_file_unreadable"}
	default:
		return raw, failure{}
	}
}

func settingsFile(path string, output any) failure {
	raw, err := readBoundedFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return failure{}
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
	return failure{}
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
	return unixSeconds(data.Exp)
}

func macOSKeyring() keyringReader {
	if runtime.GOOS == platformDarwin {
		return readKeyring
	}
	return nil
}

func readKeyring(ctx context.Context, service, account string) ([]byte, failure) {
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
	return raw, failure{}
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

// codexCredential also returns the selected login record.
func codexCredential(ctx context.Context, s credentialSource) (credential, []byte, failure) {
	if s.file != "" {
		var raw []byte
		var fail failure
		if filepath.Base(s.file) == codexVaultFilename && filepath.Base(filepath.Dir(s.file)) == codexSecretsDirectory {
			raw, fail = readCodexVault(ctx, s.file, filepath.Dir(filepath.Dir(s.file)), readCodexKeyring)
		} else {
			raw, fail = credentialFile(s.file)
		}
		if fail.status != "" {
			return credential{}, nil, fail
		}
		auth, fail := parseCodexCredential(raw)
		return auth, raw, fail
	}
	settings, fail := codexLaunchSettings(s)
	if fail.status != "" {
		return credential{}, nil, fail
	}
	if settings.store == credentialStoreAuto && !s.searches(1) {
		settings.store = credentialStoreKeyring
	}
	raw, fallback, fail := codexStoredCredential(ctx, settings, codexKeyringRead)
	if fail.status != "" {
		return credential{}, nil, fail
	}
	auth, fail := parseCodexCredential(raw)
	if fail.status != "" {
		if settings.forceChatGPT && fail.status == statusNonSubscription {
			return credential{}, nil, failure{status: statusCredentials, reason: "codex_chatgpt_login_required", reauth: ptr(true)}
		}
		return credential{}, nil, fail
	}
	if settings.workspaces != nil && (!slices.Contains(settings.workspaces, auth.workspaceClaim) ||
		auth.account != "" && auth.account != auth.workspaceClaim) {
		return credential{}, nil, failure{status: statusCredentials, reason: "credential_workspace_mismatch", reauth: ptr(true)}
	}
	lockDir := settings.home
	if settings.store == credentialStoreKeyring || settings.store == credentialStoreAuto {
		lockDir = existingDirOrFallback(lockDir, osUserLockDir())
	}
	auth.native, auth.fallback = s.native(lockDir, codexHomeEnv, settings.home), fallback
	return auth, raw, failure{}
}

func parseCodexCredential(raw []byte) (credential, failure) {
	var data struct {
		Mode   string `json:"auth_mode"`
		APIKey string `json:"OPENAI_API_KEY"`
		Tokens struct {
			Access  string `json:"access_token"`
			IDToken string `json:"id_token"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return credential{}, invalidCredentials()
	}
	switch data.Mode {
	case "apikey", reasonAPIKey:
		return credential{}, nonSubscription(reasonAPIKey)
	case "":
		if data.APIKey != "" {
			return credential{}, nonSubscription(reasonAPIKey)
		}
	case codexChatGPT, "chatgptAuthTokens", "chatgpt_auth_tokens":
	default:
		return credential{}, unsupportedAuth(reasonCustomAuth)
	}
	if data.Tokens.Access == "" {
		return credential{}, invalidCredentials()
	}
	return credential{
		token: data.Tokens.Access, account: data.Tokens.Account, workspaceClaim: codexJWTAccount(data.Tokens.IDToken),
		expires: jwtExpiry(data.Tokens.Access), refreshable: data.Tokens.Refresh != "" &&
			(data.Mode == "" || data.Mode == codexChatGPT),
		identity: subscription(agentCodex, data.Tokens.Account, "", false),
	}, failure{}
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

// LoginFileMissing checks the selected file route under the final dispatch
// environment. Alternate or uncertain routes always defer to the provider.
// Only check file metadata, never open the credential store.
func LoginFileMissing(agent string, project *config.ProjectConfig, workDir string, env []string) bool {
	if project != nil && config.UsesAPIKeyAuth(project.Config, agent) {
		return false
	}
	s := credentialSource{root: project.Root, workspaceRoot: project.EffectiveWorkspaceRoot(), workDir: workDir, env: env}
	var path string
	switch agent {
	case agentCodex:
		if s.has("OPENAI_API_KEY") || !s.has(codexHomeEnv, "HOME") {
			return false
		}
		s.config = project.Config.Agents.Codex.AgentSpecific
		settings, fail := codexLaunchSettings(s)
		if fail.status != "" || settings.vault || (settings.store != "" && settings.store != credentialStoreFile) {
			return false
		}
		path = filepath.Join(settings.home, authFilename)
	case agentClaude:
		if !s.has(claudeConfigEnv, "HOME") {
			return false
		}
		home := s.home(claudeConfigEnv, ".claude")
		launch, settings, fail := claudeLaunchSettings(s, home, true)
		if fail.status != "" {
			return false
		}
		if token, fail := claudeValidateSettings(s, home, s.value(claudeConfigEnv), launch, settings); token != "" || fail.status != "" {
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
		file, keychain, fail := museCredentialPath(s, runtime.GOOS == platformDarwin)
		if keychain || fail.status != "" {
			return false
		}
		// A custom transport can authenticate independently of Muse's login file.
		var settings struct {
			EndpointTransport json.RawMessage `json:"endpoint_transport"`
		}
		if fail := settingsFile(filepath.Join(filepath.Dir(file), "settings.json"), &settings); fail.status != "" || settings.EndpointTransport != nil {
			return false
		}
		path = file
	default:
		return false
	}
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func codexLaunchSettings(s credentialSource) (codexSettings, failure) {
	home := s.home(codexHomeEnv, codex.HomeDirName)
	if home == "" {
		return codexSettings{}, unsupportedAuth(reasonCredentialPath)
	}
	var system, native map[string]any
	if runtime.GOOS != "windows" {
		if fail := settingsFile(codexSystemConfig, &system); fail.status != "" {
			return codexSettings{}, fail
		}
	}
	if fail := settingsFile(filepath.Join(home, nativeConfig), &native); fail.status != "" {
		return codexSettings{}, fail
	}
	// The managed project file serves as user config only when it is also
	// CODEX_HOME. Otherwise Codex loads it as a project layer if trusted.
	if clients.SamePath(home, filepath.Join(s.root, codex.HomeDirName)) {
		native = mergeSettings(native, s.config)
	}
	native = mergeSettings(system, native)
	profile, ok := codexProfile(native)
	if !ok {
		return codexSettings{}, unsupportedAuth(reasonCustomAuth)
	}
	native = mergeSettings(native, profile)
	native, fail := codexProjectSettings(s, home, native)
	if fail.status != "" {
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

func parseCodexSettings(s credentialSource, home string, native map[string]any) (codexSettings, failure) {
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
		return codexSettings{}, nonSubscription(reasonAPIKey)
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
			return codexSettings{}, failure{status: statusCredentials, reason: "codex_login_method_conflict", reauth: ptr(false)}
		}
		return codexSettings{}, nonSubscription(reasonAPIKey)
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
	}, failure{}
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

func codexProjectSettings(s credentialSource, home string, native map[string]any) (map[string]any, failure) {
	workspaceRoot := textFrom(s.workspaceRoot, s.root)
	cwd := clients.ResolvePath(textFrom(s.workDir, workspaceRoot))
	projectRoot, found, err := root.FindGitRoot(cwd)
	if err != nil {
		return nil, unsupportedAuth("provider_settings_unreadable")
	}
	if !found {
		projectRoot = clients.ResolvePath(workspaceRoot)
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
		if trust != "trusted" || clients.SamePath(home, folder) {
			continue
		}
		var layer map[string]any
		if fail := settingsFile(filepath.Join(folder, nativeConfig), &layer); fail.status != "" {
			return nil, fail
		}
		if clients.SamePath(dir, workspaceRoot) {
			layer = mergeSettings(layer, s.config)
		}
		// These auth-routing fields are user/system-only in the native loader.
		for _, key := range []string{"openai_base_url", "chatgpt_base_url", "model_provider", "model_providers", "profile", "profiles"} {
			delete(layer, key)
		}
		native = mergeSettings(native, layer)
	}
	return native, failure{}
}

// codexMainCheckoutTrust returns the trust level the selected Codex home
// records for the main checkout's Git root when projectRoot is the linked
// worktree's own Git root (not an independent nested Git repository), and ""
// otherwise.
func codexMainCheckoutTrust(s credentialSource, projectRoot string, projects map[string]any) string {
	if s.root == "" || s.workspaceRoot == "" || clients.SamePath(s.root, s.workspaceRoot) {
		return ""
	}
	wtGitRoot, found, err := root.FindGitRoot(clients.ResolvePath(s.workspaceRoot))
	if err != nil || !found || !clients.SamePath(projectRoot, wtGitRoot) {
		return ""
	}
	gitInfo, err := os.Stat(filepath.Join(projectRoot, ".git"))
	if err != nil || !gitInfo.Mode().IsRegular() {
		return ""
	}
	mainRoot := clients.ResolvePath(s.root)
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
		if !clients.SamePath(key, dir) {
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

// codexStoredCredential also returns how many preferred stores had no login.
func codexStoredCredential(ctx context.Context, settings codexSettings, read keyringReader) ([]byte, int, failure) {
	home := settings.home
	switch settings.store {
	case "", credentialStoreFile:
		raw, fail := credentialFile(filepath.Join(home, authFilename))
		return raw, 0, fail
	case credentialStoreKeyring, credentialStoreAuto:
		var raw []byte
		var fail failure
		if settings.vault {
			raw, fail = readCodexVault(ctx, filepath.Join(home, codexSecretsDirectory, codexVaultFilename), home, read)
		} else {
			raw, fail = read(ctx, "Codex Auth", codexKeyringAccount(home, "cli"))
		}
		if ctx.Err() != nil {
			return nil, 0, contextFailure(ctx)
		}
		if fail.status == "" {
			return raw, 0, failure{}
		}
		if settings.store == credentialStoreAuto && fail.reason == reasonMissingCredential {
			raw, fail = credentialFile(filepath.Join(home, authFilename))
			return raw, 1, fail
		}
		// Our helper cannot establish that Codex itself could not open an
		// inaccessible store. Falling back here could report an older login.
		return nil, 0, fail
	default:
		return nil, 0, unsupportedAuth(keyringUnavailable)
	}
}

func codexKeyringAccount(home, prefix string) string {
	home = clients.ResolvePath(home)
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
