package mcprelay_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcprelay"
)

const (
	testInitReq = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	testOKResp  = `{"jsonrpc":"2.0","id":1,"result":{}}`
	testLimit   = 128 * 1024
)

// relayRig is the Readiness observer, abort hook, and fake server of one Relay.
type relayRig struct {
	clientR, childInR, childOutR, stdoutR *io.PipeReader
	clientW, childInW, childOutW, stdoutW *io.PipeWriter

	mu        sync.Mutex
	ready     int
	failed    []string
	aborts    int
	serverGot bytes.Buffer  // everything exchange's fake server read
	readyCh   chan struct{} // signaled when Ready is entered
	stdinDone chan struct{} // closed when the relay closes ServerIn
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	r := &relayRig{readyCh: make(chan struct{}, 1), stdinDone: make(chan struct{})}
	r.clientR, r.clientW = io.Pipe()
	r.childInR, r.childInW = io.Pipe()
	r.childOutR, r.childOutW = io.Pipe()
	r.stdoutR, r.stdoutW = io.Pipe()
	t.Cleanup(func() {
		for _, c := range []io.Closer{r.clientR, r.clientW, r.childInR, r.childInW, r.childOutR, r.childOutW, r.stdoutR, r.stdoutW} {
			_ = c.Close()
		}
	})
	return r
}

func (r *relayRig) Ready() {
	select {
	case r.readyCh <- struct{}{}:
	default:
	}
	r.mu.Lock()
	r.ready++
	r.mu.Unlock()
}

func (r *relayRig) Failed(reason string) {
	r.mu.Lock()
	r.failed = append(r.failed, reason)
	r.mu.Unlock()
}

func (r *relayRig) abort() {
	r.mu.Lock()
	r.aborts++
	r.mu.Unlock()
}

func (r *relayRig) Write(p []byte) (int, error) { return r.childInW.Write(p) }

func (r *relayRig) Close() error {
	defer close(r.stdinDone)
	return r.childInW.Close()
}

// start runs a Relay in the background. Unset streams default to an empty
// ClientIn, a discarded ClientOut, and the fake server's stdout pipe.
func (r *relayRig) start(limit int, s mcprelay.Streams) (*mcprelay.Relay, <-chan struct{}) {
	if s.ClientIn == nil {
		s.ClientIn = strings.NewReader("")
	}
	if s.ClientOut == nil {
		s.ClientOut = io.Discard
	}
	if s.ServerOut == nil {
		s.ServerOut = r.childOutR
	}
	s.ServerIn = r
	relay := mcprelay.New(mcprelay.Config{MaxStartupFrameBytes: limit, Readiness: r, OnAbort: r.abort})
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay.Run(s)
		_ = r.stdoutW.Close()
	}()
	return relay, done
}

// exchange runs a Relay to completion against a fake server that drains its
// stdin to EOF (so every request is tracked before a reply is classified),
// writes reply, and exits.
func (r *relayRig) exchange(t *testing.T, limit int, s mcprelay.Streams, reply string) *mcprelay.Relay {
	t.Helper()
	go func() {
		defer func() { _ = r.childOutW.Close() }()
		_, _ = io.Copy(&r.serverGot, r.childInR)
		if reply != "" {
			_, _ = io.WriteString(r.childOutW, reply)
		}
	}()
	relay, done := r.start(limit, s)
	recv(t, done, "stdout relay exit")
	recv(t, r.stdinDone, "stdin relay exit")
	return relay
}

func (r *relayRig) expectState(t *testing.T, wantReady, wantFailed, wantAborts int) []string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ready != wantReady || len(r.failed) != wantFailed || r.aborts != wantAborts {
		t.Fatalf("got ready=%d failed=%v aborts=%d, want ready=%d len(failed)=%d aborts=%d",
			r.ready, r.failed, r.aborts, wantReady, wantFailed, wantAborts)
	}
	return r.failed
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func recv[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
		panic("unreachable")
	}
}

func readBounded(t *testing.T, closer io.Closer, desc string, fn func() ([]byte, error)) []byte {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := fn()
		ch <- result{data, err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("%s: %v", desc, got.err)
		}
		return got.data
	case <-time.After(10 * time.Second):
		_ = closer.Close()
		t.Fatalf("timed out waiting for %s", desc)
		panic("unreachable")
	}
}

func readLine(t *testing.T, r *bufio.Reader, closer io.Closer, desc string) string {
	t.Helper()
	return string(readBounded(t, closer, desc, func() ([]byte, error) { return r.ReadBytes('\n') }))
}

func TestHandshakeMatchingAndProtocolValidation(t *testing.T) {
	const (
		errInvalid = "startup request returned invalid JSON-RPC response"
		errMalform = "startup request returned malformed JSON-RPC error"
	)
	cases := []struct {
		name      string
		reqs      []string // defaults to []string{testInitReq}
		resps     []string
		wantReady int
		wantErr   string
	}{
		{"mcp_2025_11_25_initialize", nil, []string{`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25"}}`}, 1, ""},
		{"mcp_2026_07_28_server_discover", []string{`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`}, []string{`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2026-07-28"}}`}, 1, ""},
		{"32601_method_not_found_ignored", []string{`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`}, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}`}, 0, ""},
		{"32601_with_null_result_ignored", []string{`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`}, []string{`{"jsonrpc":"2.0","id":1,"result":null,"error":{"code":-32601,"message":"Method not found"}}`}, 0, ""},
		{"version_negotiation_32601_fallback", []string{`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, `{"jsonrpc":"2.0","id":2,"method":"server/discover"}`, `{"jsonrpc":"2.0","id":3,"method":"initialize"}`}, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}`, `{"jsonrpc":"2.0","id":2,"result":null,"error":{"code":-32601,"message":"Method not found"}}`, `{"jsonrpc":"2.0","id":3,"result":{"protocolVersion":"2025-11-25"}}`}, 1, ""},
		{"server_to_client_request_does_not_spoof_or_evict", nil, []string{`{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{}}`, `{"jsonrpc":"2.0","id":1,"result":{}}`}, 1, ""},
		{"canonical_escaped_string_id", []string{`{"jsonrpc":"2.0","id":"a","method":"initialize"}`}, []string{`{"jsonrpc":"2.0","id":"\u0061","result":{}}`}, 1, ""},
		{"canonical_numeric_float_id", nil, []string{`{"jsonrpc":"2.0","id":1.0,"result":{}}`}, 1, ""},
		{"canonical_numeric_scientific_id", []string{`{"jsonrpc":"2.0","id":1e0,"method":"initialize"}`}, []string{`{"jsonrpc":"2.0","id": 1 ,"result":{}}`}, 1, ""},
		{"canonical_numeric_negative_zero_id", []string{`{"jsonrpc":"2.0","id":0,"method":"ping"}`}, []string{`{"jsonrpc":"2.0","id":-0,"result":{}}`}, 1, ""},
		{"ignored_non_2_0_notifications_invalid_and_mismatched_ids", []string{`{"id":1,"method":"initialize"}`, `{"jsonrpc":"1.0","id":1,"method":"initialize"}`, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","id":null,"method":"initialize"}`, `{"jsonrpc":"2.0","id":true,"method":"initialize"}`, `{"jsonrpc":"2.0","id":{},"method":"initialize"}`, `{"jsonrpc":"2.0","id":[1],"method":"initialize"}`, `{"jsonrpc":"2.0","id":1e99999999,"method":"initialize"}`, `{"jsonrpc":"2.0","id":"1","method":"initialize"}`}, []string{`{"jsonrpc":"2.0","id":1,"result":{}}`, `{"jsonrpc":"1.0","id":"1","result":{}}`, `{"id":"1","result":{}}`}, 0, ""},
		{"internal_error_sticky_and_sanitized", []string{`{"jsonrpc":"2.0","id":1,"method":"untrusted-client-method"}`, `{"jsonrpc":"2.0","id":2,"method":"initialize"}`}, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"boom"}}`, `{"jsonrpc":"2.0","id":2,"result":{}}`}, 0, "startup request returned JSON-RPC error -32603"},
		{"server_error", nil, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"auth"}}`}, 0, "startup request returned JSON-RPC error -32000"},
		{"32601_missing_message", nil, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601}}`}, 0, errMalform},
		{"32601_null_message", nil, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":null}}`}, 0, errMalform},
		{"32601_float_code", nil, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601.0,"message":"Method not found"}}`}, 0, errMalform},
		{"empty_error_object", nil, []string{`{"jsonrpc":"2.0","id":1,"error":{}}`}, 0, errMalform},
		{"malformed_error_string", nil, []string{`{"jsonrpc":"2.0","id":1,"error":"not-an-object"}`}, 0, errMalform},
		{"both_result_and_error", nil, []string{`{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-32601,"message":"Method not found"}}`}, 0, errInvalid},
		{"wrong_case_result", nil, []string{`{"jsonrpc":"2.0","id":1,"Result":{}}`}, 0, errInvalid},
		{"neither_result_nor_error", nil, []string{`{"jsonrpc":"2.0","id":1}`}, 0, errInvalid},
		{"explicit_null_error_without_result", nil, []string{`{"jsonrpc":"2.0","id":1,"error":null}`}, 0, errInvalid},
		{"explicit_null_result_accepted", nil, []string{`{"jsonrpc":"2.0","id":1,"result":null}`}, 1, ""},
		{"explicit_null_error_with_null_result_accepted", nil, []string{`{"jsonrpc":"2.0","id":1,"error":null,"result":null}`}, 1, ""},
	}
	exchange := func(t *testing.T, reqs []string, resps ...string) *relayRig {
		t.Helper()
		rig := newRelayRig(t)
		rig.exchange(t, testLimit, mcprelay.Streams{ClientIn: strings.NewReader(strings.Join(reqs, "\n") + "\n")}, strings.Join(resps, "\n")+"\n")
		return rig
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqs := tc.reqs
			if reqs == nil {
				reqs = []string{testInitReq}
			}
			wantFailed := 0
			if tc.wantErr != "" {
				wantFailed = 1
			}
			failed := exchange(t, reqs, tc.resps...).expectState(t, tc.wantReady, wantFailed, 0)
			if tc.wantErr != "" && (failed[0] != tc.wantErr || strings.Contains(failed[0], "untrusted-client-method")) {
				t.Fatalf("failed = %v, want [%q]", failed, tc.wantErr)
			}
		})
	}

	t.Run("bounded_pending_requests_evicts_oldest", func(t *testing.T) {
		total := mcprelay.MaxPendingRequests + 32
		reqs := make([]string, total)
		for i := range total {
			reqs[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"probe/%d"}`, i, i)
		}
		exchange(t, reqs, `{"jsonrpc":"2.0","id":0,"result":{}}`).expectState(t, 0, 0, 0)
		exchange(t, reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, total-1)).expectState(t, 1, 0, 0)
	})
}

func TestRelayPassthroughArmingAndReadinessOrdering(t *testing.T) {
	t.Run("passthrough_armed_before_response_exposed_and_ready_after_write", func(t *testing.T) {
		const (
			discoverReq  = `{"jsonrpc":"2.0","id":1,"method":"server/discover"}` + "\r\n"
			discoverResp = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2026-07-28"}}` + "\n"
		)
		largeReq := `{"jsonrpc":"2.0","id":2,"params":{"blob":"` + strings.Repeat("A", testLimit*2) + `"}}` + "\n"
		largeResp := `{"jsonrpc":"2.0","id":2,"result":{"blob":"` + strings.Repeat("B", testLimit*2) + `"}}` + "\n"
		rig := newRelayRig(t)
		writing := make(chan struct{}, 1)
		clientOut := writerFunc(func(p []byte) (int, error) {
			select {
			case writing <- struct{}{}:
			default:
			}
			return rig.stdoutW.Write(p)
		})
		_, done := rig.start(testLimit, mcprelay.Streams{ClientIn: rig.clientR, ClientOut: clientOut})
		serverGot := make(chan string, 1)
		go func() {
			defer func() { _ = rig.childOutW.Close() }()
			r := bufio.NewReader(rig.childInR)
			first, _ := r.ReadString('\n')
			_, _ = io.WriteString(rig.childOutW, discoverResp)
			rest, _ := io.ReadAll(r)
			serverGot <- first + string(rest)
			_, _ = io.WriteString(rig.childOutW, largeResp)
		}()

		_, _ = io.WriteString(rig.clientW, discoverReq)
		// The response write stays blocked until the client reads it, so the
		// response is not yet exposed: a request over the startup limit must
		// already pass through, and Ready must not have fired.
		recv(t, writing, "relay writing startup response")
		go func() {
			_, _ = io.WriteString(rig.clientW, largeReq)
			_ = rig.clientW.Close()
		}()
		if got := recv(t, serverGot, "server receiving >limit stdin"); got != discoverReq+largeReq {
			t.Fatalf("server stdin len=%d, want %d", len(got), len(discoverReq+largeReq))
		}
		if len(rig.readyCh) != 0 {
			t.Fatal("Ready fired before ClientOut.Write completed")
		}

		clientReader := bufio.NewReader(rig.stdoutR)
		if got := readLine(t, clientReader, rig.stdoutR, "startup response"); got != discoverResp {
			t.Fatalf("unexpected startup response: %q", got)
		}
		recv(t, rig.readyCh, "Ready callback")
		if got := readBounded(t, rig.stdoutR, "large stdout response", func() ([]byte, error) {
			return io.ReadAll(clientReader)
		}); string(got) != largeResp {
			t.Fatalf("large stdout len=%d, want %d", len(got), len(largeResp))
		}
		recv(t, rig.stdinDone, "stdin relay exit")
		recv(t, done, "stdout relay exit")
		rig.expectState(t, 1, 0, 0)
	})

	t.Run("mid_frame_and_short_non_newline_stdin_passthrough", func(t *testing.T) {
		const trailingNoNL = "raw-no-nl"
		prefix, suffix := strings.Repeat("P", 80*1024), strings.Repeat("S", 120*1024)+"\n"
		rig := newRelayRig(t)
		_, done := rig.start(testLimit, mcprelay.Streams{ClientIn: rig.clientR, ClientOut: rig.stdoutW})
		serverGot := make(chan string, 3)
		go func() {
			r := bufio.NewReader(rig.childInR)
			for range 2 {
				line, _ := r.ReadString('\n')
				serverGot <- line
			}
			buf := make([]byte, len(trailingNoNL))
			_, _ = io.ReadFull(r, buf)
			serverGot <- string(buf)
			_, _ = io.Copy(io.Discard, r)
			_ = rig.childOutW.Close()
		}()

		_, _ = io.WriteString(rig.clientW, testInitReq+"\n")
		recv(t, serverGot, "server reading initialize")
		_, _ = io.WriteString(rig.clientW, prefix)
		_, _ = io.WriteString(rig.childOutW, testOKResp+"\n")
		readLine(t, bufio.NewReader(rig.stdoutR), rig.stdoutR, "ready response")
		recv(t, rig.readyCh, "Ready callback")

		_, _ = io.WriteString(rig.clientW, suffix)
		if recv(t, serverGot, "mid-frame payload") != prefix+suffix {
			t.Fatal("mid-frame passthrough payload mismatch")
		}
		_, _ = io.WriteString(rig.clientW, trailingNoNL)
		if got := recv(t, serverGot, "short post-readiness non-newline payload"); got != trailingNoNL {
			t.Fatalf("short raw payload = %q, want %q", got, trailingNoNL)
		}
		_ = rig.clientW.Close()
		recv(t, rig.stdinDone, "stdin relay exit")
		recv(t, done, "stdout relay exit")
		rig.expectState(t, 1, 0, 0)
	})

	t.Run("pipelined_large_stdout_frame_buffered_with_ready_response", func(t *testing.T) {
		const limit = 1024
		payload := `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}` + "\n" + `{"jsonrpc":"2.0","id":2,"result":{"data":"` + strings.Repeat("Z", limit*4) + `"}}` + "\n"
		rig := newRelayRig(t)
		var out bytes.Buffer
		rig.exchange(t, limit, mcprelay.Streams{ClientIn: strings.NewReader(testInitReq + "\n"), ClientOut: &out}, payload)
		rig.expectState(t, 1, 0, 0)
		if out.String() != payload {
			t.Fatalf("pipelined stdout len=%d, want %d", out.Len(), len(payload))
		}
	})
}

func TestRelayStartupLimitsWriteFailuresAndAbortShutdown(t *testing.T) {
	t.Run("uncommitted_ready_paths_allow_fail_unless_ready", func(t *testing.T) {
		run := func(t *testing.T, rig *relayRig, clientOut io.Writer, resp string, wantAborts int) {
			t.Helper()
			relay := rig.exchange(t, testLimit, mcprelay.Streams{ClientIn: strings.NewReader(testInitReq + "\n"), ClientOut: clientOut}, resp)
			rig.expectState(t, 0, 0, wantAborts)
			relay.FailUnlessReady("server exited before completing startup handshake")
			rig.expectState(t, 0, 1, wantAborts)
		}
		t.Run("epipe_on_ready_response", func(t *testing.T) {
			rig := newRelayRig(t)
			_ = rig.stdoutR.Close()
			run(t, rig, rig.stdoutW, testOKResp+"\n", 1)
		})
		t.Run("unterminated_eof_stdout_response", func(t *testing.T) {
			var out bytes.Buffer
			run(t, newRelayRig(t), &out, testOKResp, 0)
			if out.String() != testOKResp {
				t.Fatalf("out = %q, want %q", out.String(), testOKResp)
			}
		})
	})

	t.Run("pre_readiness_failures_abort", func(t *testing.T) {
		const limit = 1024
		neverClosed, _ := io.Pipe()
		for name, s := range map[string]mcprelay.Streams{
			"oversized_stdin":                  {ClientIn: strings.NewReader(strings.Repeat("y", limit+1))},
			"oversized_stdin_line":             {ClientIn: strings.NewReader(strings.Repeat("y", limit+1) + "\n")},
			"trailing_cr_at_eof_exceeds_limit": {ClientIn: strings.NewReader(strings.Repeat("y", limit) + "\r")},
			"stdin_read_error":                 {ClientIn: errReader{errors.New("stdin broken")}},
			"stdout_read_error":                {ServerOut: errReader{errors.New("stdout broken")}},
			// The server keeps stdout open: rejection must not wait for a newline or EOF.
			"oversized_stdout_open_writer": {ServerOut: io.MultiReader(strings.NewReader(strings.Repeat("x", limit+1)), neverClosed)},
		} {
			t.Run(name, func(t *testing.T) {
				rig := newRelayRig(t)
				rig.exchange(t, limit, s, "")
				rig.expectState(t, 0, 1, 1)
			})
		}
	})

	t.Run("split_crlf_at_exact_limit_preserved_and_matched", func(t *testing.T) {
		rig := newRelayRig(t)
		// MultiReader delivers the CR and the LF in separate reads.
		clientIn := io.MultiReader(strings.NewReader(testInitReq+"\r"), strings.NewReader("\n"))
		rig.exchange(t, len(testInitReq), mcprelay.Streams{ClientIn: clientIn}, testOKResp+"\n")
		if got := rig.serverGot.String(); got != testInitReq+"\r\n" {
			t.Fatalf("split CRLF forwarded %q, want %q", got, testInitReq+"\r\n")
		}
		rig.expectState(t, 1, 0, 0)
	})

	t.Run("post_readiness_stdout_epipe_aborts_while_preserving_ready", func(t *testing.T) {
		rig := newRelayRig(t)
		_, done := rig.start(testLimit, mcprelay.Streams{ClientIn: strings.NewReader(testInitReq + "\n"), ClientOut: rig.stdoutW})
		go func() {
			_, _ = io.Copy(io.Discard, rig.childInR)
			_, _ = io.WriteString(rig.childOutW, testOKResp+"\nnoise\n")
		}()
		readLine(t, bufio.NewReader(rig.stdoutR), rig.stdoutR, "ready response")
		recv(t, rig.readyCh, "Ready callback")
		// The relay is now blocked writing "noise" to a client that goes away.
		_ = rig.stdoutR.Close()
		recv(t, done, "stdout relay exit after post-readiness EPIPE")
		recv(t, rig.stdinDone, "stdin relay exit")
		rig.expectState(t, 1, 0, 1)
	})
}
