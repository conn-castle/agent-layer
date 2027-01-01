package benchmark

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
)

const studyURLNameSegment = "name"

// studyMCPPreflight is deliberately derived from config.Config. It is a
// transport contract for the task container, not a benchmark-specific config
// model. Its values remain placeholder-bearing and therefore secret-free.
type studyMCPPreflight struct {
	Servers []studyMCPServer `json:"servers"`
}

type studyMCPServer struct {
	ID        string            `json:"id"`
	Transport string            `json:"transport"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

func studyMCPContract(configBytes []byte, source string) (studyMCPPreflight, []string, error) {
	cfg, err := config.ParseConfig(configBytes, source)
	if err != nil {
		return studyMCPPreflight{}, nil, err
	}
	if err := rejectLiteralStudyConfigSecrets(configBytes, source); err != nil {
		return studyMCPPreflight{}, nil, err
	}
	credentials := map[string]bool{}
	contract := studyMCPPreflight{Servers: []studyMCPServer{}}
	for _, server := range cfg.MCP.Servers {
		if server.Enabled == nil || !*server.Enabled {
			continue
		}
		values := append([]string{server.URL, server.Command}, server.Args...)
		values = append(values, mapValues(server.Headers)...)
		values = append(values, mapValues(server.Env)...)
		for _, value := range values {
			for _, name := range config.ExtractEnvVarNames(value) {
				if !config.IsBuiltInEnvVar(name) {
					credentials[name] = true
				}
			}
		}
		contract.Servers = append(contract.Servers, studyMCPServer{ID: server.ID, Transport: server.Transport, URL: server.URL, Headers: server.Headers, Command: server.Command, Args: server.Args, Env: server.Env})
	}
	for _, agent := range []struct {
		name    string
		enabled bool
		values  config.ProviderPassthrough
	}{
		{"antigravity", config.IsAgentEnabled(cfg.Agents.Antigravity.Enabled), cfg.Agents.Antigravity.AgentSpecific},
		{"claude", config.IsAgentEnabled(cfg.Agents.Claude.Enabled), cfg.Agents.Claude.AgentSpecific},
		{"codex", config.IsAgentEnabled(cfg.Agents.Codex.Enabled), cfg.Agents.Codex.AgentSpecific},
		{adapterGrok, config.IsAgentEnabled(cfg.Agents.Grok.Enabled), cfg.Agents.Grok.AgentSpecific},
	} {
		if !agent.enabled {
			continue
		}
		for _, name := range placeholderNames(reflect.ValueOf(agent.values)) {
			if !config.IsBuiltInEnvVar(name) {
				credentials[name] = true
			}
		}
	}
	return contract, slices.Sorted(maps.Keys(credentials)), nil
}

// Scan the decoded fields as written. The staged TOML includes disabled
// servers and unused transport fields that ParseConfig clears.
func rejectLiteralStudyConfigSecrets(configBytes []byte, source string) error {
	cfg, err := config.ParseConfigLenient(configBytes, source)
	if err != nil {
		return err
	}
	for i := range cfg.MCP.Servers {
		server := &cfg.MCP.Servers[i]
		// This enum selects the authentication flow and carries no credential.
		if server.Auth == config.MCPAuthOAuth {
			server.Auth = ""
		}
		for j, arg := range server.Args {
			if err := rejectLiteralMCPArgument(fmt.Sprintf("mcp.servers[%d].args[%d]", i, j), arg); err != nil {
				return err
			}
		}
	}
	return walkStudyConfigValue(reflect.ValueOf(*cfg), "", false)
}

var mcpEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MCP launchers can take a URL, header or environment assignment as a
// positional or --option=value argument. Keep argument contents out of errors.
func rejectLiteralMCPArgument(path, arg string) error {
	arg = strings.TrimSpace(arg)
	if flag, value, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(flag, "-") && !strings.ContainsAny(flag, ": ") {
		arg = strings.TrimSpace(value)
	}
	if name, value, ok := strings.Cut(arg, "="); ok && mcpEnvName.MatchString(name) {
		if secretBearingName(name) && !studyURLName(name) {
			return rejectLiteralCredential(path, name, value)
		}
		return rejectLiteralStudyURL(path, value)
	}
	if name, value, ok := strings.Cut(arg, ":"); ok && !strings.ContainsAny(name, "/?#") {
		if secretBearingName(name) {
			return rejectLiteralCredential(path, strings.TrimSpace(name), value)
		}
		// Strip a header name or URL scheme. In either case the URL
		// parser still sees the full authority, including any userinfo.
		arg = value
	}
	return rejectLiteralStudyURL(path, arg)
}

// walkStudyConfigValue retains credential context while descending raw
// provider-native values. A common representation is
// credentials = { value = "..." }; checking only the immediate key would
// incorrectly treat value as an ordinary setting and stage a literal secret.
func walkStudyConfigValue(value reflect.Value, path string, credentialContext bool) error {
	if !value.IsValid() {
		return nil
	}
	for value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	switch value.Kind() {
	case reflect.Struct:
		for index := range value.NumField() {
			field := value.Type().Field(index)
			if field.PkgPath != "" {
				continue
			}
			name := strings.Split(field.Tag.Get("toml"), ",")[0]
			if name == "" || name == "-" {
				name = field.Name
			}
			if err := walkStudyConfigValue(value.Field(index), joinStudyConfigPath(path, name), credentialContext || secretBearingName(name)); err != nil {
				return err
			}
		}
	case reflect.Map:
		iter := value.MapRange()
		for iter.Next() {
			key := fmt.Sprint(iter.Key().Interface())
			if err := walkStudyConfigValue(iter.Value(), joinStudyConfigPath(path, key), credentialContext || secretBearingName(key)); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for index := range value.Len() {
			valueContext := credentialContext
			if index > 0 {
				if previous, ok := studyConfigString(value.Index(index - 1)); ok {
					valueContext = valueContext || secretBearingFlag(previous)
				}
			}
			if err := walkStudyConfigValue(value.Index(index), fmt.Sprintf("%s[%d]", path, index), valueContext); err != nil {
				return err
			}
		}
	case reflect.String:
		return rejectLiteralStudyConfigString(path, value.String(), credentialContext)
	}
	return nil
}

func studyConfigString(value reflect.Value) (string, bool) {
	for value.IsValid() && (value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer) {
		if value.IsNil() {
			return "", false
		}
		value = value.Elem()
	}
	if !value.IsValid() || value.Kind() != reflect.String {
		return "", false
	}
	return value.String(), true
}

func joinStudyConfigPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func rejectLiteralStudyConfigString(path, value string, credentialContext bool) error {
	if flag, inlineValue, hasInlineValue := strings.Cut(strings.TrimSpace(value), "="); hasInlineValue && secretBearingFlag(flag) {
		return rejectLiteralStudyConfigString(path, inlineValue, true)
	}
	field := path[strings.LastIndex(path, ".")+1:]
	urlField := studyURLName(field)
	if !urlField && (credentialContext || secretBearingName(field)) {
		return rejectLiteralCredential(path, field, value)
	}
	// Any MCP field can carry a URL, including Referer and HTTPS_PROXY.
	if urlField || strings.HasPrefix(path, "mcp.servers[") {
		return rejectLiteralStudyURL(path, value)
	}
	return nil
}

func rejectLiteralStudyURL(path, value string) error {
	if key, found := envref.LiteralSecretQueryKey(value); found {
		return fmt.Errorf("%s contains literal credential-bearing URL query %q; use ${NAME}", path, key)
	}
	// A placeholder in the authority can make url.Parse reject the whole URL.
	literal := envref.Pattern.ReplaceAllString(strings.TrimSpace(value), "")
	if parsed, err := url.Parse(literal); err == nil && parsed.User != nil {
		if parsed.User.Username() != "" {
			return fmt.Errorf("%s contains a literal URL username; use ${NAME}", path)
		}
		if password, found := parsed.User.Password(); found && password != "" {
			return fmt.Errorf("%s contains a literal URL password; use ${NAME}", path)
		}
	}
	return nil
}

func rejectLiteralCredential(path, field, value string) error {
	residual := strings.TrimSpace(envref.Pattern.ReplaceAllString(value, ""))
	if residual == "" || (strings.EqualFold(field, "authorization") && strings.EqualFold(residual, "Bearer")) {
		return nil
	}
	return fmt.Errorf("%s contains a literal credential-bearing value; use ${NAME}", path)
}

func placeholderNames(value reflect.Value) []string {
	seen := map[string]bool{}
	var walk func(reflect.Value)
	walk = func(item reflect.Value) {
		if !item.IsValid() {
			return
		}
		for item.Kind() == reflect.Interface || item.Kind() == reflect.Pointer {
			if item.IsNil() {
				return
			}
			item = item.Elem()
		}
		switch item.Kind() {
		case reflect.String:
			for _, name := range config.ExtractEnvVarNames(item.String()) {
				seen[name] = true
			}
		case reflect.Map:
			iter := item.MapRange()
			for iter.Next() {
				walk(iter.Value())
			}
		case reflect.Slice, reflect.Array:
			for index := range item.Len() {
				walk(item.Index(index))
			}
		}
	}
	walk(value)
	return slices.Sorted(maps.Keys(seen))
}

func mapValues(values map[string]string) []string {
	keys := slices.Sorted(maps.Keys(values))
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, values[key])
	}
	return result
}

func secretBearingName(name string) bool {
	segments := credentialNameSegments(name)
	if len(segments) == 0 {
		return false
	}
	for _, segment := range segments {
		switch segment {
		case "authorization", "token", "secret", "password", "passwd", "cookie", "credential", "credentials", "apikey", "accesskey", "privatekey":
			return true
		}
	}
	if len(segments) == 1 && segments[0] == "auth" {
		return true
	}
	for index := range len(segments) - 1 {
		if ((segments[index] == "api" || segments[index] == "access") &&
			(segments[index+1] == credentialKeyName || segments[index+1] == "token")) ||
			(segments[index] == "private" && segments[index+1] == credentialKeyName &&
				(index+2 >= len(segments) || (segments[index+2] != "id" && segments[index+2] != "identifier" && segments[index+2] != studyURLNameSegment))) {
			return true
		}
	}
	return false
}

func studyURLName(name string) bool {
	segments := credentialNameSegments(name)
	for i, segment := range segments {
		switch segment {
		case "url", "uri", "endpoint":
			// A token_endpoint names a URL, but an endpoint_api_key names a secret.
			if i == len(segments)-1 || !secretBearingName(name) {
				return true
			}
		}
	}
	return false
}

// credentialNameSegments recognizes separators and camel-case boundaries. It
// deliberately does not use substring matching: tokenizer is a normal setting,
// while token and apiKey are credential-bearing identifiers.
func credentialNameSegments(name string) []string {
	var segments []string
	var word []rune
	runes := []rune(name)
	flush := func() {
		if len(word) != 0 {
			segments = append(segments, strings.ToLower(string(word)))
			word = nil
		}
	}
	for index, character := range runes {
		if !unicode.IsLetter(character) && !unicode.IsDigit(character) {
			flush()
			continue
		}
		if index > 0 && len(word) > 0 && unicode.IsUpper(character) {
			previous := runes[index-1]
			nextIsLower := index+1 < len(runes) && unicode.IsLower(runes[index+1])
			if unicode.IsLower(previous) || (unicode.IsUpper(previous) && nextIsLower) {
				flush()
			}
		}
		word = append(word, character)
	}
	flush()
	return segments
}

func secretBearingFlag(value string) bool {
	// Inline assignments already supply their value and don't consume the next argument.
	flag := strings.TrimSpace(value)
	return strings.HasPrefix(flag, "-") && !strings.Contains(flag, "=") && secretBearingName(strings.TrimLeft(flag, "-"))
}

func writeStudyMCPPreflight(path string, contract studyMCPPreflight) error {
	data, err := json.Marshal(contract)
	if err != nil {
		return err
	}
	return writeJSONBytes(path, data)
}
