package agentdispatch

import (
	"bytes"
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
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
)

const (
	isolatedMuxHeaderTimeout  = 5 * time.Second
	isolatedMuxMaxAckBytes    = 4096
	isolatedMuxMaxHeaderBytes = 512
)

// isolatedMuxMaxMCPStreams caps concurrent host-side session MCP wrapper
// processes an isolated container may spawn over the mux.
var isolatedMuxMaxMCPStreams = 32

// Transport errors may include the failed write's contents.
type isolatedInputError struct {
	written      int64
	sessionEnded bool
}

func (e *isolatedInputError) Error() string {
	return fmt.Sprintf("isolated provider input transfer failed after %d bytes", e.written)
}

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

// isolatedMuxTransport holds a failed write until reads end or DrainGrace
// passes. Yamux closes both directions on a write error, so input sent after
// the bridge exits would otherwise discard provider output still waiting in the
// pipe. A helper that keeps stdout open must not hold the error indefinitely.
type isolatedMuxTransport struct {
	io.ReadWriteCloser
	readsEnded chan struct{}
	endReads   func()
}

func newIsolatedMuxTransport(transport io.ReadWriteCloser) *isolatedMuxTransport {
	ended := make(chan struct{})
	return &isolatedMuxTransport{transport, ended, sync.OnceFunc(func() { close(ended) })}
}

func (t *isolatedMuxTransport) Read(p []byte) (int, error) {
	n, err := t.ReadWriteCloser.Read(p)
	if err != nil {
		t.endReads()
	}
	return n, err
}

func (t *isolatedMuxTransport) Write(p []byte) (int, error) {
	n, err := t.ReadWriteCloser.Write(p)
	if err != nil {
		select {
		case <-t.readsEnded:
		case <-time.After(isolatedbridge.DrainGrace):
		}
	}
	return n, err
}

func (t *isolatedMuxTransport) Close() error {
	defer t.endReads()
	return t.ReadWriteCloser.Close()
}

// isolatedMuxHost owns the host-side yamux client session connected to one
// isolated container's stdio, multiplexing the provider stream, CONNECT proxy
// tunnels, and host-side session MCP servers.
type isolatedMuxHost struct {
	session      *yamux.Session
	cancel       context.CancelFunc
	acpStdinRead *os.File
	inputDone    chan struct{}
	control      *yamux.Stream
	wg           sync.WaitGroup
	closeOnce    sync.Once
}

func startIsolatedMuxHost(
	ctx context.Context,
	transport io.ReadWriteCloser,
	launch *isolatedProviderLaunch,
	prompt []byte,
	providerStdoutWrite io.WriteCloser,
	acpStdinRead *os.File,
	onMuxErr func(error),
) (*isolatedMuxHost, error) {
	muxCtx, cancel := context.WithCancel(ctx)
	session, err := yamux.Client(newIsolatedMuxTransport(transport), isolatedbridge.NewMuxConfig())
	if err != nil {
		cancel()
		_ = transport.Close()
		return nil, fmt.Errorf("start isolated mux client: %w", err)
	}
	host := &isolatedMuxHost{session: session, cancel: cancel, acpStdinRead: acpStdinRead}
	mcpSem := make(chan struct{}, max(1, isolatedMuxMaxMCPStreams))
	host.wg.Go(func() {
		for {
			stream, err := session.AcceptStream()
			if err != nil {
				return
			}
			host.wg.Go(func() { launch.handleContainerStream(muxCtx, stream, mcpSem) })
		}
	})

	if err := host.performHandshake(launch.Handshake); err != nil {
		host.close()
		host.wg.Wait()
		return nil, err
	}

	providerStream, err := session.OpenStream()
	if err != nil {
		host.close()
		host.wg.Wait()
		return nil, fmt.Errorf("open isolated provider stream: %w", err)
	}

	host.inputDone = make(chan struct{})
	host.wg.Go(func() {
		defer close(host.inputDone)
		defer func() { _ = providerStream.Close() }()
		// Copy handles short writes and treats source EOF as a clean half-close.
		var input io.Reader = bytes.NewReader(prompt)
		if acpStdinRead != nil {
			// Release a pending RPC writer if the stream fails mid-request.
			defer func() { _ = acpStdinRead.Close() }()
			input = acpStdinRead
		}
		n, err := io.Copy(providerStream, input)
		if err == nil || muxCtx.Err() != nil || onMuxErr == nil {
			return
		}
		// Yamux may surface the transport's broken pipe before reporting
		// session shutdown. In either case the peer has stopped reading.
		onMuxErr(&isolatedInputError{
			written: n,
			sessionEnded: errors.Is(err, yamux.ErrStreamClosed) || errors.Is(err, yamux.ErrSessionShutdown) ||
				errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe),
		})
	})

	host.wg.Go(func() {
		defer func() { _ = providerStdoutWrite.Close() }()
		_, copyErr := io.Copy(providerStdoutWrite, providerStream)
		if copyErr != nil && !errors.Is(copyErr, io.EOF) && muxCtx.Err() == nil && onMuxErr != nil {
			onMuxErr(fmt.Errorf("isolated provider stream closed unexpectedly: %w", copyErr))
		}
	})

	return host, nil
}

func (h *isolatedMuxHost) performHandshake(handshake isolatedbridge.Handshake) error {
	control, err := h.session.OpenStream()
	if err != nil {
		return fmt.Errorf("open isolated control stream: %w", err)
	}
	_ = control.SetDeadline(time.Now().Add(isolatedbridge.HandshakeTimeout))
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
	var ack isolatedbridge.Ack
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

func (launch *isolatedProviderLaunch) handleContainerStream(ctx context.Context, stream *yamux.Stream, mcpSem chan struct{}) {
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(isolatedMuxHeaderTimeout))
	line, err := readMuxHeaderLine(stream, isolatedMuxMaxHeaderBytes)
	var hdr isolatedbridge.StreamHeader
	if err != nil || json.Unmarshal(line, &hdr) != nil {
		return
	}
	_ = stream.SetReadDeadline(time.Time{})
	switch hdr.Kind {
	case isolatedbridge.StreamKindProxy:
		launch.Proxy.ServeConn(ctx, stream)
	case isolatedbridge.StreamKindMCP:
		if launch.StagedMCP.Executable != "" && slices.Contains(launch.Handshake.AllowedMCPServers, hdr.Server) {
			select {
			case mcpSem <- struct{}{}:
				defer func() { <-mcpSem }()
				isolatedbridge.RelayMCP(ctx, stream, launch.mcpCommand(hdr.Server))
			default:
			}
		}
	}
}

func (launch *isolatedProviderLaunch) mcpCommand(serverName string) *exec.Cmd {
	args := sessionMCPWrapperArgsWithSpec(launch.RunDir, serverName, launch.StagedMCP.SpecPath, launch.StagedMCP.Digest, launch.VerifyMCPHandshake)
	cmd := exec.CommandContext(context.Background(), launch.StagedMCP.Executable, args...) // #nosec G204 -- Agent Layer session MCP wrapper executable.
	cmd.Env = launch.HostMCPEnv
	return cmd
}

// finish runs after the provider exits and the RPC writer has closed. Unblock
// pending writes and join input reporting before cancelling the remaining work.
// An explicit stop still calls close directly to cancel blocked reads and writes.
func (h *isolatedMuxHost) finish() bool {
	if h == nil {
		return true
	}
	// Missing confirmation rules out a fresh retry, including after a
	// transport failure that truncated the provider's final records.
	_ = h.control.SetReadDeadline(time.Now().Add(isolatedbridge.DrainGrace))
	var receipt [len(isolatedbridge.OutputDrained)]byte
	_, err := io.ReadFull(h.control, receipt[:])
	_ = h.session.Close()
	<-h.inputDone
	h.close()
	return err == nil && string(receipt[:]) == isolatedbridge.OutputDrained
}

func (h *isolatedMuxHost) close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		h.cancel()
		if h.acpStdinRead != nil {
			_ = h.acpStdinRead.Close()
		}
		_ = h.session.Close()
	})
}
