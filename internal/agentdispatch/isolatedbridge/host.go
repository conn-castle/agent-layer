package isolatedbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
)

const (
	isolatedMuxHeaderTimeout  = 5 * time.Second
	isolatedMuxMaxAckBytes    = 4096
	isolatedMuxMaxHeaderBytes = 512
	// isolatedMuxMaxMCPStreams caps concurrent host-side session MCP wrapper
	// processes an isolated container may spawn over the mux.
	isolatedMuxMaxMCPStreams = 32
)

// readMuxHeaderLine reads one newline-delimited header line byte-by-byte so no
// trailing payload bytes are buffered ahead of the caller's stream reader.
func readMuxHeaderLine(r io.Reader, maxBytes int) ([]byte, error) {
	buf := make([]byte, 0, 64)
	var one [1]byte
	for len(buf) < maxBytes {
		n, err := r.Read(one[:])
		if n == 1 {
			if one[0] == '\n' {
				return buf, nil
			}
			buf = append(buf, one[0])
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("mux stream header exceeded limit")
}

// isolatedMuxTransport holds a failed write until reads end or drainGrace
// passes. Yamux closes both directions on a write error, so input sent after
// the bridge exits would otherwise discard provider output still waiting in the
// pipe. A helper that keeps stdout open must not hold the error indefinitely.
type isolatedMuxTransport struct {
	io.ReadWriteCloser
	writeFailed atomic.Bool
	drainDone   chan struct{}
	endDrain    func()
}

func newIsolatedMuxTransport(transport io.ReadWriteCloser) *isolatedMuxTransport {
	ended := make(chan struct{})
	return &isolatedMuxTransport{
		ReadWriteCloser: transport,
		drainDone:       ended,
		endDrain:        sync.OnceFunc(func() { close(ended) }),
	}
}

func (t *isolatedMuxTransport) Read(p []byte) (int, error) {
	n, err := t.ReadWriteCloser.Read(p)
	if err != nil {
		t.endDrain()
	}
	return n, err
}

func (t *isolatedMuxTransport) Write(p []byte) (int, error) {
	n, err := t.ReadWriteCloser.Write(p)
	if err == nil {
		return n, nil
	}
	t.writeFailed.Store(true)
	select {
	case <-t.drainDone:
	case <-time.After(drainGrace):
		t.endDrain()
	}
	// A read can write a window update. Only ErrSessionShutdown tells
	// yamux to keep returning buffered data if that update fails.
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) {
		return n, yamux.ErrSessionShutdown
	}
	return n, err
}

func (t *isolatedMuxTransport) Close() error {
	// Cancellation can race a failed prompt write. Share its deadline
	// before closing the pipe under the receive loop.
	if t.writeFailed.Load() {
		<-t.drainDone
	}
	defer t.endDrain()
	return t.ReadWriteCloser.Close()
}

// HostConfig connects the provider pipes and the services available to one
// container. Stdin and Stdout must support concurrent Close to interrupt I/O.
// Only servers named in the handshake can request an MCP command.
type HostConfig struct {
	Handshake  Handshake
	Stdin      io.ReadCloser
	Stdout     io.WriteCloser
	Proxy      *connectproxy.Proxy
	MCPCommand func(string) *exec.Cmd

	// RequestStop interrupts the provider on a local input failure. A peer
	// disconnect instead leaves output and the provider exit status to drain.
	RequestStop func()
	OutputError func(error)
}

// Host owns one host-side mux session until Finish joins its goroutines.
type Host struct {
	session   *yamux.Session
	control   *yamux.Stream
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	inputDone chan struct{}
	inputErr  error
}

// StartHost takes ownership of transport, Stdin and Stdout, including on setup
// failure. Cancelling ctx stops the session but allows buffered output to drain.
func StartHost(ctx context.Context, transport io.ReadWriteCloser, cfg HostConfig) (*Host, error) {
	closeInput := sync.OnceFunc(func() { _ = cfg.Stdin.Close() })
	outputDone := make(chan struct{})
	closeOutput := sync.OnceFunc(func() {
		_ = cfg.Stdout.Close()
		close(outputDone)
	})
	session, err := yamux.Client(newIsolatedMuxTransport(transport), newMuxConfig())
	if err != nil {
		closeInput()
		closeOutput()
		_ = transport.Close()
		return nil, fmt.Errorf("start isolated mux client: %w", err)
	}
	muxCtx, cancel := context.WithCancel(ctx)
	host := &Host{session: session, cancel: cancel, inputDone: make(chan struct{})}
	host.wg.Go(func() {
		<-muxCtx.Done()
		closeInput()
		_ = session.Close()
		// Cleanup can cancel a successful run while the reader is behind.
		// Yamux still serves buffered bytes after Close. Bound a stalled writer.
		select {
		case <-outputDone:
		case <-time.After(drainGrace):
			closeOutput()
		}
	})
	mcpSem := make(chan struct{}, isolatedMuxMaxMCPStreams)
	host.wg.Go(func() {
		for {
			stream, err := session.AcceptStream()
			if err != nil {
				return
			}
			host.wg.Go(func() { cfg.handleContainerStream(muxCtx, stream, mcpSem) })
		}
	})

	if err := host.performHandshake(cfg.Handshake); err != nil {
		closeOutput()
		cancel()
		host.wg.Wait()
		return nil, err
	}

	providerStream, err := session.OpenStream()
	if err != nil {
		closeOutput()
		cancel()
		host.wg.Wait()
		return nil, fmt.Errorf("open isolated provider stream: %w", err)
	}

	host.wg.Go(func() {
		defer close(host.inputDone)
		defer func() { _ = providerStream.Close() }()
		// Release a pending RPC writer if the stream fails mid-request.
		defer closeInput()
		n, err := io.Copy(providerStream, cfg.Stdin)
		if err == nil || muxCtx.Err() != nil {
			return
		}
		// Transport errors may include the failed write's contents.
		host.inputErr = fmt.Errorf("isolated provider input transfer failed after %d bytes", n)
		// The transport reports a broken pipe as session shutdown. Other
		// copy failures, including a local stdin read error, require a stop.
		disconnected := errors.Is(err, yamux.ErrStreamClosed) || errors.Is(err, yamux.ErrSessionShutdown)
		if !disconnected && cfg.RequestStop != nil {
			cfg.RequestStop()
		}
	})

	host.wg.Go(func() {
		defer closeOutput()
		_, err := io.Copy(cfg.Stdout, providerStream)
		if err != nil && !errors.Is(err, io.EOF) && muxCtx.Err() == nil && cfg.OutputError != nil {
			cfg.OutputError(fmt.Errorf("isolated provider stream closed unexpectedly: %w", err))
		}
	})

	return host, nil
}

func (h *Host) performHandshake(handshake Handshake) error {
	control, err := h.session.OpenStream()
	if err != nil {
		return fmt.Errorf("open isolated control stream: %w", err)
	}
	_ = control.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := json.NewEncoder(control).Encode(handshake); err != nil {
		_ = control.Close()
		return fmt.Errorf("write isolated control handshake: %w", err)
	}
	// Half-close write side so the bridge's io.ReadAll completes while keeping
	// the read side open for the bridge's acknowledgement.
	if err := control.Close(); err != nil {
		return fmt.Errorf("half-close isolated control stream: %w", err)
	}
	rawAck, err := readMuxHeaderLine(control, isolatedMuxMaxAckBytes)
	if err != nil {
		return fmt.Errorf("read isolated control handshake ack: %w", err)
	}
	var ack handshakeAck
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		return fmt.Errorf("decode isolated control handshake ack: %w", err)
	}
	if !ack.OK {
		reason := strings.TrimSpace(ack.Error)
		if reason == "" {
			reason = "unknown container setup failure"
		}
		return fmt.Errorf("isolated container bridge setup failed: %s", reason)
	}
	h.control = control
	return nil
}

func (cfg *HostConfig) handleContainerStream(ctx context.Context, stream *yamux.Stream, mcpSem chan struct{}) {
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(isolatedMuxHeaderTimeout))
	line, err := readMuxHeaderLine(stream, isolatedMuxMaxHeaderBytes)
	var hdr streamHeader
	if err != nil || json.Unmarshal(line, &hdr) != nil {
		return
	}
	_ = stream.SetReadDeadline(time.Time{})
	switch hdr.Kind {
	case streamKindProxy:
		if cfg.Proxy != nil {
			cfg.Proxy.ServeConn(ctx, stream)
		}
	case streamKindMCP:
		if cfg.MCPCommand != nil && slices.Contains(cfg.Handshake.AllowedMCPServers, hdr.Server) {
			select {
			case mcpSem <- struct{}{}:
				defer func() { <-mcpSem }()
				relayMCP(ctx, stream, cfg.MCPCommand(hdr.Server))
			default:
			}
		}
	}
}

// Finish runs once after provider exit and the caller has closed the input
// writer and finished reading output. Only the bridge's explicit receipt
// confirms a complete drain. Local EOF can also mean transport failure.
func (h *Host) Finish() (drained bool, inputErr error) {
	_ = h.control.SetReadDeadline(time.Now().Add(drainGrace))
	var receipt [len(outputDrained)]byte
	_, err := io.ReadFull(h.control, receipt[:])
	// Unblock pending writes and join input reporting before cancellation
	// so the final failed write is not mistaken for an explicit stop.
	_ = h.session.Close()
	<-h.inputDone
	h.cancel()
	h.wg.Wait()
	return err == nil && string(receipt[:]) == outputDrained, h.inputErr
}
