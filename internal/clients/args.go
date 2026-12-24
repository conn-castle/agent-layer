package clients

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// MergeJSONSettingsArg ensures args carries a single --settings JSON object
// before "--" containing every entry in overrides. When args already includes
// --settings <json-or-file> or --settings=<json-or-file>, the last occurrence
// is parsed as a JSON object, overlaid with overrides, and earlier --settings
// occurrences before "--" are removed so last-wins providers cannot drop the
// required settings.
func MergeJSONSettingsArg(args []string, overrides map[string]any) ([]string, error) {
	if len(overrides) == 0 {
		return args, nil
	}
	type settingsSpan struct {
		start, end int
		raw        string
	}
	var spans []settingsSpan
	stop := len(args)
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			stop = i
			break
		}
		if args[i] == "--settings" {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("--settings requires a JSON object or file path")
			}
			spans = append(spans, settingsSpan{start: i, end: i + 2, raw: args[i+1]})
			i++
			continue
		}
		if raw, ok := strings.CutPrefix(args[i], "--settings="); ok {
			spans = append(spans, settingsSpan{start: i, end: i + 1, raw: raw})
		}
	}
	if len(spans) == 0 {
		encoded, err := json.Marshal(overrides)
		if err != nil {
			return nil, fmt.Errorf("encode --settings overrides: %w", err)
		}
		out := make([]string, 0, len(args)+2)
		out = append(out, "--settings", string(encoded))
		return append(out, args...), nil
	}

	last := spans[len(spans)-1]
	merged, err := decodeSettingsObject(last.raw)
	if err != nil {
		return nil, fmt.Errorf("merge --settings with auth_method settings: %w", err)
	}
	maps.Copy(merged, overrides)
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode merged --settings: %w", err)
	}

	out := make([]string, 0, len(args)+1)
	spanIdx := 0
	for i := 0; i < stop; {
		if spanIdx < len(spans) && i == spans[spanIdx].start {
			if spanIdx == len(spans)-1 {
				out = append(out, "--settings", string(encoded))
			}
			i = spans[spanIdx].end
			spanIdx++
			continue
		}
		out = append(out, args[i])
		i++
	}
	return append(out, args[stop:]...), nil
}

func decodeSettingsObject(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	data := []byte(trimmed)
	if !strings.HasPrefix(trimmed, "{") {
		fileData, err := os.ReadFile(raw) // #nosec G304 -- caller-provided --settings file path.
		if err != nil {
			return nil, fmt.Errorf("read --settings file %q: %w", raw, err)
		}
		data = fileData
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("--settings must be a JSON object")
	}
	return obj, nil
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
