package stdiorpc

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestExchange(t *testing.T) {
	const replies = `{"method":"note"}{"id":9,"result":0}{"id":"1","result":0}{"id":1,"method":"ask"}{"id":1}
{"method":"note"}{"id":"s","method":"ask"}{"id":2,"result":"ok"}{"id":3,"method":"stop"}`
	const versioned = `{"id":1,"jsonrpc":"2.0","method":"initialize","params":{}}
{"jsonrpc":"2.0","method":"initialized"}
{"id":2,"jsonrpc":"2.0","method":"read","params":{}}
{"id":"s","jsonrpc":"2.0","result":{}}
`
	for version, want := range map[string]string{"2.0": versioned, "": strings.ReplaceAll(versioned, `"jsonrpc":"2.0",`, "")} {
		var sent strings.Builder
		c := New[Error](strings.NewReader(replies), &sent, version)
		if init, err := c.Call("initialize", struct{}{}); err != nil || init.Result != nil {
			t.Fatalf("initialize = %s, %v", init.Result, err)
		}
		if err := c.Notify("initialized", nil); err != nil {
			t.Fatal(err)
		}
		c.Handle = func(_ string, m Frame[Error]) error {
			if len(m.ID) == 0 {
				return nil
			}
			return c.Reply(m.ID, struct{}{}, nil)
		}
		if reply, err := c.Call("read", struct{}{}); err != nil || string(reply.Result) != `"ok"` || sent.String() != want {
			t.Fatalf("read = %s, %v, sent:\n%s", reply.Result, err, &sent)
		}
		c.Handle = func(_ string, m Frame[Error]) error { return errors.New("refused " + m.Method) }
		if _, err := c.Call("read", nil); err == nil || err.Error() != "refused stop" {
			t.Fatalf("handler error = %v", err)
		}
	}
}

func TestFailures(t *testing.T) {
	const object = `{"code":-32023,"message":"no","data":{"kind":"k"},"extra":true}`
	raw, err := New[json.RawMessage](strings.NewReader(`{"id":1,"error":`+object+`}`), io.Discard, "").Call("m", nil)
	if err != nil || raw.Error == nil || string(*raw.Error) != object {
		t.Fatalf("raw rejection = %v, %v", raw.Error, err)
	}
	c := New[Error](strings.NewReader(`{"id":"\u0031","error":`+object+`}`), io.Discard, "")
	c.AllowStringIDs = true
	reply, err := c.Call("m", nil)
	if e := reply.Error; err != nil || e == nil || e.Code != -32023 || e.Message != "no" || string(e.Data) != `{"kind":"k"}` {
		t.Fatalf("rejection = %#v, %v", e, err)
	}
	if _, err := c.Call("m", nil); !errors.Is(err, io.EOF) {
		t.Errorf("read = %v", err)
	}
	reader, writer := io.Pipe()
	_ = reader.Close()
	var send *SendError
	if _, err := New[Error](reader, writer, "").Call("m", nil); !errors.As(err, &send) || !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("send = %v", err)
	}
}
