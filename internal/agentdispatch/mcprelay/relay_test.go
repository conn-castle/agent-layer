package mcprelay_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcprelay"
)

const testInitReq = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`

type relayRig struct {
	clientR   *io.PipeReader
	clientW   *io.PipeWriter
	childInR  *io.PipeReader
	childInW  *io.PipeWriter
	childOutR *io.PipeReader
	childOutW *io.PipeWriter
	stdoutR   *io.PipeReader
	stdoutW   *io.PipeWriter

	mu        sync.Mutex
	ready     int
	failed    []string
	readyCh   chan struct{}
	abortedCh chan struct{}
	stdinDone chan struct{}
	closeOnce sync.Once
	aborts    atomic.Int32
	onReady   func()
	onAbort   func()
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	r := &relayRig{
		readyCh:   make(chan struct{}, 1),
		abortedCh: make(chan struct{}, 1),
		stdinDone: make(chan struct{}),
	}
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
	if r.onReady != nil {
		r.onReady()
	}
	r.mu.Lock()
	r.ready++
	r.mu.Unlock()
	select {
	case r.readyCh <- struct{}{}:
	default:
	}
}

func (r *relayRig) Failed(reason string) {
	r.mu.Lock()
	r.failed = append(r.failed, reason)
	r.mu.Unlock()
}

func (r *relayRig) Write(p []byte) (int, error) { return r.childInW.Write(p) }

func (r *relayRig) Close() error {
	err := r.childInW.Close()
	r.closeOnce.Do(func() { close(r.stdinDone) })
	return err
}

func (r *relayRig) abort() {
	r.aborts.Add(1)
	if r.onAbort != nil {
		r.onAbort()
	}
	select {
	case r.abortedCh <- struct{}{}:
	default:
	}
}

func (r *relayRig) newRelay(limit int) *mcprelay.Relay {
	return mcprelay.New(mcprelay.Config{MaxStartupFrameBytes: limit, Readiness: r, OnAbort: r.abort})
}

func (r *relayRig) start(limit int, streams mcprelay.Streams, closeStdout bool) (*mcprelay.Relay, <-chan struct{}) {
	relay := r.newRelay(limit)
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay.Run(streams)
		if closeStdout {
			_ = r.stdoutW.Close()
		}
	}()
	return relay, done
}

func (r *relayRig) state() (int, []string, int32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ready, slices.Clone(r.failed), r.aborts.Load()
}

func (r *relayRig) expectState(t *testing.T, wantReady, wantFailed int, wantAborts int32) []string {
	t.Helper()
	ready, failed, aborts := r.state()
	if ready != wantReady || len(failed) != wantFailed || aborts != wantAborts {
		t.Fatalf("got ready=%d failed=%v aborts=%d, want ready=%d len(failed)=%d aborts=%d",
			ready, failed, aborts, wantReady, wantFailed, wantAborts)
	}
	return failed
}

type writeHook struct {
	w       io.Writer
	onWrite func([]byte)
}

func (h writeHook) Write(p []byte) (int, error) { h.onWrite(p); return h.w.Write(p) }

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func waitChan(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func readLineBounded(t *testing.T, r *bufio.Reader, closer io.Closer, desc string) string {
	t.Helper()
	ch := make(chan struct {
		line string
		err  error
	}, 1)
	go func() {
		line, err := r.ReadString('\n')
		ch <- struct {
			line string
			err  error
		}{line, err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("%s: %v", desc, got.err)
		}
		return got.line
	case <-time.After(10 * time.Second):
		_ = closer.Close()
		t.Fatalf("timed out waiting for %s", desc)
		return ""
	}
}

// runExchange drains ServerIn (ensuring trackRequest completed) before writing resps.
func runExchange(t *testing.T, reqs, resps []string) *relayRig {
	t.Helper()
	rig := newRelayRig(t)
	srvErr := make(chan error, 1)
	go func() {
		defer func() { _ = rig.childOutW.Close() }()
		if _, err := io.Copy(io.Discard, rig.childInR); err != nil {
			srvErr <- err
			return
		}
		for _, resp := range resps {
			if _, err := io.WriteString(rig.childOutW, resp+"\n"); err != nil {
				srvErr <- err
				return
			}
		}
		srvErr <- nil
	}()
	rig.newRelay(0).Run(mcprelay.Streams{
		ClientIn:  strings.NewReader(strings.Join(reqs, "\n") + "\n"),
		ClientOut: io.Discard,
		ServerIn:  rig,
		ServerOut: rig.childOutR,
	})
	waitChan(t, rig.stdinDone, "stdin relay exit")
	if err := <-srvErr; err != nil {
		t.Fatalf("fake server: %v", err)
	}
	return rig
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
			failed := runExchange(t, reqs, tc.resps).expectState(t, tc.wantReady, wantFailed, 0)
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
		runExchange(t, reqs, []string{`{"jsonrpc":"2.0","id":0,"result":{}}`}).expectState(t, 0, 0, 0)
		runExchange(t, reqs, []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, total-1)}).expectState(t, 1, 0, 0)
	})
}

func TestRelayPassthroughArmingAndReadinessOrdering(t *testing.T) {
	t.Run("passthrough_armed_before_response_exposed_and_ready_after_write", func(t *testing.T) {
		const limit = 128 * 1024
		rig := newRelayRig(t)
		publishStarted, releasePublish := make(chan struct{}, 1), make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releasePublish:
			default:
				close(releasePublish)
			}
		})
		rig.onReady = func() {
			select {
			case publishStarted <- struct{}{}:
			default:
			}
			<-releasePublish
		}

		var readyDuringWrite atomic.Bool
		_, runDone := rig.start(limit, mcprelay.Streams{
			ClientIn: rig.clientR,
			ClientOut: writeHook{w: rig.stdoutW, onWrite: func(b []byte) {
				if strings.Contains(string(b), `"2026-07-28"`) {
					ready, _, _ := rig.state()
					readyDuringWrite.Store(ready > 0)
				}
			}},
			ServerIn:  rig,
			ServerOut: rig.childOutR,
		}, true)

		largeReq := `{"jsonrpc":"2.0","id":2,"params":{"blob":"` + strings.Repeat("A", limit*2) + `"}}` + "\n"
		largeResp := `{"jsonrpc":"2.0","id":2,"result":{"blob":"` + strings.Repeat("B", limit*2) + `"}}` + "\n"
		serverGotLarge, serverErr := make(chan struct{}), make(chan error, 1)
		go func() {
			defer func() { _ = rig.childOutW.Close() }()
			r := bufio.NewReaderSize(rig.childInR, 64*1024)
			if first, err := r.ReadString('\n'); err != nil || first != "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server/discover\"}\r\n" {
				serverErr <- fmt.Errorf("startup line=%q err=%v", first, err)
				return
			}
			if _, err := io.WriteString(rig.childOutW, "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2026-07-28\"}}\n"); err != nil {
				serverErr <- err
				return
			}
			if got, err := io.ReadAll(r); err != nil || string(got) != largeReq {
				serverErr <- fmt.Errorf("large stdin len=%d want=%d err=%v", len(got), len(largeReq), err)
				return
			}
			close(serverGotLarge)
			_, err := io.WriteString(rig.childOutW, largeResp)
			serverErr <- err
		}()

		if _, err := io.WriteString(rig.clientW, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server/discover\"}\r\n"); err != nil {
			t.Fatal(err)
		}
		clientReader := bufio.NewReaderSize(rig.stdoutR, 64*1024)
		if got := readLineBounded(t, clientReader, rig.stdoutR, "startup response"); got != "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2026-07-28\"}}\n" {
			t.Fatalf("unexpected startup response: %q", got)
		}
		if readyDuringWrite.Load() {
			t.Fatal("Ready fired before ClientOut.Write completed")
		}

		// Immediately blast >limit stdin payload while Ready() is still blocked.
		writeErr := make(chan error, 1)
		go func() {
			_, err := io.WriteString(rig.clientW, largeReq)
			_ = rig.clientW.Close()
			writeErr <- err
		}()
		waitChan(t, serverGotLarge, "server receiving >limit stdin while Ready is blocked")
		waitChan(t, publishStarted, "Ready callback starting")
		close(releasePublish)

		if gotResp, err := io.ReadAll(clientReader); err != nil || string(gotResp) != largeResp {
			t.Fatalf("large stdout len=%d want=%d err=%v", len(gotResp), len(largeResp), err)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("client write: %v", err)
		}
		if err := <-serverErr; err != nil {
			t.Fatalf("server: %v", err)
		}
		waitChan(t, rig.stdinDone, "stdin relay exit")
		waitChan(t, runDone, "stdout relay exit")
		rig.expectState(t, 1, 0, 0)
	})

	t.Run("mid_frame_and_short_non_newline_stdin_passthrough", func(t *testing.T) {
		const limit = 128 * 1024
		rig := newRelayRig(t)
		_, runDone := rig.start(limit, mcprelay.Streams{ClientIn: rig.clientR, ClientOut: rig.stdoutW, ServerIn: rig, ServerOut: rig.childOutR}, true)

		prefix, suffix := bytes.Repeat([]byte("P"), 80*1024), append(bytes.Repeat([]byte("S"), 120*1024), '\n')
		const trailingNoNL = "raw-no-nl"
		firstRead, gotMid, gotRaw := make(chan struct{}), make(chan []byte, 1), make(chan string, 1)
		go func() {
			defer func() { _ = rig.childOutW.Close() }()
			r := bufio.NewReaderSize(rig.childInR, 64*1024)
			_, _ = r.ReadString('\n')
			close(firstRead)
			line, _ := r.ReadBytes('\n')
			gotMid <- line
			buf := make([]byte, len(trailingNoNL))
			if _, err := io.ReadFull(r, buf); err == nil {
				gotRaw <- string(buf)
			}
			_, _ = io.Copy(io.Discard, r)
		}()

		_, _ = io.WriteString(rig.clientW, testInitReq+"\n")
		waitChan(t, firstRead, "server reading initialize")
		_, _ = rig.clientW.Write(prefix)
		_, _ = io.WriteString(rig.childOutW, "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n")
		readLineBounded(t, bufio.NewReader(rig.stdoutR), rig.stdoutR, "ready response")
		waitChan(t, rig.readyCh, "Ready callback")

		_, _ = rig.clientW.Write(suffix)
		if !bytes.Equal(<-gotMid, append(slices.Clone(prefix), suffix...)) {
			t.Fatal("mid-frame passthrough payload mismatch")
		}
		_, _ = io.WriteString(rig.clientW, trailingNoNL)
		select {
		case got := <-gotRaw:
			if got != trailingNoNL {
				t.Fatalf("short raw payload = %q, want %q", got, trailingNoNL)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("short post-readiness non-newline payload stalled")
		}
		_ = rig.clientW.Close()
		waitChan(t, rig.stdinDone, "stdin relay exit")
		waitChan(t, runDone, "stdout relay exit")
		rig.expectState(t, 1, 0, 0)
	})

	t.Run("pipelined_large_stdout_frame_buffered_with_ready_response", func(t *testing.T) {
		const limit = 1024
		rig := newRelayRig(t)
		payload := "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"data\":\"" + strings.Repeat("Z", limit*4) + "\"}}\n"
		go func() {
			defer func() { _ = rig.childOutW.Close() }()
			_, _ = io.Copy(io.Discard, rig.childInR)
			_, _ = io.WriteString(rig.childOutW, payload)
		}()
		var outBuf bytes.Buffer
		rig.newRelay(limit).Run(mcprelay.Streams{
			ClientIn:  strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server/discover\"}\n"),
			ClientOut: &outBuf,
			ServerIn:  rig,
			ServerOut: rig.childOutR,
		})
		waitChan(t, rig.stdinDone, "stdin relay exit")
		rig.expectState(t, 1, 0, 0)
		if outBuf.String() != payload {
			t.Fatalf("pipelined stdout len=%d, want %d", outBuf.Len(), len(payload))
		}
	})
}

func TestRelayStartupLimitsWriteFailuresAndAbortShutdown(t *testing.T) {
	t.Run("uncommitted_ready_paths_allow_fail_unless_ready", func(t *testing.T) {
		const rawResp = `{"jsonrpc":"2.0","id":1,"result":{}}`
		for _, tc := range []struct {
			name       string
			closePipe  bool
			resp       string
			wantOut    string
			wantAborts int32
		}{
			{"epipe_on_ready_response", true, rawResp + "\n", "", 1},
			{"unterminated_eof_stdout_response", false, rawResp, rawResp, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rig := newRelayRig(t)
				var outBuf bytes.Buffer
				var clientOut io.Writer = &outBuf
				if tc.closePipe {
					_ = rig.stdoutR.Close()
					clientOut = rig.stdoutW
				}
				go func() {
					defer func() { _ = rig.childOutW.Close() }()
					_, _ = io.Copy(io.Discard, rig.childInR)
					_, _ = io.WriteString(rig.childOutW, tc.resp)
				}()
				relay := rig.newRelay(0)
				relay.Run(mcprelay.Streams{ClientIn: strings.NewReader(testInitReq + "\n"), ClientOut: clientOut, ServerIn: rig, ServerOut: rig.childOutR})
				waitChan(t, rig.stdinDone, "stdin relay exit")
				rig.expectState(t, 0, 0, tc.wantAborts)
				if tc.wantOut != "" && outBuf.String() != tc.wantOut {
					t.Fatalf("out = %q, want %q", outBuf.String(), tc.wantOut)
				}
				relay.FailUnlessReady("server exited before completing startup handshake")
				rig.expectState(t, 0, 1, tc.wantAborts)
			})
		}
	})

	for _, tc := range []struct {
		name      string
		limit     int
		clientIn  io.Reader
		serverOut io.Reader // nil uses rig.childOutR
		writeOut  []byte
	}{
		{"oversized_stdout_open_writer", 1024, strings.NewReader(""), nil, bytes.Repeat([]byte("x"), 1536)},
		{"stdout_read_error", 1024, strings.NewReader(""), errReader{err: errors.New("stdout broken")}, nil},
		{"oversized_stdin", 1024, bytes.NewReader(bytes.Repeat([]byte("y"), 1536)), nil, nil},
		{"stdin_read_error", 1024, errReader{err: errors.New("stdin broken")}, nil, nil},
		{"trailing_cr_at_eof_exceeds_limit", len(testInitReq), strings.NewReader(testInitReq + "\r"), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRelayRig(t)
			go func() { _, _ = io.Copy(io.Discard, rig.childInR) }()
			serverOut := tc.serverOut
			if serverOut == nil {
				serverOut = rig.childOutR
			}
			if tc.writeOut != nil {
				go func() { _, _ = rig.childOutW.Write(tc.writeOut) }()
			} else if tc.serverOut == nil {
				rig.onAbort = func() { _ = rig.childOutW.Close() }
			}
			_, done := rig.start(tc.limit, mcprelay.Streams{ClientIn: tc.clientIn, ClientOut: io.Discard, ServerIn: rig, ServerOut: serverOut}, false)
			waitChan(t, done, tc.name+" relay exit")
			waitChan(t, rig.stdinDone, tc.name+" stdin exit")
			rig.expectState(t, 0, 1, 1)
		})
	}

	t.Run("split_crlf_at_exact_limit_preserved_and_matched", func(t *testing.T) {
		rig := newRelayRig(t)
		gotReq := make(chan string, 1)
		go func() {
			defer func() { _ = rig.childOutW.Close() }()
			data, _ := io.ReadAll(rig.childInR)
			gotReq <- string(data)
			_, _ = io.WriteString(rig.childOutW, "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n")
		}()
		_, done := rig.start(len(testInitReq), mcprelay.Streams{ClientIn: rig.clientR, ClientOut: io.Discard, ServerIn: rig, ServerOut: rig.childOutR}, false)
		_, _ = io.WriteString(rig.clientW, testInitReq+"\r")
		_, _ = io.WriteString(rig.clientW, "\n")
		_ = rig.clientW.Close()
		waitChan(t, done, "split-CRLF relay exit")
		waitChan(t, rig.stdinDone, "split-CRLF stdin exit")
		if got := <-gotReq; got != testInitReq+"\r\n" {
			t.Fatalf("split CRLF forwarded %q, want %q", got, testInitReq+"\r\n")
		}
		rig.expectState(t, 1, 0, 0)
	})

	t.Run("post_readiness_stdout_epipe_aborts_while_preserving_ready", func(t *testing.T) {
		rig := newRelayRig(t)
		_, done := rig.start(0, mcprelay.Streams{ClientIn: strings.NewReader(testInitReq + "\n"), ClientOut: rig.stdoutW, ServerIn: rig, ServerOut: rig.childOutR}, false)
		go func() {
			defer func() { _ = rig.childOutW.Close() }()
			_, _ = io.Copy(io.Discard, rig.childInR)
			_, _ = io.WriteString(rig.childOutW, "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n")
			payload := bytes.Repeat([]byte("noise\n"), 1024)
			for {
				select {
				case <-rig.abortedCh:
					_, _ = rig.childOutW.Write(payload)
					return
				default:
					if _, err := rig.childOutW.Write(payload); err != nil {
						return
					}
				}
			}
		}()

		readLineBounded(t, bufio.NewReader(rig.stdoutR), rig.stdoutR, "ready response")
		waitChan(t, rig.readyCh, "Ready callback")
		_ = rig.stdoutR.Close()
		waitChan(t, done, "stdout relay exit after post-readiness EPIPE")
		waitChan(t, rig.stdinDone, "stdin relay exit")
		rig.expectState(t, 1, 0, 1)
	})
}
