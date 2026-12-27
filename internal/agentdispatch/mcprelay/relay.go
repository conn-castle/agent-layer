// Package mcprelay implements the protocol-agnostic JSON-RPC 2.0 startup
// handshake tracker and bidirectional stdio stream relay for session-scoped
// MCP servers.
package mcprelay

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
)

const (
	// DefaultMaxStartupFrameBytes is the default byte limit for each JSON-RPC
	// line exchanged before raw passthrough is armed.
	DefaultMaxStartupFrameBytes = 16 * 1024 * 1024

	// MaxPendingRequests is the maximum number of in-flight startup JSON-RPC
	// request IDs retained for response matching before evicting the oldest.
	MaxPendingRequests = 256

	relayBufferSize = 64 * 1024
)

// Readiness observes startup handshake completion or failure.
// Ready and Failed are serialized and mutually exclusive: at most one is
// invoked over a Relay's lifetime.
type Readiness interface {
	Ready()
	Failed(reason string)
}

// Streams holds the client and server stdio endpoints bridged by a Relay.
type Streams struct {
	ClientIn  io.Reader
	ClientOut io.Writer
	ServerIn  io.WriteCloser
	ServerOut io.Reader
}

// Config configures a startup-handshake and passthrough Relay.
type Config struct {
	// MaxStartupFrameBytes bounds each JSON-RPC line before raw passthrough
	// is armed. Non-positive values default to DefaultMaxStartupFrameBytes.
	MaxStartupFrameBytes int

	// Readiness receives at most one terminal startup transition.
	Readiness Readiness

	// OnAbort is invoked when a framing or stream failure requires bounded
	// shutdown of the server process. It may be called concurrently from the
	// stdin and stdout relay paths.
	OnAbort func()
}

// Relay bridges client and server stdio streams through startup JSON-RPC 2.0
// handshake matching, then switches both directions to unbounded raw
// passthrough once a matching success response is observed.
type Relay struct {
	maxStartupFrameBytes int
	onAbort              func()
	tracker              handshakeTracker
}

// New constructs a Relay with the given configuration.
func New(cfg Config) *Relay {
	maxBytes := cfg.MaxStartupFrameBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxStartupFrameBytes
	}
	return &Relay{
		maxStartupFrameBytes: maxBytes,
		onAbort:              cfg.OnAbort,
		tracker:              newHandshakeTracker(cfg.Readiness),
	}
}

// Run starts the client-to-server stdin relay in a background goroutine and
// runs the server-to-client stdout relay until the server stream ends or
// relaying fails. It does not wait for ClientIn to close because a client may
// keep stdin open after the server exits.
func (r *Relay) Run(streams Streams) {
	go r.relayStdin(streams.ClientIn, streams.ServerIn)
	r.relayStdout(streams.ServerOut, streams.ClientOut)
}

// FailUnlessReady records a startup failure if readiness has not yet been
// committed. Callers use this after server exit to report premature
// termination.
func (r *Relay) FailUnlessReady(reason string) {
	r.tracker.markFailedUnlessReady(reason)
}

func (r *Relay) abort() {
	if r.onAbort != nil {
		r.onAbort()
	}
}

func frameLimitExceededMessage(maxBytes int) string {
	return fmt.Sprintf("MCP stdio JSON-RPC line exceeded %d byte limit", maxBytes)
}

func lineContentLen(chunk []byte) int {
	n := len(chunk)
	if n > 0 && chunk[n-1] == '\n' {
		n--
		if n > 0 && chunk[n-1] == '\r' {
			n--
		}
	}
	return n
}

func readBoundedLine(reader *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		b, err := reader.ReadByte()
		if err != nil && buf.Len() <= maxBytes {
			return buf.Bytes(), err
		}
		// Reject as soon as the content exceeds the limit, without waiting
		// for a newline, EOF, or enough bytes to fill the reader's buffer.
		// One trailing CR is provisional until the next byte arrives.
		if err != nil || (b != '\n' && buf.Len() >= maxBytes && (buf.Len() > maxBytes || b != '\r')) {
			return nil, errors.New(frameLimitExceededMessage(maxBytes))
		}
		buf.WriteByte(b)
		if b == '\n' {
			return buf.Bytes(), nil
		}
	}
}

func flushStartupLineAndChunks(w io.Writer, lineBuf *bytes.Buffer, chunks ...[]byte) bool {
	if lineBuf.Len() > 0 {
		if _, err := w.Write(lineBuf.Bytes()); err != nil {
			return false
		}
		lineBuf.Reset()
	}
	for _, chunk := range chunks {
		if len(chunk) > 0 {
			if _, err := w.Write(chunk); err != nil {
				return false
			}
		}
	}
	return true
}

func (r *Relay) relayStdin(clientIn io.Reader, serverIn io.WriteCloser) {
	defer func() { _ = serverIn.Close() }()
	readBuf := make([]byte, relayBufferSize)
	var lineBuf bytes.Buffer

	for !r.tracker.isPassthrough() {
		n, readErr := clientIn.Read(readBuf)
		if n > 0 {
			chunk := readBuf[:n]
			if r.tracker.isPassthrough() {
				if !flushStartupLineAndChunks(serverIn, &lineBuf, chunk) {
					return
				}
				if readErr != nil {
					return
				}
				break
			}
			switched := false
			for len(chunk) > 0 {
				if r.tracker.isPassthrough() {
					if !flushStartupLineAndChunks(serverIn, &lineBuf, chunk) {
						return
					}
					switched = true
					break
				}
				nlIdx := bytes.IndexByte(chunk, '\n')
				if nlIdx < 0 {
					effectiveLen := lineBuf.Len() + len(chunk)
					if chunk[len(chunk)-1] == '\r' {
						// Keep one trailing CR provisional in case LF starts the next read.
						effectiveLen--
					}
					if effectiveLen > r.maxStartupFrameBytes {
						if !r.tracker.markFailedUnlessPassthrough(frameLimitExceededMessage(r.maxStartupFrameBytes)) {
							r.abort()
							return
						}
						if !flushStartupLineAndChunks(serverIn, &lineBuf, chunk) {
							return
						}
						switched = true
						break
					}
					lineBuf.Write(chunk)
					chunk = nil
					break
				}
				part := chunk[:nlIdx+1]
				chunk = chunk[nlIdx+1:]
				contentLen := lineContentLen(part)
				if nlIdx == 0 && lineBuf.Len() > 0 && lineBuf.Bytes()[lineBuf.Len()-1] == '\r' {
					contentLen = -1
				}
				if lineBuf.Len()+contentLen > r.maxStartupFrameBytes {
					if !r.tracker.markFailedUnlessPassthrough(frameLimitExceededMessage(r.maxStartupFrameBytes)) {
						r.abort()
						return
					}
					if !flushStartupLineAndChunks(serverIn, &lineBuf, part, chunk) {
						return
					}
					switched = true
					break
				}
				lineBuf.Write(part)
				r.tracker.trackRequest(lineBuf.Bytes())
				if _, writeErr := serverIn.Write(lineBuf.Bytes()); writeErr != nil {
					return
				}
				lineBuf.Reset()
			}
			if switched {
				if readErr != nil {
					return
				}
				break
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if lineBuf.Len() > 0 {
					if lineBuf.Len() > r.maxStartupFrameBytes && !r.tracker.markFailedUnlessPassthrough(frameLimitExceededMessage(r.maxStartupFrameBytes)) {
						r.abort()
						return
					}
					if !r.tracker.isPassthrough() {
						r.tracker.trackRequest(lineBuf.Bytes())
					}
					_, _ = serverIn.Write(lineBuf.Bytes())
				}
				return
			}
			if !r.tracker.markFailedUnlessPassthrough(readErr.Error()) {
				r.abort()
			}
			return
		}
	}

	// Flush any buffered partial startup line if passthrough flipped between
	// reads, release startup buffers, and stream the rest of stdin verbatim.
	if lineBuf.Len() > 0 {
		if _, writeErr := serverIn.Write(lineBuf.Bytes()); writeErr != nil {
			return
		}
	}
	lineBuf = bytes.Buffer{}
	readBuf = nil
	_, _ = io.Copy(serverIn, clientIn)
}

func (r *Relay) relayStdout(serverOut io.Reader, clientOut io.Writer) {
	reader := bufio.NewReaderSize(serverOut, relayBufferSize)
	for !r.tracker.isPassthrough() {
		line, readErr := readBoundedLine(reader, r.maxStartupFrameBytes)
		if len(line) > 0 {
			var decision responseDecision
			if line[len(line)-1] == '\n' {
				decision = r.tracker.prepareResponse(line)
			}
			if _, writeErr := clientOut.Write(line); writeErr != nil {
				r.abort()
				return
			}
			r.tracker.commitResponse(decision)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				r.tracker.markFailedUnlessReady(readErr.Error())
				r.abort()
			}
			return
		}
	}

	// Readiness confirmed: stream remaining output verbatim with no frame-size limit.
	if _, copyErr := io.Copy(clientOut, reader); copyErr != nil {
		r.abort()
	}
}
