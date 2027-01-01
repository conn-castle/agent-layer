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
	readsEnded    chan struct{}
	endReads      func()
	writeReady    chan struct{}
	drainTimedOut atomic.Bool
}

func newIsolatedMuxTransport(transport io.ReadWriteCloser) *isolatedMuxTransport {
	ended := make(chan struct{})
	t := &isolatedMuxTransport{
		ReadWriteCloser: transport,
		readsEnded:      ended,
		endReads:        sync.OnceFunc(func() { close(ended) }),
		writeReady:      make(chan struct{}, 1),
	}
	t.writeReady <- struct{}{}
	return t
}

func (t *isolatedMuxTransport) Read(p []byte) (int, error) {
	n, err := t.ReadWriteCloser.Read(p)
	if err != nil {
		t.endReads()
	}
	return n, err
}

func (t *isolatedMuxTransport) Write(p []byte) (int, error) {
	if _, ok := <-t.writeReady; !ok {
		return 0, yamux.ErrSessionShutdown
	}
	defer func() { t.writeReady <- struct{}{} }()
	n, err := t.ReadWriteCloser.Write(p)
	if err != nil {
		select {
		case <-t.readsEnded:
		case <-time.After(drainGrace):
			t.drainTimedOut.Store(true)
		}
		// A read can write a window update. Only ErrSessionShutdown tells
		// yamux to keep returning buffered data if that update fails.
		if errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) {
			err = yamux.ErrSessionShutdown
		}
	}
	return n, err
}

// stopWrites lets an in-flight write finish its drain before Session.Close
// wakes idle yamux readers. Bound even a write stuck in the underlying pipe.
func (t *isolatedMuxTransport) stopWrites() {
	select {
	case _, ok := <-t.writeReady:
		if ok {
			close(t.writeReady)
		}
	case <-time.After(drainGrace):
	}
}

func (t *isolatedMuxTransport) Close() error {
	t.endReads()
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
	transport *isolatedMuxTransport
	drained   func() bool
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
	conn := newIsolatedMuxTransport(transport)
	session, err := yamux.Client(conn, newMuxConfig())
	if err != nil {
		closeInput()
		closeOutput()
		_ = transport.Close()
		return nil, fmt.Errorf("start isolated mux client: %w", err)
	}
	muxCtx, cancel := context.WithCancel(ctx)
	host := &Host{session: session, transport: conn, cancel: cancel, inputDone: make(chan struct{})}
	host.wg.Go(func() {
		<-muxCtx.Done()
		closeInput()
		host.closeSession()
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

	var providerStream *yamux.Stream
	control, err := session.OpenStream()
	if err == nil {
		// Open this before the handshake, which lets the provider start. One
		// that exits at once can end the session before a later open returns.
		providerStream, err = session.OpenStream()
	}
	if err != nil {
		err = fmt.Errorf("open isolated container streams: %w", err)
	} else {
		err = host.performHandshake(control, cfg.Handshake)
	}
	if err != nil {
		closeOutput()
		cancel()
		host.wg.Wait()
		return nil, err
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
		// The transport reports a broken pipe as session shutdown.
		disconnected := errors.Is(err, yamux.ErrStreamClosed) || errors.Is(err, yamux.ErrSessionShutdown)
		if !disconnected && cfg.RequestStop != nil {
			cfg.RequestStop()
		}
	})

	host.wg.Go(func() {
		defer closeOutput()
		_, err := io.Copy(cfg.Stdout, providerStream)
		// A helper may keep the pipe open even after a complete response.
		// Without the receipt, a forced cutoff must not look like clean EOF.
		if err == nil && conn.drainTimedOut.Load() && !host.drained() {
			err = errors.New("timed out draining isolated provider output")
		}
		if err != nil && !errors.Is(err, io.EOF) && muxCtx.Err() == nil && cfg.OutputError != nil {
			cfg.OutputError(fmt.Errorf("isolated provider stream closed unexpectedly: %w", err))
		}
	})

	return host, nil
}

func (h *Host) performHandshake(control *yamux.Stream, handshake Handshake) error {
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
	h.drained = sync.OnceValue(func() bool {
		_ = control.SetReadDeadline(time.Now().Add(drainGrace))
		var receipt [len(outputDrained)]byte
		_, err := io.ReadFull(control, receipt[:])
		return err == nil && string(receipt[:]) == outputDrained
	})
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

func (h *Host) closeSession() {
	h.transport.stopWrites()
	_ = h.session.Close()
}

// Finish runs once after provider exit and the caller has closed the input
// writer and finished reading output. Only the bridge's explicit receipt
// confirms a complete drain. Local EOF can also mean transport failure.
func (h *Host) Finish() (drained bool, inputErr error) {
	drained = h.drained()
	// Unblock pending writes and join input reporting before cancellation
	// so the final failed write is not mistaken for an explicit stop.
	h.closeSession()
	<-h.inputDone
	h.cancel()
	h.wg.Wait()
	return drained, h.inputErr
}
