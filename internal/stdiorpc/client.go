// Package stdiorpc is a synchronous, line-delimited JSON-RPC client over
// streams whose lifecycle the caller owns.
package stdiorpc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Version2 is the Options.Version value for peers that expect a "jsonrpc" field.
const Version2 = "2.0"

// Message is one incoming frame.
type Message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

// Error is a peer's rejection of a call.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
	// Raw is the complete error object, including any nonstandard fields.
	Raw json.RawMessage `json:"-"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message)
}

// UnmarshalJSON decodes the standard fields and retains the raw object.
func (e *Error) UnmarshalJSON(data []byte) error {
	type fields Error
	if err := json.Unmarshal(data, (*fields)(e)); err != nil {
		return err
	}
	e.Raw = bytes.Clone(data)
	return nil
}

// SendError reports that a call's request could not be written, as opposed to
// a failure while waiting for its response.
type SendError struct{ Err error }

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

// Options configures a Client.
type Options struct {
	// Version is sent as the "jsonrpc" field, which is omitted when empty.
	Version string
	// Handle receives every frame read during a Call that is not its response:
	// server requests, notifications, and responses with another ID. An error
	// ends the Call. Without it, those frames are skipped.
	Handle func(*Client, Message) error
}

// Client issues one call at a time. It is not safe for concurrent use.
type Client struct {
	encoder *json.Encoder
	decoder *json.Decoder
	options Options
	lastID  int64
}

// New returns a client that reads frames from r and writes frames to w.
func New(r io.Reader, w io.Writer, options Options) *Client {
	return &Client{encoder: json.NewEncoder(w), decoder: json.NewDecoder(r), options: options}
}

type outgoing struct {
	ID      any    `json:"id,omitempty"`
	Version string `json:"jsonrpc,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
	Result  any    `json:"result,omitempty"`
}

// Call sends a request with the next sequential ID, starting at 1, and returns
// the matching response's result, which is empty if the peer omitted it. A
// rejection is returned as *Error.
func (c *Client) Call(method string, params any) (json.RawMessage, error) {
	c.lastID++
	if err := c.encoder.Encode(outgoing{ID: c.lastID, Version: c.options.Version, Method: method, Params: params}); err != nil {
		return nil, &SendError{Err: err}
	}
	for {
		var message Message
		if err := c.decoder.Decode(&message); err != nil {
			return nil, err
		}
		if message.Method == "" && matchesID(message.ID, c.lastID) {
			if message.Error != nil {
				return nil, message.Error
			}
			return message.Result, nil
		}
		if c.options.Handle != nil {
			if err := c.options.Handle(c, message); err != nil {
				return nil, err
			}
		}
	}
}

// Notify sends a notification. Nil params are omitted.
func (c *Client) Notify(method string, params any) error {
	return c.encoder.Encode(outgoing{Version: c.options.Version, Method: method, Params: params})
}

// Reply answers a server request received by Options.Handle.
func (c *Client) Reply(id json.RawMessage, result any) error {
	return c.encoder.Encode(outgoing{ID: id, Version: c.options.Version, Result: result})
}

func matchesID(raw json.RawMessage, want int64) bool {
	var id int64
	return json.Unmarshal(raw, &id) == nil && id == want
}
