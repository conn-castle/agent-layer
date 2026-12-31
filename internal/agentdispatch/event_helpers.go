package agentdispatch

import "strings"

func claudeResultIsError(raw map[string]any) bool {
	if isErr, ok := raw["is_error"].(bool); ok && isErr {
		return true
	}
	subtype, _ := raw["subtype"].(string)
	return strings.HasPrefix(subtype, "error")
}

func claudeTextDelta(raw map[string]any) (string, bool) {
	if delta, ok := mapValue(raw, "delta"); ok {
		return textFromDelta(delta)
	}
	if event, ok := mapValue(raw, "event"); ok {
		if delta, ok := mapValue(event, "delta"); ok {
			return textFromDelta(delta)
		}
	}
	return "", false
}

func textFromDelta(delta map[string]any) (string, bool) {
	if deltaType, _ := delta[jsonTypeKey].(string); deltaType != textDeltaActivity {
		return "", false
	}
	text, ok := delta[jsonTextKey].(string)
	return text, ok
}

func firstString(values map[string]any, keys ...string) (string, bool) {
	for _, key := range keys {
		if value, ok := values[key].(string); ok {
			return value, true
		}
	}
	return "", false
}

func mapValue(values map[string]any, key string) (map[string]any, bool) {
	value, ok := values[key].(map[string]any)
	return value, ok
}
