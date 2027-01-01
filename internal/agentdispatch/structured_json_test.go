package agentdispatch

import (
	"io"
	"strings"
	"testing"
)

// readTestStructuredLines drives the production structured-event reader over a
// raw JSONL stream and returns every event it emitted.
func readTestStructuredLines(t *testing.T, stream string) []providerEvent {
	t.Helper()
	var events []providerEvent
	if err := readStructuredEventsWithLineage(strings.NewReader(stream), io.Discard, AgentClaude, "s", false, func(event providerEvent) error {
		events = append(events, event)
		return nil
	}, nil); err != nil {
		t.Fatalf("reading structured events failed: %v", err)
	}
	return events
}

// TestMalformedStructuredEventsAreRejectedAndSkipped covers the contract that
// makes a dispatch survive a misbehaving provider: a record the parser cannot
// prove well-formed is never reduced into an event, its rejection is reported
// with a diagnostic reason, and the next record on the stream is still
// delivered. A provider that emits one bad line must not cost the run its
// remaining output.
func TestMalformedStructuredEventsAreRejectedAndSkipped(t *testing.T) {
	deepObject := strings.Repeat(`{"a":`, structuredJSONMaxDepth+2) + "1" + strings.Repeat("}", structuredJSONMaxDepth+2)
	deepArray := `{"a":` + strings.Repeat("[", structuredJSONMaxDepth+2) + strings.Repeat("]", structuredJSONMaxDepth+2) + "}"
	oversizedMetadata := `{"session_id":"` + strings.Repeat("t", structuredJSONKeyBytes+1) + `"}`

	tests := []struct {
		name       string
		record     string
		wantReason string
	}{
		{"top-level array", `["type"]`, "must be a JSON object"},
		{"unquoted key", `{type:"turn.failed"}`, "object key must be a string"},
		{"missing colon", `{"type" "turn.failed"}`, `must be followed by ':'`},
		{"missing object separator", `{"type":"a" "id":"b"}`, "object values must be separated"},
		{"missing array separator", `{"a":["x" "y"]}`, "array values must be separated"},
		{"invalid value token", `{"type":@}`, "invalid JSON value"},
		{"invalid literal", `{"type":tru}`, "invalid JSON literal"},
		{"unescaped control character", "{\"type\":\"a\tb\"}", "unescaped control character"},
		{"invalid string escape", `{"type":"a\qb"}`, "invalid escape"},
		{"invalid unicode escape", `{"type":"a\u00zz"}`, "invalid unicode escape"},
		{"malformed number", `{"type":1.2.3}`, "invalid JSON number"},
		{"oversized number", `{"type":-` + strings.Repeat("9", 80) + `}`, "invalid JSON number"},
		{"object nested past depth limit", deepObject, "maximum JSON nesting depth"},
		{"array nested past depth limit", deepArray, "maximum JSON nesting depth"},
		{"unterminated string", `{"type":"turn.failed`, "unexpected EOF"},
		{"truncated object", `{"type":"turn.failed"`, "unexpected EOF"},
		{"oversized retained metadata", oversizedMetadata, "metadata exceeded"},
		{"multiple values on one line", `{"type":"result"}{"type":"result"}`, "multiple values"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := readTestStructuredLines(t, test.record+"\n"+`{"type":"result","session_id":"s","is_error":false,"result":"recovered"}`+"\n")
			if len(events) != 4 {
				t.Fatalf("events = %#v, want one rejection followed by the recovered session, answer, and completion", events)
			}
			if events[0].Kind != eventProgress || events[0].Activity != invalidStructuredEvent {
				t.Fatalf("rejection event = %#v", events[0])
			}
			if !strings.Contains(events[0].Reason, test.wantReason) {
				t.Fatalf("rejection reason = %q, want it to explain %q", events[0].Reason, test.wantReason)
			}
			if events[2].Answer != "recovered" {
				t.Fatalf("recovered event = %#v, want the following record to still be delivered", events[2])
			}
		})
	}
}

// TestStructuredEventsAcceptFullJSONValueGrammar covers provider records whose
// well-formed JSON uses the parts of the grammar the reducers never read.
// The selective parser validates the entire record, so a number, literal, or
// escape it mishandles would reject an event the provider considers valid.
func TestStructuredEventsAcceptFullJSONValueGrammar(t *testing.T) {
	tests := []struct {
		name   string
		record string
		want   string
	}{
		{"numeric fields", `{"type":"result","session_id":"s","is_error":false,"cost":-1.5e-3,"tokens":42,"result":"numbers parsed"}`, "numbers parsed"},
		{"literal fields", `{"type":"result","session_id":"s","is_error":false,"done":true,"cached":false,"parent":null,"result":"literals parsed"}`, "literals parsed"},
		{"literal multi-byte UTF-8", `{"type":"result","session_id":"s","is_error":false,"result":"café ✓"}`, "café ✓"},
		{"unicode escapes", `{"type":"result","session_id":"s","is_error":false,"result":"caf\u00e9 \u2713"}`, "café ✓"},
		{"uppercase unicode escape digits", `{"type":"result","session_id":"s","is_error":false,"result":"caf\u00E9"}`, "café"},
		{"literal supplementary character", `{"type":"result","session_id":"s","is_error":false,"result":"castle: 🏰"}`, "castle: 🏰"},
		{"escaped surrogate pair", `{"type":"result","session_id":"s","is_error":false,"result":"castle: \ud83c\udff0"}`, "castle: 🏰"},
		{"uppercase escaped surrogate pair", `{"type":"result","session_id":"s","is_error":false,"result":"castle: \uD83C\uDFF0"}`, "castle: 🏰"},
		{"unpaired surrogate escape", `{"type":"result","session_id":"s","is_error":false,"result":"half \ud83c"}`, "half \ufffd"},
		{"escaped solidus", `{"type":"result","session_id":"s","is_error":false,"result":"a\/b"}`, "a/b"},
		{"control escapes", `{"type":"result","session_id":"s","is_error":false,"result":"line\nbreak\ttab\\slash\"quote\""}`, "line\nbreak\ttab\\slash\"quote\""},
		{"insignificant whitespace", "{ \"type\" : \"result\" ,\t\"session_id\":\"s\",\"is_error\":false,\"result\" :\r \"whitespace parsed\" }", "whitespace parsed"},
		{"oversized hook fields", `{"type":"result","session_id":"s","is_error":false,"hook_event":"` + strings.Repeat("h", structuredJSONKeyBytes+1) + `","hook_event_name":"` + strings.Repeat("n", structuredJSONKeyBytes+1) + `","num_turns":"` + strings.Repeat("1", structuredJSONKeyBytes+1) + `","result":"ignored cleanly"}`, "ignored cleanly"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := readTestStructuredLines(t, test.record+"\n")
			if len(events) != 3 {
				t.Fatalf("events = %#v, want a session, an answer, and completion", events)
			}
			if events[1].Kind != eventAnswer || events[1].Answer != test.want {
				t.Fatalf("event = %#v, want answer %q", events[1], test.want)
			}
		})
	}
}

func parseStructuredEvent(t *testing.T, input string) (structuredRecord, error) {
	t.Helper()
	parser := newSelectiveJSONReader()
	parser.reset(strings.NewReader(input))
	return parser.next()
}

func TestStructuredEventParserRetainsOnlyAllowlistedFields(t *testing.T) {
	unselected := strings.Repeat("x", 4*structuredJSONBufferBytes)
	record, err := parseStructuredEvent(t, `{`+
		`"transcript":"`+unselected+`",`+
		`"type":"agent_message",`+
		`"payload":{"calls":2,"kind":"other"},`+
		`"usage":{"input_tokens":1024,"cache":null},`+
		`"tools":["read","write"],`+
		`"is_error":false,`+
		`"result":"done"`+
		`}`)
	if err != nil {
		t.Fatal(err)
	}
	// The parser validates everything but keeps only the fields the reducers
	// read, so a provider transcript far larger than the read buffer cannot
	// decide how much memory a dispatch holds.
	if _, retained := record.Fields["transcript"]; retained {
		t.Fatalf("unselected provider content was retained: %#v", record.Fields)
	}
	if payload, _ := mapValue(record.Fields, jsonPayloadKey); payload["calls"] != nil {
		t.Fatalf("retained calls outside run.usage: %#v", payload)
	}
	usage, retained := record.Fields["usage"].(map[string]any)
	if !retained || len(usage) != 1 || usage["input_tokens"] == nil {
		t.Fatalf("allowlisted usage metadata was not retained exactly: %#v", record.Fields)
	}
	if _, retained := usage["cache"]; retained {
		t.Fatalf("unselected usage metadata was retained: %#v", usage)
	}
	if record.Fields["type"] != "agent_message" || record.Fields["result"] != "done" ||
		record.Fields["is_error"] != false {
		t.Fatalf("retained fields = %#v", record.Fields)
	}
}

func TestStructuredEventMetadataFailsRatherThanTruncatingSilently(t *testing.T) {
	oversized := strings.Repeat("s", structuredJSONKeyBytes+1)

	// A session identifier is used to resume the conversation. A truncated one
	// would look valid and then silently address the wrong session, so the
	// event has to fail instead.
	_, err := parseStructuredEvent(t, `{"session_id":"`+oversized+`"}`)
	if err == nil || !strings.Contains(err.Error(), "metadata exceeded") {
		t.Fatalf("oversized metadata error = %v", err)
	}

	// The final answer is the one field that is allowed to be shortened,
	// because losing the whole event would lose the agent's work entirely.
	parser := newSelectiveJSONReader()
	parser.retainedStringBytes = 4
	parser.reset(strings.NewReader(`{"result":"abcdefghij"}`))
	record, err := parser.next()
	if err != nil {
		t.Fatal(err)
	}
	answer, ok := record.Fields[jsonResultKey].(string)
	if !ok || answer != "abcd"+truncatedAnswerNotice {
		t.Fatalf("truncated answer = %#v", record.Fields[jsonResultKey])
	}
}

// TestTruncatedAnswerNeverSplitsSupplementaryCharacter cuts an answer at every
// retained byte limit. Whether the provider sends literal UTF-8 or an escaped
// surrogate pair, the kept prefix holds every whole character that fits and
// never ends in half of one.
func TestTruncatedAnswerNeverSplitsSupplementaryCharacter(t *testing.T) {
	const want = "castle: 🏰🏰!"
	for name, units := range map[string][]string{
		"literal": {"castle: ", "🏰", "🏰", "!"},
		"escaped": {"castle: ", `\ud83c\udff0`, `\uD83C\uDFF0`, "!"},
	} {
		encoded := strings.Join(units, "")
		for limit := 1; limit <= len(encoded); limit++ {
			parser := newSelectiveJSONReader()
			parser.retainedStringBytes = limit
			parser.reset(strings.NewReader(`{"result":"` + encoded + `"}`))
			record, err := parser.next()
			if err != nil {
				t.Fatalf("%s limit %d: %v", name, limit, err)
			}
			expected := want
			if limit < len(encoded) {
				// Keep every leading byte of the ASCII run, then only the
				// characters whose whole encoding fits within the limit.
				expected = units[0][:min(limit, len(units[0]))]
				used := len(units[0])
				for _, unit := range units[1:] {
					if used += len(unit); used > limit {
						break
					}
					decoded := unit
					if strings.HasPrefix(unit, `\u`) {
						decoded = "🏰"
					}
					expected += decoded
				}
				expected += truncatedAnswerNotice
			}
			if answer := record.Fields[jsonResultKey]; answer != expected {
				t.Fatalf("%s limit %d answer = %q, want %q", name, limit, answer, expected)
			}
		}
	}
}

// TestEscapedSolidusCountsAsOneRetainedByte keeps the budget of retained
// fields in decoded bytes for "\/", which providers commonly emit in URLs.
func TestEscapedSolidusCountsAsOneRetainedByte(t *testing.T) {
	// The escaped form exceeds the metadata budget; the decoded form does not.
	repeats := structuredJSONKeyBytes/2 - 1
	value := strings.Repeat(`a\/`, repeats)
	record, err := parseStructuredEvent(t, `{"session_id":"`+value+`"}`)
	if err != nil {
		t.Fatalf("metadata within the decoded byte budget was rejected: %v", err)
	}
	if want := strings.Repeat("a/", repeats); record.Fields["session_id"] != want {
		t.Fatalf("session_id = %#v, want %q", record.Fields["session_id"], want)
	}
}

func TestACPAppendRetainedTextBoundsAndPreservesUTF8(t *testing.T) {
	const limit = 10
	var builder strings.Builder
	prefix := strings.Repeat("x", limit-2)
	if truncated := appendRetainedTextLimit(&builder, prefix, limit); truncated {
		t.Fatal("prefix unexpectedly marked truncated")
	}
	// Multi-byte UTF-8 rune ("🏰" is 4 bytes) does not fit in the remaining 2 bytes.
	if truncated := appendRetainedTextLimit(&builder, "🏰tail", limit); !truncated {
		t.Fatal("oversized chunk not marked truncated")
	}
	if builder.Len() != limit-2 {
		t.Fatalf("retained bytes = %d, want %d (must not split multi-byte rune)", builder.Len(), limit-2)
	}
}
