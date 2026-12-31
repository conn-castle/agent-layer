package main

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// startMCPDiscoveryReporter prints progress events from MCP discovery and returns a reporter + stop function.
// serverIDs is the ordered list of enabled MCP server IDs; returns a nil reporter when none are enabled.
func startMCPDiscoveryReporter(serverIDs []string, useSpinner bool, out io.Writer) (warnings.MCPDiscoveryStatusFunc, func()) {
	_, _ = fmt.Fprintf(out, messages.DoctorMCPCheckStartFmt, len(serverIDs))
	if len(serverIDs) == 0 {
		_, _ = fmt.Fprintln(out, messages.DoctorMCPCheckDone)
		return nil, func() {}
	}

	_, _ = fmt.Fprintln(out)
	reporter := newMCPDiscoveryReporter(serverIDs, useSpinner, out)
	reporter.start()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			reporter.stop()
			_, _ = fmt.Fprintln(out, messages.DoctorMCPCheckDone)
		})
	}

	return reporter.report, stop
}

// mcpDiscoveryReporter serializes and renders MCP discovery progress updates.
type mcpDiscoveryReporter struct {
	out           io.Writer
	mu            sync.RWMutex
	ids           []string
	useSpinner    bool
	events        chan warnings.MCPDiscoveryEvent
	stopCh        chan struct{}
	doneCh        chan struct{}
	statuses      map[string]warnings.MCPDiscoveryStatus
	errors        map[string]error
	spinnerFrames []string
	spinnerIndex  int
	rendered      bool
}

// newMCPDiscoveryReporter constructs a progress reporter for MCP discovery output.
func newMCPDiscoveryReporter(serverIDs []string, useSpinner bool, out io.Writer) *mcpDiscoveryReporter {
	ids := append([]string(nil), serverIDs...)
	return &mcpDiscoveryReporter{
		out:           out,
		ids:           ids,
		useSpinner:    useSpinner,
		events:        make(chan warnings.MCPDiscoveryEvent, len(ids)*2),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
		statuses:      make(map[string]warnings.MCPDiscoveryStatus, len(ids)),
		errors:        make(map[string]error, len(ids)),
		spinnerFrames: []string{"|", "/", "-", "\\"},
	}
}

func (r *mcpDiscoveryReporter) start() {
	if r.useSpinner {
		r.render(false)
	} else {
		for _, id := range r.ids {
			_, _ = fmt.Fprintln(r.out, r.formatLine(id))
		}
	}

	go r.run()
}

func (r *mcpDiscoveryReporter) report(event warnings.MCPDiscoveryEvent) {
	select {
	case <-r.doneCh:
		return
	default:
	}

	select {
	case r.events <- event:
	case <-r.doneCh:
	}
}

func (r *mcpDiscoveryReporter) stop() {
	close(r.stopCh)
	<-r.doneCh
}

func (r *mcpDiscoveryReporter) run() {
	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if r.useSpinner {
		ticker = time.NewTicker(120 * time.Millisecond)
		tickCh = ticker.C
	}
	if ticker != nil {
		defer ticker.Stop()
	}

	for {
		select {
		case event := <-r.events:
			r.applyEvent(event)
			if r.useSpinner {
				r.render(true)
				continue
			}
			if event.Status != warnings.MCPDiscoveryStatusStart {
				_, _ = fmt.Fprintln(r.out, formatMCPDiscoveryEvent(event))
			}
		case <-tickCh:
			r.advanceSpinner()
			r.render(true)
		case <-r.stopCh:
			r.drainEvents()
			r.finalizePending()
			if r.useSpinner {
				r.render(true)
			}
			close(r.doneCh)
			return
		}
	}
}

func (r *mcpDiscoveryReporter) applyEvent(event warnings.MCPDiscoveryEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statuses[event.ServerID] = event.Status
	if event.Err != nil {
		r.errors[event.ServerID] = event.Err
	} else {
		delete(r.errors, event.ServerID)
	}
}

func (r *mcpDiscoveryReporter) drainEvents() {
	for {
		select {
		case event := <-r.events:
			r.applyEvent(event)
			if !r.useSpinner && event.Status != warnings.MCPDiscoveryStatusStart {
				_, _ = fmt.Fprintln(r.out, formatMCPDiscoveryEvent(event))
			}
		default:
			return
		}
	}
}

func (r *mcpDiscoveryReporter) finalizePending() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.ids {
		status, ok := r.statuses[id]
		if !ok || status == warnings.MCPDiscoveryStatusStart {
			r.statuses[id] = warnings.MCPDiscoveryStatusDone
		}
	}
}

func (r *mcpDiscoveryReporter) advanceSpinner() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spinnerIndex = (r.spinnerIndex + 1) % len(r.spinnerFrames)
}

func (r *mcpDiscoveryReporter) render(moveCursor bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.useSpinner || len(r.ids) == 0 {
		return
	}
	if r.rendered && moveCursor {
		_, _ = fmt.Fprintf(r.out, "\x1b[%dA", len(r.ids))
	}
	for _, id := range r.ids {
		_, _ = fmt.Fprint(r.out, "\r\x1b[2K")
		_, _ = fmt.Fprintln(r.out, r.formatLineLocked(id))
	}
	r.rendered = true
}

func (r *mcpDiscoveryReporter) formatLine(serverID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.formatLineLocked(serverID)
}

func (r *mcpDiscoveryReporter) formatLineLocked(serverID string) string {
	status := r.statusForLocked(serverID)
	if status == warnings.MCPDiscoveryStatusStart && r.useSpinner {
		return fmt.Sprintf("  - %s: %s working", serverID, r.spinnerFrames[r.spinnerIndex])
	}
	return formatMCPDiscoveryEvent(warnings.MCPDiscoveryEvent{ServerID: serverID, Status: status, Err: r.errors[serverID]})
}

func (r *mcpDiscoveryReporter) statusForLocked(serverID string) warnings.MCPDiscoveryStatus {
	if status, ok := r.statuses[serverID]; ok {
		return status
	}
	return warnings.MCPDiscoveryStatusStart
}

// formatMCPDiscoveryEvent renders a discovery event as a human-readable string.
func formatMCPDiscoveryEvent(event warnings.MCPDiscoveryEvent) string {
	switch event.Status {
	case warnings.MCPDiscoveryStatusStart:
		return fmt.Sprintf("  - %s: starting", event.ServerID)
	case warnings.MCPDiscoveryStatusDone:
		return fmt.Sprintf("  - %s: done", event.ServerID)
	case warnings.MCPDiscoveryStatusAuthNotValidated:
		return fmt.Sprintf("  - %s: %s", event.ServerID, messages.WarningsMCPOAuthNotValidated)
	case warnings.MCPDiscoveryStatusError:
		if event.Err != nil {
			return fmt.Sprintf("  - %s: error (%v)", event.ServerID, event.Err)
		}
		return fmt.Sprintf("  - %s: error", event.ServerID)
	default:
		return fmt.Sprintf("  - %s: %s", event.ServerID, event.Status)
	}
}
