package clients

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	projectroot "github.com/conn-castle/agent-layer/internal/root"
)

// MergeJSONSettingsArg overlays required settings on the last --settings
// object or file. When the caller passed a file path, the merged object is
// written to a private temporary file strictly outside excludeRoots so file
// contents stay out of argv and out of the repository; cleanup is non-nil only
// when a temporary file was created. Leave arguments after the option
// terminator untouched.
func MergeJSONSettingsArg(args []string, overrides map[string]any, excludeRoots ...string) ([]string, func(), error) {
	out := make([]string, 2, len(args)+2)
	var raw string
	found := false
	for len(args) > 0 && args[0] != "--" {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "--settings":
			if len(args) == 0 {
				return nil, nil, fmt.Errorf("--settings requires a JSON object or file path")
			}
			raw, args = args[0], args[1:]
		case strings.HasPrefix(arg, "--settings="):
			raw = strings.TrimPrefix(arg, "--settings=")
		default:
			out = append(out, arg)
			continue
		}
		found = true
	}
	fileBacked := false
	if found {
		var settings map[string]any
		var err error
		settings, fileBacked, err = decodeSettingsObject(raw)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(settings, overrides)
		overrides = settings
	}
	encoded, err := json.Marshal(overrides)
	if err != nil {
		return nil, nil, fmt.Errorf("encode --settings: %w", err)
	}
	value := string(encoded)
	var cleanup func()
	if fileBacked {
		path, err := writeTempSettingsFile(encoded, excludeRoots)
		if err != nil {
			return nil, nil, err
		}
		value = path
		cleanup = func() { _ = os.Remove(path) }
	}
	out[0], out[1] = "--settings", value
	return append(out, args...), cleanup, nil
}

func decodeSettingsObject(raw string) (map[string]any, bool, error) {
	trimmed := strings.TrimSpace(raw)
	data := []byte(trimmed)
	fileBacked := !strings.HasPrefix(trimmed, "{")
	if fileBacked {
		fileData, err := os.ReadFile(raw) // #nosec G304 -- caller-provided --settings file path.
		if err != nil {
			return nil, false, fmt.Errorf("read --settings file %q: %w", raw, err)
		}
		data = fileData
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, false, fmt.Errorf("--settings must be a JSON object")
	}
	return obj, fileBacked, nil
}

func writeTempSettingsFile(data []byte, excludeRoots []string) (string, error) {
	excluded := make([]string, 0, len(excludeRoots))
	for _, root := range excludeRoots {
		if root == "" {
			continue
		}
		// Keep excluding the workspace even if Git discovery fails.
		workspace, _ := projectroot.ContainingWorkspace(root)
		excluded = append(excluded, workspace)
	}

	var file *os.File
	discard := func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}
	path, err := projectroot.CreateTempOutside(excluded, func(parent string) (string, func(), error) {
		f, err := os.CreateTemp(parent, "al-settings-*.json")
		if err != nil {
			return "", nil, err
		}
		file = f
		return file.Name(), discard, nil
	})
	if err != nil {
		return "", fmt.Errorf("create merged --settings file: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		discard()
		return "", fmt.Errorf("write merged --settings file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close merged --settings file: %w", err)
	}
	return path, nil
}

// MergeArgs removes generated options explicitly supplied by the caller before
// appending passArgs unchanged. defaults must contain only options, with values
// either joined by '=' or following options named in valueOptions. aliases maps native
// alternative spellings to the generated spelling; an empty mapping marks a
// valueless short option that can precede a value option in a cluster.
// additive explicitly names native repeatable value options: retain their generated entries unless the
// caller supplies the same value. Repeated caller options remain unchanged.
// This is not a full native argument parser: flag-shaped separate caller values
// may still be mistaken for options. Use --option=value for such literal values.
func MergeArgs(defaults, passArgs []string, aliases map[string]string, valueOptions []string, additive ...string) []string {
	provided := make(map[string][]string)
	for i, arg := range passArgs {
		if arg == "--" {
			break
		}
		name, value, joined := strings.Cut(arg, "=")
		if canonical, ok := aliases[name]; ok {
			name = canonical
		} else if strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "--") && len(name) > 2 {
			// Skip only known valueless short options. Stop at the first value
			// option (including an unknown one), so -pMODEL is never read as -m.
			for j := 1; j < len(name); j++ {
				canonical, ok := aliases["-"+name[j:j+1]]
				if !ok {
					break
				}
				if canonical != "" {
					name = canonical
					break
				}
			}
		}
		if slices.Contains(additive, name) && !joined && i+1 < len(passArgs) && passArgs[i+1] != "--" {
			value = passArgs[i+1]
		}
		provided[name] = append(provided[name], value)
	}
	args := make([]string, 0, len(defaults)+len(passArgs))
	for i := 0; i < len(defaults); {
		start := i
		name, value, joined := strings.Cut(defaults[i], "=")
		i++
		if !joined && slices.Contains(valueOptions, name) && i < len(defaults) {
			value = defaults[i]
			i++
		}
		values, overridden := provided[name]
		if slices.Contains(additive, name) {
			overridden = slices.Contains(values, value)
		}
		if !overridden {
			args = append(args, defaults[start:i]...)
		}
	}
	return append(args, passArgs...)
}
