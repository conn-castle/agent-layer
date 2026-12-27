package mcprelay

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	jsonRPCVersion       = "2.0"
	rpcMethodNotFound    = -32601
	maxIDNumLen          = 128
	maxIDNumExp          = 100
	errInvalidResponse   = "startup request returned invalid JSON-RPC response"
	errMalformedRPCError = "startup request returned malformed JSON-RPC error"
)

type responseOutcome uint8

const (
	responseIgnore responseOutcome = iota
	responseReady
	responseFailed
)

type responseDecision struct {
	outcome responseOutcome
	errMsg  string
}

type handshakeTracker struct {
	mu          sync.Mutex
	pending     map[[32]byte]*list.Element
	order       *list.List
	passthrough atomic.Bool
	ready       bool
	failed      bool
	readiness   Readiness
}

func newHandshakeTracker(readiness Readiness) handshakeTracker {
	return handshakeTracker{
		pending:   make(map[[32]byte]*list.Element),
		order:     list.New(),
		readiness: readiness,
	}
}

func (t *handshakeTracker) isPassthrough() bool {
	return t.passthrough.Load()
}

func (t *handshakeTracker) clearPendingLocked() {
	t.pending = nil
	t.order = nil
}

// decodeJSONRPCObject decodes a single JSON-RPC 2.0 object line using exact
// case-sensitive member names. JSON-RPC array batches are not tracked during startup.
func decodeJSONRPCObject(line []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(trimmed, &fields) != nil || fields == nil {
		return nil, false
	}
	rawVersion, ok := fields["jsonrpc"]
	if !ok {
		return nil, false
	}
	var version string
	if json.Unmarshal(rawVersion, &version) != nil || version != jsonRPCVersion {
		return nil, false
	}
	return fields, true
}

// trackRequest records any startup JSON-RPC 2.0 request object carrying a
// non-empty method and valid non-null string/number id (hashed into a fixed
// 32-byte key) so the corresponding server response can be matched.
func (t *handshakeTracker) trackRequest(line []byte) {
	fields, ok := decodeJSONRPCObject(line)
	if !ok {
		return
	}
	rawMethod, hasMethod := fields["method"]
	if !hasMethod {
		return
	}
	var method string
	if json.Unmarshal(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
		return
	}
	rawID, hasID := fields["id"]
	if !hasID {
		return
	}
	key, ok := canonicalJSONRPCIDKey(rawID)
	if !ok {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.passthrough.Load() || t.ready || t.failed {
		return
	}
	if t.pending == nil {
		t.pending = make(map[[32]byte]*list.Element)
	}
	if t.order == nil {
		t.order = list.New()
	}
	if elem, exists := t.pending[key]; exists {
		t.order.MoveToBack(elem)
		return
	}
	for len(t.pending) >= MaxPendingRequests {
		front := t.order.Front()
		if front == nil {
			break
		}
		t.order.Remove(front)
		if oldestKey, ok := front.Value.([32]byte); ok {
			delete(t.pending, oldestKey)
		}
	}
	elem := t.order.PushBack(key)
	t.pending[key] = elem
}

// prepareResponse classifies a newline-terminated server stdout line BEFORE it
// is forwarded to the client. When a matching JSON-RPC 2.0 success response is
// observed, it arms raw passthrough immediately so the client cannot race
// stdin's startup frame limit upon receiving the response; Ready is only
// published after ClientOut.Write succeeds via commitResponse.
func (t *handshakeTracker) prepareResponse(line []byte) responseDecision {
	fields, ok := decodeJSONRPCObject(line)
	if !ok {
		return responseDecision{outcome: responseIgnore}
	}
	if rawMethod, hasMethod := fields["method"]; hasMethod {
		var method string
		if json.Unmarshal(rawMethod, &method) != nil || method != "" {
			return responseDecision{outcome: responseIgnore}
		}
	}
	rawID, hasID := fields["id"]
	if !hasID {
		return responseDecision{outcome: responseIgnore}
	}
	key, ok := canonicalJSONRPCIDKey(rawID)
	if !ok {
		return responseDecision{outcome: responseIgnore}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.passthrough.Load() || t.ready || t.failed {
		return responseDecision{outcome: responseIgnore}
	}
	elem, tracked := t.pending[key]
	if !tracked {
		return responseDecision{outcome: responseIgnore}
	}
	delete(t.pending, key)
	if t.order != nil {
		t.order.Remove(elem)
	}
	rawErr := fields["error"]
	rawResult, hasResultField := fields["result"]
	trimmedErr := bytes.TrimSpace(rawErr)
	hasNonNullError := hasNonNullJSONValue(trimmedErr)
	hasNonNullResult := hasResultField && hasNonNullJSONValue(bytes.TrimSpace(rawResult))
	if hasNonNullError && hasNonNullResult {
		return responseDecision{
			outcome: responseFailed,
			errMsg:  errInvalidResponse,
		}
	}
	if hasNonNullError {
		code, valid := parseJSONRPCErrorObject(trimmedErr)
		if !valid {
			return responseDecision{
				outcome: responseFailed,
				errMsg:  errMalformedRPCError,
			}
		}
		if code == rpcMethodNotFound {
			return responseDecision{outcome: responseIgnore}
		}
		return responseDecision{
			outcome: responseFailed,
			errMsg:  fmt.Sprintf("startup request returned JSON-RPC error %d", code),
		}
	}
	if !hasResultField {
		return responseDecision{
			outcome: responseFailed,
			errMsg:  errInvalidResponse,
		}
	}
	// Valid JSON-RPC 2.0 success response (including explicit `"result": null`):
	// arm raw passthrough before exposing the response to the client.
	t.passthrough.Store(true)
	t.clearPendingLocked()
	return responseDecision{outcome: responseReady}
}

// commitResponse publishes the startup status transition after the classified
// response line has been successfully written to ClientOut.
func (t *handshakeTracker) commitResponse(decision responseDecision) {
	switch decision.outcome {
	case responseReady:
		t.mu.Lock()
		if !t.failed && !t.ready {
			t.ready = true
			if t.readiness != nil {
				t.readiness.Ready()
			}
		}
		t.mu.Unlock()
	case responseFailed:
		t.mu.Lock()
		if !t.ready && !t.failed {
			t.failed = true
			t.clearPendingLocked()
			if t.readiness != nil {
				t.readiness.Failed(decision.errMsg)
			}
		}
		t.mu.Unlock()
	}
}

// markFailedUnlessPassthrough records a startup failure when raw passthrough
// has not yet been armed. It returns true when passthrough is already active.
func (t *handshakeTracker) markFailedUnlessPassthrough(reason string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.passthrough.Load() || t.ready {
		return true
	}
	if !t.failed {
		t.failed = true
		t.clearPendingLocked()
		if t.readiness != nil {
			t.readiness.Failed(reason)
		}
	}
	return false
}

// markFailedUnlessReady records a startup failure when readiness has not yet
// been published.
func (t *handshakeTracker) markFailedUnlessReady(reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ready {
		return
	}
	if !t.failed {
		t.failed = true
		t.clearPendingLocked()
		if t.readiness != nil {
			t.readiness.Failed(reason)
		}
	}
}

func hasNonNullJSONValue(trimmed []byte) bool {
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func parseJSONRPCErrorObject(raw []byte) (int, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return 0, false
	}
	rawCode, hasCode := fields["code"]
	rawMessage, hasMessage := fields["message"]
	if !hasCode || !hasMessage {
		return 0, false
	}
	var msg string
	if !hasNonNullJSONValue(bytes.TrimSpace(rawMessage)) || json.Unmarshal(rawMessage, &msg) != nil {
		return 0, false
	}
	codeTrimmed := bytes.TrimSpace(rawCode)
	if len(codeTrimmed) == 0 {
		return 0, false
	}
	code, err := strconv.Atoi(string(codeTrimmed))
	if err != nil {
		return 0, false
	}
	return code, true
}

func canonicalJSONRPCNumber(numStr string) (string, bool) {
	if len(numStr) == 0 || len(numStr) > maxIDNumLen {
		return "", false
	}
	if expIdx := strings.IndexAny(numStr, "eE"); expIdx >= 0 {
		exp, err := strconv.Atoi(numStr[expIdx+1:])
		if err != nil || exp < -maxIDNumExp || exp > maxIDNumExp {
			return "", false
		}
	}
	rat, ok := new(big.Rat).SetString(numStr)
	if !ok {
		return "", false
	}
	return rat.RatString(), true
}

func canonicalJSONRPCIDKey(raw json.RawMessage) ([32]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return [32]byte{}, false
	}
	first := trimmed[0]
	if first != '"' && first != '-' && (first < '0' || first > '9') {
		return [32]byte{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return [32]byte{}, false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return [32]byte{}, false
	}
	h := sha256.New()
	switch v := val.(type) {
	case string:
		_, _ = h.Write([]byte("s:"))
		_, _ = h.Write([]byte(v))
	case json.Number:
		canonical, ok := canonicalJSONRPCNumber(v.String())
		if !ok {
			return [32]byte{}, false
		}
		_, _ = h.Write([]byte("n:"))
		_, _ = h.Write([]byte(canonical))
	default:
		// Reject null (nil), bool, array, and object IDs per JSON-RPC 2.0.
		return [32]byte{}, false
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}
