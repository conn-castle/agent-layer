package agentdispatch

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"
)

const (
	structuredJSONBufferBytes = 64 * 1024
	structuredJSONMaxDepth    = 256
	structuredJSONKeyBytes    = 256
	grokEventDataBytes        = structuredJSONBufferBytes
	grokToolUpdateTextBytes   = 512
	jsonErrorKey              = "error"
	jsonFalseLiteral          = "false"
	jsonContentKey            = "content"
	jsonDataKey               = "data"
	jsonMessageKey            = "message"
	jsonNameKey               = "name"
	jsonReasonKey             = "reason"
	jsonResponseKey           = "response"
	jsonResultKey             = "result"
	jsonStatusKey             = "status"
	jsonTextKey               = "text"
	jsonTypeKey               = "type"
	jsonEventKey              = "event"
	jsonKindKey               = "kind"
	claudeLineageContentLimit = 256
	claudeMCPServersLimit     = 256
)

type structuredScalar struct {
	Present bool
	Valid   bool
	Value   string
}

type claudeToolUseBlock struct {
	Type structuredScalar
	ID   structuredScalar
	Name structuredScalar
}

type claudeMCPServerStatus struct {
	Name   string
	Status string
}

// claudePermissionDenial is one entry of a terminal result's permission_denials.
type claudePermissionDenial struct {
	ToolName  structuredScalar
	ToolUseID structuredScalar
}

type claudeStructuredProjection struct {
	ParentToolUseID    structuredScalar
	TaskID             structuredScalar
	ToolUseID          structuredScalar
	Status             structuredScalar
	TaskType           structuredScalar
	HookEvent          structuredScalar
	NumTurns           structuredScalar
	ToolName           structuredScalar
	DecisionReasonType structuredScalar
	UsageReported      bool
	Content            []claudeToolUseBlock
	MCPServers         []claudeMCPServerStatus
	// PermissionDenials holds one entry per reported denial, however malformed,
	// so that no denial can be overlooked.
	PermissionDenials []claudePermissionDenial
	InvalidReason     string
}

type structuredRecord struct {
	Fields map[string]any
	Claude claudeStructuredProjection
}

// selectiveJSONReader validates one JSON value while retaining only the small
// set of fields used by Agent Dispatch. Unselected strings are scanned without
// buffering their contents, so command output does not determine memory use.
type selectiveJSONReader struct {
	reader              *bufio.Reader
	retainedStringBytes int
	record              *structuredRecord
	block               *claudeToolUseBlock
	mcpServer           *claudeMCPServerStatus
	denial              *claudePermissionDenial
	expectedMCPServers  map[string]struct{}
}

// structuredJSONLineReader exposes one JSONL record at a time without
// retaining the record. It consumes the newline but reports EOF to the JSON
// parser, allowing a malformed record to be skipped without losing the next
// provider event.
type structuredJSONLineReader struct {
	source    *bufio.Reader
	ended     bool
	sourceEOF bool
	sourceErr error
}

func (r *structuredJSONLineReader) Read(data []byte) (int, error) {
	if r.ended {
		return 0, io.EOF
	}
	for index := range data {
		value, err := r.source.ReadByte()
		if err != nil {
			r.ended = true
			if err == io.EOF {
				r.sourceEOF = true
			} else {
				r.sourceErr = err
			}
			if index > 0 {
				return index, nil
			}
			return 0, err
		}
		if value == '\n' {
			r.ended = true
			if index > 0 {
				return index, nil
			}
			return 0, io.EOF
		}
		data[index] = value
	}
	return len(data), nil
}

func newSelectiveJSONReader() *selectiveJSONReader {
	return &selectiveJSONReader{
		reader:              bufio.NewReaderSize(bytes.NewReader(nil), structuredJSONBufferBytes),
		retainedStringBytes: maxRetainedAnswerBytes,
	}
}

func (p *selectiveJSONReader) reset(reader io.Reader) {
	p.reader.Reset(reader)
}

func (p *selectiveJSONReader) discard() error {
	_, err := io.Copy(io.Discard, p.reader)
	return err
}

func (p *selectiveJSONReader) next() (structuredRecord, error) {
	first, err := p.readNonSpace()
	if err != nil {
		return structuredRecord{}, err
	}
	if first != '{' {
		return structuredRecord{}, fmt.Errorf("structured event must be a JSON object")
	}
	p.record = &structuredRecord{Fields: make(map[string]any)}
	if err := p.readObject(p.record.Fields, nil, 1); err != nil {
		return structuredRecord{}, err
	}
	// The payload can precede payload_type in the JSON object.
	if p.record.Fields["payload_type"] != "run.usage" {
		payload, _ := mapValueV013(p.record.Fields, jsonPayloadKey)
		delete(payload, "calls")
	}
	result := *p.record
	p.record = nil
	return result, nil
}

func (p *selectiveJSONReader) readObject(result map[string]any, path []string, depth int) error {
	if depth > structuredJSONMaxDepth {
		return fmt.Errorf("structured event exceeded maximum JSON nesting depth %d", structuredJSONMaxDepth)
	}
	next, err := p.readNonSpace()
	if err != nil {
		return unexpectedJSONEnd(err)
	}
	if next == '}' {
		return nil
	}
	if p.record != nil && isClaudeModelUsagePath(path, depth) {
		p.record.Claude.UsageReported = true
	}
	if err := p.reader.UnreadByte(); err != nil {
		return err
	}
	seen := make(map[string]struct{})
	for {
		quote, err := p.readNonSpace()
		if err != nil {
			return unexpectedJSONEnd(err)
		}
		if quote != '"' {
			return fmt.Errorf("structured event object key must be a string")
		}
		key, complete, err := p.readString(structuredJSONKeyBytes)
		if err != nil {
			return err
		}
		colon, err := p.readNonSpace()
		if err != nil {
			return unexpectedJSONEnd(err)
		}
		if colon != ':' {
			return fmt.Errorf("structured event object key must be followed by ':'")
		}
		if _, duplicate := seen[key]; duplicate && p.retainsClaudeScalar(appendPath(path, key)) {
			p.invalidateClaude(lineageReasonStructureInvalid)
		}
		seen[key] = struct{}{}
		var childPath []string
		if complete {
			childPath = appendPath(path, key)
		} else {
			if p.record != nil && isClaudeUsageSubtree(path) {
				p.record.Claude.UsageReported = true
			}
			childPath = []string{"\x00"}
		}
		if err := p.readValue(result, childPath, depth+1); err != nil {
			return err
		}
		separator, err := p.readNonSpace()
		if err != nil {
			return unexpectedJSONEnd(err)
		}
		switch separator {
		case '}':
			return nil
		case ',':
			continue
		default:
			return fmt.Errorf("structured event object values must be separated by ','")
		}
	}
}

const museUsageModelsLimit = 64

func (p *selectiveJSONReader) readArray(result map[string]any, path []string, depth int) error {
	if depth > structuredJSONMaxDepth {
		return fmt.Errorf("structured event exceeded maximum JSON nesting depth %d", structuredJSONMaxDepth)
	}
	next, err := p.readNonSpace()
	if err != nil {
		return unexpectedJSONEnd(err)
	}
	if next == ']' {
		return nil
	}
	if p.record != nil && isClaudeUsageSubtree(path) {
		p.record.Claude.UsageReported = true
	}
	if err := p.reader.UnreadByte(); err != nil {
		return err
	}
	content := len(path) == 2 && path[0] == jsonMessageKey && path[1] == jsonContentKey
	mcpServers := len(path) == 1 && path[0] == "mcp_servers"
	denials := isClaudePermissionDenialsPath(path, depth)
	museModels := len(path) == 2 && path[0] == jsonPayloadKey && path[1] == museModelsKey
	var models []map[string]any
	// Generic arrays retain only the last scalar to keep parsing bounded.
	// Grok denial detection relies on single-element tool-update content arrays,
	// as captured in the provider-derived denial fixture.
	for {
		if content {
			block := claudeToolUseBlock{}
			p.block = &block
			if err := p.readValue(result, path, depth+1); err != nil {
				p.block = nil
				return err
			}
			p.block = nil
			if len(p.record.Claude.Content) < claudeLineageContentLimit {
				p.record.Claude.Content = append(p.record.Claude.Content, block)
			} else {
				p.invalidateClaude(lineageReasonLimitExceeded)
			}
		} else if mcpServers {
			entry := claudeMCPServerStatus{}
			p.mcpServer = &entry
			if err := p.readValue(result, path, depth+1); err != nil {
				p.mcpServer = nil
				return err
			}
			p.mcpServer = nil
			if entry.Name != "" {
				_, isExpected := p.expectedMCPServers[entry.Name]
				if len(p.record.Claude.MCPServers) < claudeMCPServersLimit || isExpected {
					p.record.Claude.MCPServers = append(p.record.Claude.MCPServers, entry)
				}
			}
		} else if denials {
			denial := claudePermissionDenial{}
			p.denial = &denial
			err := p.readValue(result, path, depth+1)
			p.denial = nil
			if err != nil {
				return err
			}
			p.record.Claude.PermissionDenials = append(p.record.Claude.PermissionDenials, denial)
		} else if museModels {
			item := make(map[string]any)
			if err := p.readValue(item, path, depth+1); err != nil {
				return err
			}
			if len(models) <= museUsageModelsLimit {
				models = append(models, item)
			}
		} else if err := p.readValue(result, path, depth+1); err != nil {
			return err
		}
		separator, err := p.readNonSpace()
		if err != nil {
			return unexpectedJSONEnd(err)
		}
		switch separator {
		case ']':
			// Usage with more models than the limit is dropped, not truncated.
			if museModels && len(models) <= museUsageModelsLimit {
				setStructuredPath(result, path, models)
			}
			return nil
		case ',':
			continue
		default:
			return fmt.Errorf("structured event array values must be separated by ','")
		}
	}
}

func (p *selectiveJSONReader) readValue(result map[string]any, path []string, depth int) error {
	first, err := p.readNonSpace()
	if err != nil {
		return unexpectedJSONEnd(err)
	}
	switch first {
	case '{':
		p.setClaudeScalar(path, "", false)
		p.recordClaudeValue(path, depth, '{', "", false)
		return p.readObject(result, path, depth)
	case '[':
		p.setClaudeScalar(path, "", false)
		p.recordClaudeValue(path, depth, '[', "", false)
		return p.readArray(result, path, depth)
	case '"':
		// Array elements share their parent's path, so a session ID inside an
		// array must not pass for the record's own.
		keep := retainedStructuredPath(path) && (depth == 2 || !isSessionIDPath(path))
		keepClaude := p.retainsClaudeScalar(path)
		keepMCPServer := p.retainsClaudeMCPServerScalar(path, depth)
		limit := 0
		truncatable := false
		if keep {
			limit, truncatable = p.retainedStructuredStringLimit(path)
		} else if keepClaude || keepMCPServer || isClaudeHookEventPath(path, depth) || p.claudeDenialScalar(path, depth) != nil {
			limit = structuredJSONKeyBytes
		}
		value, complete, err := p.readString(limit)
		if err != nil {
			return err
		}
		if keep {
			if !complete {
				if !truncatable {
					return fmt.Errorf("structured event metadata exceeded %d bytes", limit)
				}
				value += retainedStructuredTruncationNotice(path)
			}
			setStructuredPath(result, path, value)
		}
		p.setClaudeScalar(path, value, complete)
		p.setClaudeMCPServerScalar(path, depth, value, complete)
		p.recordClaudeValue(path, depth, '"', value, complete)
		return nil
	case 't':
		if err := p.readLiteral("rue"); err != nil {
			return err
		}
		if retainedStructuredPath(path) {
			setStructuredPath(result, path, true)
		}
		p.setClaudeScalar(path, "", false)
		p.recordClaudeValue(path, depth, 't', "", false)
		return nil
	case 'f':
		if err := p.readLiteral(jsonFalseLiteral[1:]); err != nil {
			return err
		}
		if retainedStructuredPath(path) {
			setStructuredPath(result, path, false)
		}
		p.setClaudeScalar(path, "", false)
		p.recordClaudeValue(path, depth, 'f', "", false)
		return nil
	case 'n':
		if err := p.readLiteral("ull"); err != nil {
			return err
		}
		p.recordClaudeValue(path, depth, 'n', "", false)
		return nil
	default:
		if first == '-' || first >= '0' && first <= '9' {
			p.setClaudeScalar(path, "", false)
			return p.readNumber(first, result, path, depth)
		}
		return fmt.Errorf("structured event contains invalid JSON value")
	}
}

func retainedStructuredTruncationNotice(path []string) string {
	if len(path) == 1 && path[0] == jsonDataKey {
		return grokEventDataTruncatedNotice
	}
	if len(path) == 3 && path[0] == jsonContentKey && path[1] == jsonContentKey && path[2] == jsonTextKey {
		return grokToolUpdateTruncatedNotice
	}
	return truncatedAnswerNotice
}

func (p *selectiveJSONReader) retainsClaudeScalar(path []string) bool {
	if len(path) == 1 {
		switch path[0] {
		case "parent_tool_use_id", "task_id", toolUseIDKey, jsonStatusKey, "task_type":
			return true
		}
	}
	return p.block != nil && len(path) == 3 && path[0] == jsonMessageKey && path[1] == jsonContentKey &&
		(path[2] == jsonTypeKey || path[2] == "id" || path[2] == jsonNameKey)
}

func (p *selectiveJSONReader) retainsClaudeMCPServerScalar(path []string, depth int) bool {
	return p.mcpServer != nil && depth == 4 && len(path) == 2 && path[0] == "mcp_servers" &&
		(path[1] == jsonNameKey || path[1] == jsonStatusKey)
}

func (p *selectiveJSONReader) setClaudeMCPServerScalar(path []string, depth int, value string, valid bool) {
	if !valid || !p.retainsClaudeMCPServerScalar(path, depth) {
		return
	}
	if path[1] == jsonNameKey {
		p.mcpServer.Name = value
	} else {
		p.mcpServer.Status = value
	}
}

func (p *selectiveJSONReader) setClaudeScalar(path []string, value string, valid bool) {
	if p.record == nil || !p.retainsClaudeScalar(path) {
		return
	}
	slot := p.claudeScalar(path)
	if slot.Present {
		p.invalidateClaude(lineageReasonStructureInvalid)
	}
	slot.Present = true
	slot.Valid = valid
	slot.Value = value
	if !valid {
		p.invalidateClaude(lineageReasonStructureInvalid)
	}
}

func (p *selectiveJSONReader) claudeScalar(path []string) *structuredScalar {
	if p.block != nil && len(path) == 3 {
		switch path[2] {
		case jsonTypeKey:
			return &p.block.Type
		case "id":
			return &p.block.ID
		default:
			return &p.block.Name
		}
	}
	switch path[0] {
	case "parent_tool_use_id":
		return &p.record.Claude.ParentToolUseID
	case "task_id":
		return &p.record.Claude.TaskID
	case toolUseIDKey:
		return &p.record.Claude.ToolUseID
	case jsonStatusKey:
		return &p.record.Claude.Status
	default:
		return &p.record.Claude.TaskType
	}
}

func (p *selectiveJSONReader) invalidateClaude(reason string) {
	if p.record != nil && p.record.Claude.InvalidReason == "" {
		p.record.Claude.InvalidReason = reason
	}
}

func isClaudeHookEventPath(path []string, depth int) bool {
	return depth == 2 && len(path) == 1 && path[0] == "hook_event"
}

func isSessionIDPath(path []string) bool {
	return len(path) == 1 && (path[0] == "session_id" || path[0] == jsonSessionIDCamelKey)
}

func isClaudePermissionDenialsPath(path []string, depth int) bool {
	return depth == 2 && len(path) == 1 && path[0] == permissionDenialsKey
}

// claudeDenialScalar returns the slot for a retained field of a
// permission_denied event or of the permission_denials entry being read, or nil
// for any other value.
func (p *selectiveJSONReader) claudeDenialScalar(path []string, depth int) *structuredScalar {
	if p.record != nil && depth == 2 && len(path) == 1 {
		switch path[0] {
		case toolNameKey:
			return &p.record.Claude.ToolName
		case "decision_reason_type":
			return &p.record.Claude.DecisionReasonType
		}
	}
	if p.denial != nil && depth == 4 && len(path) == 2 {
		switch path[1] {
		case toolNameKey:
			return &p.denial.ToolName
		case toolUseIDKey:
			return &p.denial.ToolUseID
		}
	}
	return nil
}

func isClaudeNumTurnsPath(path []string, depth int) bool {
	return depth == 2 && len(path) == 1 && path[0] == "num_turns"
}

func isClaudeTotalCostPath(path []string, depth int) bool {
	return depth == 2 && len(path) == 1 && path[0] == "total_cost_usd"
}

func isClaudeModelUsagePath(path []string, depth int) bool {
	return depth == 2 && len(path) == 1 && (path[0] == claudeSessionUsageKey || path[0] == claudeResultUsageKey)
}

func isClaudeUsageObjectPath(path []string, depth int) bool {
	return (depth == 2 && len(path) == 1 && path[0] == jsonUsageKey) ||
		(depth == 3 && len(path) == 2 && path[0] == jsonMessageKey && path[1] == jsonUsageKey)
}

func isClaudeUsageSubtree(path []string) bool {
	return (len(path) >= 1 && path[0] == jsonUsageKey) ||
		(len(path) >= 2 && path[0] == jsonMessageKey && path[1] == jsonUsageKey)
}

func recordNonFatalScalar(slot *structuredScalar, value string, valid bool) {
	if slot.Present {
		slot.Valid = false
		slot.Value = ""
		return
	}
	slot.Present = true
	slot.Valid = valid
	if valid {
		slot.Value = value
	}
}

// recordClaudeValue captures Claude-only pre-execution rejection and permission
// denial signals without affecting JSON validation or lineage for any provider.
func (p *selectiveJSONReader) recordClaudeValue(path []string, depth int, kind byte, value string, valid bool) {
	if p.record == nil {
		return
	}
	if slot := p.claudeDenialScalar(path, depth); slot != nil {
		recordNonFatalScalar(slot, value, kind == '"' && valid)
		return
	}
	switch {
	case isClaudePermissionDenialsPath(path, depth):
		// Any other value is an unreadable denial list, not an empty one.
		if kind != '[' && kind != 'n' {
			p.record.Claude.PermissionDenials = append(p.record.Claude.PermissionDenials, claudePermissionDenial{})
		}
	case isClaudeHookEventPath(path, depth):
		recordNonFatalScalar(&p.record.Claude.HookEvent, value, kind == '"' && valid)
	case isClaudeNumTurnsPath(path, depth):
		recordNonFatalScalar(&p.record.Claude.NumTurns, value, kind == '0' && valid)
	case isClaudeTotalCostPath(path, depth):
		if kind != 'n' && kind != '0' {
			p.record.Claude.UsageReported = true
		}
	case isClaudeModelUsagePath(path, depth), isClaudeUsageObjectPath(path, depth):
		if kind != 'n' && kind != '{' {
			p.record.Claude.UsageReported = true
		}
	}
}

// retainedStructuredStringLimit returns the byte ceiling and whether the field
// may be returned with the explicit final-answer truncation notice.
func (p *selectiveJSONReader) retainedStructuredStringLimit(path []string) (int, bool) {
	if len(path) == 3 && path[0] == jsonContentKey && path[1] == jsonContentKey && path[2] == jsonTextKey {
		return grokToolUpdateTextBytes, true
	}
	if len(path) == 1 && path[0] == jsonDataKey {
		return grokEventDataBytes, true
	}
	key := path[len(path)-1]
	switch key {
	case jsonResultKey, jsonMessageKey, jsonTextKey, jsonReasonKey, jsonErrorKey, jsonResponseKey:
		return p.retainedStringBytes, true
	default:
		return structuredJSONKeyBytes, false
	}
}

func (p *selectiveJSONReader) readString(limit int) (string, bool, error) {
	var encoded bytes.Buffer
	complete := limit != 0
	if complete {
		encoded.WriteByte('"')
	}
	safeLength := encoded.Len()
	// A retained prefix may end with the high half of a surrogate pair whose
	// low half did not fit; these offsets let truncation drop that half.
	highSurrogateStart, highSurrogateEnd := -1, -1
	escaped := false
	for {
		value, err := p.reader.ReadByte()
		if err != nil {
			return "", false, unexpectedJSONEnd(err)
		}
		if !escaped && value < 0x20 {
			return "", false, fmt.Errorf("structured event string contains an unescaped control character")
		}
		if !escaped && value == '"' {
			if limit == 0 {
				return "", false, nil
			}
			if !complete {
				if safeLength == highSurrogateEnd {
					safeLength = highSurrogateStart
				}
				safeLength = 1 + validUTF8PrefixLength(encoded.Bytes()[1:safeLength])
				encoded.Truncate(safeLength)
			}
			encoded.WriteByte('"')
			// JSON string semantics, unlike Go literal unquoting, accept
			// escaped surrogate pairs for supplementary characters.
			var decoded string
			if decodeErr := json.Unmarshal(encoded.Bytes(), &decoded); decodeErr != nil {
				return "", false, fmt.Errorf("decode structured event string: %w", decodeErr)
			}
			return decoded, complete, nil
		}
		if complete {
			if encoded.Len()-1 < limit {
				encoded.WriteByte(value)
			} else {
				complete = false
			}
		}
		if escaped {
			switch {
			case value == 'u':
				var digits [4]byte
				for i := range digits {
					hex, readErr := p.reader.ReadByte()
					if readErr != nil {
						return "", false, unexpectedJSONEnd(readErr)
					}
					if !isHex(hex) {
						return "", false, fmt.Errorf("structured event string contains an invalid unicode escape")
					}
					digits[i] = hex
					if complete {
						if encoded.Len()-1 < limit {
							encoded.WriteByte(hex)
						} else {
							complete = false
						}
					}
				}
				code, _ := strconv.ParseUint(string(digits[:]), 16, 16)
				if complete && code >= 0xD800 && code <= 0xDBFF {
					highSurrogateStart, highSurrogateEnd = safeLength, encoded.Len()
				}
			case value == '/' && complete:
				encoded.Truncate(encoded.Len() - 2)
				encoded.WriteByte('/')
			case !bytes.ContainsRune([]byte(`"\\/bfnrt`), rune(value)):
				return "", false, fmt.Errorf("structured event string contains an invalid escape")
			}
			if complete {
				safeLength = encoded.Len()
			}
			escaped = false
			continue
		}
		if value == '\\' {
			escaped = true
			continue
		}
		if complete {
			safeLength = encoded.Len()
		}
	}
}

// validUTF8PrefixLength removes at most one incomplete trailing UTF-8 rune
// while preserving earlier bytes, which remain subject to normal JSON parsing.
func validUTF8PrefixLength(data []byte) int {
	if utf8.Valid(data) {
		return len(data)
	}
	for removed := 1; removed < utf8.UTFMax && removed <= len(data); removed++ {
		if utf8.Valid(data[:len(data)-removed]) {
			return len(data) - removed
		}
	}
	return len(data)
}

func (p *selectiveJSONReader) readLiteral(remainder string) error {
	for i := 0; i < len(remainder); i++ {
		value, err := p.reader.ReadByte()
		if err != nil {
			return unexpectedJSONEnd(err)
		}
		if value != remainder[i] {
			return fmt.Errorf("structured event contains invalid JSON literal")
		}
	}
	return nil
}

func (p *selectiveJSONReader) readNumber(first byte, result map[string]any, path []string, depth int) error {
	var encoded [64]byte
	encoded[0] = first
	length := 1
	for {
		value, err := p.reader.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if value == ',' || value == '}' || value == ']' || isJSONSpace(value) {
			if err := p.reader.UnreadByte(); err != nil {
				return err
			}
			break
		}
		if length == len(encoded) {
			return fmt.Errorf("structured event contains an invalid JSON number")
		}
		encoded[length] = value
		length++
	}
	var number json.Number
	if err := json.Unmarshal(encoded[:length], &number); err != nil {
		return fmt.Errorf("structured event contains an invalid JSON number: %w", err)
	}
	p.recordClaudeValue(path, depth, '0', string(number), true)
	if p.record != nil && (isClaudeTotalCostPath(path, depth) || isClaudeUsageSubtree(path)) {
		if value, err := number.Float64(); err != nil || value != 0 {
			p.record.Claude.UsageReported = true
		}
	}
	if retainedStructuredPath(path) || retainedUsageNumberPath(path, depth) {
		setStructuredPath(result, path, number)
	}
	return nil
}

func (p *selectiveJSONReader) readNonSpace() (byte, error) {
	for {
		value, err := p.reader.ReadByte()
		if err != nil {
			return 0, err
		}
		if !isJSONSpace(value) {
			return value, nil
		}
	}
}

// retainedStructuredPath is the allowlist for fields consumed by the Claude
// and Codex reducers in provider.go and event_helpers.go. Reducer contract
// samples in TestStructuredEventsRejectChangedProviderContracts exercise this
// parser boundary so a missing retained path fails with a behavior-level test.
func retainedStructuredPath(path []string) bool {
	if len(path) == 1 {
		switch path[0] {
		case "sequence", modelParameter, jsonTypeKey, jsonEventKey, "schema_version", "payload_type", "uuid", "thread_id", "threadId", "id", jsonMessageKey, jsonTextKey, jsonReasonKey, jsonErrorKey, jsonResultKey, "session_id", jsonSessionIDCamelKey, "conversation_id", "conversationId", "is_error", "isApiErrorMessage", "subtype", jsonStatusKey, jsonDataKey, "stopReason", "stop_reason":
			return true
		}
	}
	if len(path) == 2 {
		return (path[0] == jsonMessageKey && path[1] == modelParameter) ||
			(path[0] == "patch" && path[1] == jsonStatusKey) ||
			(path[0] == "stream" && (path[1] == jsonKindKey || path[1] == "id")) ||
			(path[0] == jsonPayloadKey && (path[1] == jsonKindKey || path[1] == "command_id" || path[1] == "client_id" || path[1] == "command_kind" || path[1] == "terminal" || path[1] == jsonTextKey || path[1] == jsonReasonKey)) ||
			(path[0] == jsonUsageKey && (path[1] == usageInputTokenKey || path[1] == usageOutputTokenKey || path[1] == "cache_read_input_tokens" || path[1] == "cache_creation_input_tokens" || path[1] == "reasoning_tokens")) ||
			(path[0] == jsonResultKey && (path[1] == "conversation_id" || path[1] == jsonStatusKey || path[1] == jsonResponseKey || path[1] == jsonErrorKey)) ||
			(path[0] == jsonEventKey && path[1] == jsonTypeKey) ||
			(path[0] == jsonErrorKey && (path[1] == jsonMessageKey || path[1] == jsonReasonKey)) ||
			(path[0] == "item" && (path[1] == jsonTypeKey || path[1] == jsonMessageKey || path[1] == jsonTextKey)) ||
			(path[0] == "delta" && (path[1] == jsonTypeKey || path[1] == jsonTextKey))
	}
	if len(path) == 3 && path[0] == jsonPayloadKey && path[1] == museModelsKey && path[2] == modelParameter {
		return true
	}
	if len(path) == 3 && path[0] == jsonContentKey && path[1] == jsonContentKey && path[2] == jsonTextKey {
		return true
	}
	return (len(path) == 3 && path[0] == jsonPayloadKey && path[1] == "run_stream" && (path[2] == jsonKindKey || path[2] == "id")) ||
		(len(path) == 3 && path[0] == jsonEventKey && path[1] == "delta" && (path[2] == jsonTypeKey || path[2] == jsonTextKey)) ||
		(len(path) == 3 && path[0] == jsonResultKey && path[1] == jsonUsageKey &&
			(path[2] == usageInputTokenKey || path[2] == usageOutputTokenKey || path[2] == "thinking_tokens" || path[2] == "cache_read_tokens" || path[2] == "total_tokens"))
}

// retainedUsageNumberPath covers Claude per-model and Muse run and model usage
// counters. They are retained only as numbers, so a value of another type is
// neither stored nor able to fail the event.
func retainedUsageNumberPath(path []string, depth int) bool {
	if len(path) == 2 {
		// Array elements share their parent's path. Only accept a scalar count.
		return depth == 3 && path[0] == jsonPayloadKey && path[1] == "calls"
	}
	if len(path) != 3 {
		return false
	}
	switch {
	case path[0] == claudeResultUsageKey || path[0] == claudeSessionUsageKey:
		switch path[2] {
		case "inputTokens", "outputTokens", "cacheReadInputTokens", "cacheCreationInputTokens", "thinkingTokens", "costUSD":
			return true
		}
	case path[0] == jsonPayloadKey && path[1] == museModelsKey:
		switch path[2] {
		case usageInputTokenKey, "cached_tokens", usageOutputTokenKey, "reasoning_tokens":
			return true
		}
	}
	return false
}

func setStructuredPath(result map[string]any, path []string, value any) {
	current := result
	for _, key := range path[:len(path)-1] {
		nested, ok := current[key].(map[string]any)
		if !ok {
			nested = make(map[string]any)
			current[key] = nested
		}
		current = nested
	}
	current[path[len(path)-1]] = value
}

func appendPath(path []string, key string) []string {
	result := make([]string, len(path)+1)
	copy(result, path)
	result[len(path)] = key
	return result
}

func unexpectedJSONEnd(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func isJSONSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\n' || value == '\r'
}

func isHex(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'a' && value <= 'f' || value >= 'A' && value <= 'F'
}
