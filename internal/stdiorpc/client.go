// Package stdiorpc makes sequential JSON-RPC calls over caller-owned streams.
package stdiorpc

import (
	"encoding/json"
	"io"
	"strconv"
)

// Error is a standard RPC rejection with provider-specific data.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Frame decodes the error directly into the caller's protocol type.
type Frame[E any] struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *E              `json:"error"`
}

// SendError distinguishes request writes from response read failures.
type SendError struct{ error }

func (e *SendError) Unwrap() error { return e.error }

// Client issues one request at a time. E is Error or the peer's error schema.
type Client[E any] struct {
	enc     *json.Encoder
	dec     *json.Decoder
	version string
	lastID  int

	// Handle receives requests, notifications and unrelated responses during a call.
	// By default these frames are skipped. A handler error ends the call.
	Handle func(pending string, frame Frame[E]) error
	// AllowStringIDs also accepts a peer echoing the numeric ID as a string.
	AllowStringIDs bool
}

// New omits the jsonrpc field when version is empty.
func New[E any](r io.Reader, w io.Writer, version string) *Client[E] {
	return &Client[E]{enc: json.NewEncoder(w), dec: json.NewDecoder(r), version: version}
}

type outgoing struct {
	ID      any    `json:"id,omitempty"`
	Version string `json:"jsonrpc,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
	Result  any    `json:"result,omitempty"`
	Error   *Error `json:"error,omitempty"`
}

// Call returns the matching response, including any rejection in Frame.Error.
func (c *Client[E]) Call(method string, params any) (Frame[E], error) {
	c.lastID++
	if err := c.enc.Encode(outgoing{ID: c.lastID, Version: c.version, Method: method, Params: params}); err != nil {
		return Frame[E]{}, &SendError{err}
	}
	want := strconv.Itoa(c.lastID)
	for {
		var frame Frame[E]
		if err := c.dec.Decode(&frame); err != nil {
			return Frame[E]{}, err
		}
		if frame.Method == "" && c.matchesID(frame.ID, want) {
			return frame, nil
		}
		if c.Handle != nil {
			if err := c.Handle(method, frame); err != nil {
				return Frame[E]{}, err
			}
		}
	}
}

func (c *Client[E]) matchesID(raw json.RawMessage, want string) bool {
	if string(raw) == want {
		return true
	}
	var id string
	return c.AllowStringIDs && json.Unmarshal(raw, &id) == nil && id == want
}

// Notify sends a notification, omitting nil params.
func (c *Client[E]) Notify(method string, params any) error {
	return c.enc.Encode(outgoing{Version: c.version, Method: method, Params: params})
}

// Reply sends either a result or an error for a server request.
func (c *Client[E]) Reply(id json.RawMessage, result any, rejection *Error) error {
	return c.enc.Encode(outgoing{ID: id, Version: c.version, Result: result, Error: rejection})
}
