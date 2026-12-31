package stdiorpc

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestClientExchange(t *testing.T) {
	reply := func(c *Client, m Message) error {
		if len(m.ID) == 0 {
			return nil
		}
		return c.Reply(m.ID, map[string]any{})
	}
	refuse := func(_ *Client, m Message) error { return errors.New("refused " + m.Method) }
	const handshake = `{"id":1,"method":"initialize","params":{}}` + "\n" + `{"method":"initialized"}` + "\n" + `{"id":2,"method":"read","params":{}}` + "\n"
	for _, test := range []struct {
		name, version, replies string
		handle                 func(*Client, Message) error
		sent, result, err      string
	}{
		{name: "versionless handshake", replies: `{"id":2,"result":"ok"}`, sent: handshake, result: `"ok"`},
		{name: "interleaved frames without a handler", replies: `{"method":"note"}{"id":9,"result":0}{"id":"2","result":0}{"id":2,"method":"ask"}{"id":2,"result":"ok"}`, sent: handshake, result: `"ok"`},
		{name: "server request answered", version: Version2, handle: reply, replies: `{"method":"note"}{"id":"s1","method":"ask"}{"id":2,"result":"ok"}`, result: `"ok"`,
			sent: `{"id":1,"jsonrpc":"2.0","method":"initialize","params":{}}` + "\n" + `{"jsonrpc":"2.0","method":"initialized"}` + "\n" +
				`{"id":2,"jsonrpc":"2.0","method":"read","params":{}}` + "\n" + `{"id":"s1","jsonrpc":"2.0","result":{}}` + "\n"},
		{name: "server request refused", handle: refuse, replies: `{"id":2,"method":"ask"}`, sent: handshake, err: "refused ask"},
		{name: "omitted result", replies: `{"id":2}`, sent: handshake},
		{name: "EOF", sent: handshake, err: "EOF"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sent bytes.Buffer
			client := New(strings.NewReader(`{"id":1,"result":{}}`+test.replies), &sent, Options{Version: test.version, Handle: test.handle})
			if _, err := client.Call("initialize", map[string]any{}); err != nil {
				t.Fatal(err)
			}
			if err := client.Notify("initialized", nil); err != nil {
				t.Fatal(err)
			}
			result, err := client.Call("read", map[string]any{})
			if string(result) != test.result || (err == nil) != (test.err == "") || (err != nil && err.Error() != test.err) {
				t.Errorf("result = %s, %v; want %s, %q", result, err, test.result, test.err)
			}
			if sent.String() != test.sent {
				t.Errorf("sent:\n%swant:\n%s", &sent, test.sent)
			}
		})
	}
}

func TestClientClassifiesFailures(t *testing.T) {
	const object = `{"code":-32023,"message":"no","data":{"kind":"k"},"extra":true}`
	_, err := New(strings.NewReader(`{"id":1,"error":`+object+`}`), io.Discard, Options{}).Call("m", nil)
	var rejection *Error
	if !errors.As(err, &rejection) || rejection.Code != -32023 || rejection.Message != "no" || string(rejection.Data) != `{"kind":"k"}` || string(rejection.Raw) != object {
		t.Errorf("rejection = %#v", err)
	}
	reader, writer := io.Pipe()
	_ = reader.Close()
	var send *SendError
	if _, err := New(strings.NewReader(""), writer, Options{}).Call("m", nil); !errors.As(err, &send) || !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("send failure = %#v", err)
	}
}
