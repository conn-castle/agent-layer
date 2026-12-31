package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
)

const (
	// AgentCodex is the Codex dispatch target and caller marker value.
	AgentCodex = "codex"
	// AgentClaude is the Claude dispatch target and caller marker value.
	AgentClaude = "claude"
	// AgentAntigravity is the Antigravity dispatch target and caller marker value.
	AgentAntigravity = "antigravity"
	// AgentGrok is the Grok dispatch target and caller marker value.
	AgentGrok = "grok"
	// AgentMuse is the Muse Code dispatch target and caller marker value.
	AgentMuse = "muse"
	// AgentRandom is rejected by start: every conversation names its exact agent.
	AgentRandom = "random"
)

const (
	// ExitUsage is the stable dispatch usage/resolution failure exit code.
	ExitUsage = 64
	// ExitConfig is the stable dispatch configuration/state failure exit code.
	ExitConfig = 65
	// ExitUnavailable is the stable dispatch target-unavailable exit code.
	ExitUnavailable = 69
	// ExitTargetFailure is the stable dispatch target/adapter failure exit code.
	ExitTargetFailure = 70
	// ExitNested is the stable dispatch nested-call failure exit code.
	ExitNested = 75
	// ExitReservationNotFound means `start --reservation` named no reservation.
	// Nothing was launched.
	ExitReservationNotFound = 80
	// ExitReservationExpired means the reservation expired before it started.
	// It never launched, and it never will.
	ExitReservationExpired = 81
	// ExitReservationAlreadyStarted means the reservation already launched or
	// claimed its one start. Nothing new was launched.
	ExitReservationAlreadyStarted = 82
	// ExitReservationCancelled means the reservation was cancelled before it
	// started. It never launched, and it never will.
	ExitReservationCancelled = 83
	// ExitQuotaPartial means at least one quota reading succeeded and at least one did not.
	ExitQuotaPartial = 84
	// ExitQuotaNone means no valid quota reading was returned.
	ExitQuotaNone = 85
	// ExitReservationNeverStarted means continuation targeted a reserved
	// conversation whose first invocation never started. Nothing was launched.
	ExitReservationNeverStarted = 86
	// ExitContinuationAcceptanceUnknown means continuation targeted a
	// conversation with no recorded provider session ID and unknown provider
	// acceptance (including an interrupted reserved start).
	ExitContinuationAcceptanceUnknown = 87
	// ExitSigint is the stable dispatch SIGINT exit code.
	ExitSigint = 130
	// ExitSigterm is the stable dispatch SIGTERM exit code.
	ExitSigterm = 143
)

// ExitError carries a dispatch-owned exit category and the text the CLI
// wrapper writes to stderr, the MCP server returns, and failed run evidence
// records.
type ExitError struct {
	Code    int
	Message string
	Err     error
	// classifyOnly marks Err as a sentinel for errors.Is alone, so its text is
	// not appended to Message.
	classifyOnly bool
}

// Error returns the user-facing dispatch error text: Message followed by the
// wrapped cause, so a caller can act on the underlying failure. A cause that
// Message already contains is not repeated.
func (e *ExitError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		if e.Err != nil {
			return e.Err.Error()
		}
		return fmt.Sprintf("dispatch exit %d", e.Code)
	}
	if e.Err == nil || e.classifyOnly {
		return e.Message
	}
	cause := e.Err.Error()
	if cause == "" || strings.Contains(e.Message, cause) {
		return e.Message
	}
	return e.Message + ": " + cause
}

// Unwrap returns the wrapped lower-level error.
func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func exitError(code int, message string) *ExitError {
	return &ExitError{Code: code, Message: message}
}

func wrapExitError(code int, message string, err error) *ExitError {
	return &ExitError{Code: code, Message: message, Err: err}
}

// Keep secondary failures out of error classification, but include their
// text in the ExitError printed by the CLI.
func withSecondaryFailure(err error, message string, secondary error) error {
	if secondary == nil {
		return err
	}
	combined := fmt.Errorf("%w; %s: %v", err, message, secondary)
	if exit, ok := errors.AsType[*ExitError](err); ok {
		return wrapExitError(exit.Code, combined.Error(), err)
	}
	return combined
}

// FailureKindAuthRequired classifies a failed dispatch caused by missing,
// expired, or rejected provider authentication.
const FailureKindAuthRequired = "auth_required"

type failureKindError struct {
	kind string
	err  error
}

func (e *failureKindError) Error() string { return e.err.Error() }
func (e *failureKindError) Unwrap() error { return e.err }

func withFailureKind(err error, kind string) error {
	if err == nil || kind == "" {
		return err
	}
	return &failureKindError{kind: kind, err: err}
}

func failureKindFromError(err error) string {
	var tagged *failureKindError
	if errors.As(err, &tagged) {
		return tagged.kind
	}
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) && acpRPCErrorIsAuthRequired(rpcErr) {
		return FailureKindAuthRequired
	}
	return ""
}

// notFoundExitError reports a missing dispatch object with message alone while
// sentinel still classifies the failure for errors.Is.
func notFoundExitError(message string, sentinel error) *ExitError {
	return &ExitError{Code: ExitUsage, Message: message, Err: sentinel, classifyOnly: true}
}

// SessionMCPServer defines one stdio MCP server scoped to a single dispatched
// conversation. It is persisted on the conversation mapping so every subsequent
// continuation receives the identical server names and definitions.
type SessionMCPServer struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// runOptions carries one prepared invocation's target and override inputs
// between Start/Continue and the shared preparation helpers.
type runOptions struct {
	Root                      string
	WorkspaceRoot             string
	WorkDir                   string
	Sandbox                   string
	Model                     string
	ReasoningEffort           string
	Skill                     string
	Prompt                    string
	SessionMCPServers         []SessionMCPServer
	SessionSkills             *[]string
	RequireKnownSessionSkills bool
	Env                       []string
	LookPath                  func(string) (string, error)
	// VersionLookup reads the installed provider version. Production uses the
	// provider's --version output; tests may inject exact fixture evidence.
	VersionLookup func(path string, agent string) (string, error)
}

// StartOptions configures the first asynchronous invocation of a conversation.
type StartOptions struct {
	// Context cancels preparation. A sync already in progress finishes under
	// the project lock. Publication checks Context again before writing the
	// worker request. After that check, the worker can launch and run
	// independently of the caller. Nil disables caller cancellation.
	Context       context.Context
	Root          string
	WorkspaceRoot string
	WorkDir       string
	Agent         string
	// Sandbox selects the execution isolation mode ("host" default or "isolated").
	// Internal until CLI/options exposure lands in a follow-up PR.
	Sandbox         string
	Model           string
	ReasoningEffort string
	Role            string
	Skill           string
	// AllowedSkills restricts which configured repository skills load for this
	// conversation: nil loads all configured repo skills (default), a pointer to
	// an empty slice disables all repo skills, and a non-empty list allows only
	// those named skills. Persisted on the conversation across continuations.
	AllowedSkills *[]string
	// MaxDepth, when set, caps the maximum dispatch depth for this conversation
	// and its descendants. It can only tighten the repository dispatch.max_depth
	// or any inherited parent cap.
	MaxDepth   *int
	Prompt     string
	PromptFile string
	// MCPConfigs lists paths to JSON files defining session-scoped stdio MCP
	// servers (`{"mcpServers": {...}}`). CLI-only; persisted on the conversation.
	MCPConfigs []string
	// SessionMCPServers supplies already-parsed session-scoped stdio MCP servers
	// directly for programmatic callers and tests. Merged with MCPConfigs.
	SessionMCPServers []SessionMCPServer
	// Reservation, when set, launches an `al dispatch reserve` record (by
	// its returned conversation name) instead of creating a new conversation. A set
	// but empty selector names no reservation and launches nothing.
	Reservation   *string
	Stdout        io.Writer
	Stderr        io.Writer
	Env           []string
	LookPath      func(string) (string, error)
	VersionLookup func(path string, agent string) (string, error)
	launchWorker  workerLauncher
	// namePool replaces the default conversation name vocabulary in tests.
	namePool *dispatchNamePool
	// writeSessionSpec replaces the private session MCP definition write in tests.
	writeSessionSpec sessionSpecWriter
	// beforeProvider holds an optional credential barrier through publication.
	beforeProvider func(context.Context, string) (func(), error)
}

// ReserveOptions configures one reservation of a not-yet-started conversation
// or of the next continuation invocation of an existing conversation.
type ReserveOptions struct {
	Root string
	// ContinueHandle, when set, reserves the next continuation invocation of an
	// existing conversation instead of allocating a new conversation. A set but
	// empty handle fails without creating anything.
	ContinueHandle *string
	Stdout         io.Writer
	Env            []string
}

// ContinueOptions configures one asynchronous continuation of a conversation.
type ContinueOptions struct {
	// Context cancels preparation and guards publication; see StartOptions.Context.
	Context       context.Context
	Root          string
	WorkspaceRoot string
	WorkDir       string
	Handle        string
	// Sandbox optionally asserts the conversation's execution isolation mode.
	Sandbox string
	// Reservation, when set, launches an `al dispatch reserve --continue`
	// record (by its returned invocation ID) instead of creating a new
	// continuation. A set but empty selector names no reservation and launches
	// nothing.
	Reservation    *string
	Prompt         string
	PromptFile     string
	Stdout         io.Writer
	Stderr         io.Writer
	Env            []string
	LookPath       func(string) (string, error)
	VersionLookup  func(path string, agent string) (string, error)
	launchWorker   workerLauncher
	beforeProvider func(context.Context, string) (func(), error)
}

// Result is the provider-agnostic public response shared by every Agent
// Dispatch surface. The CLI encodes it as one JSON line on stdout; the MCP
// tools return the same typed struct directly, so both surfaces report
// identical handles, invocation IDs, states, result paths, and failure text.
type Result struct {
	ForkedFrom *ForkOrigin `json:"forked_from,omitempty"`

	Handle                 string     `json:"handle"`
	InvocationID           string     `json:"invocation_id,omitempty"`
	State                  string     `json:"state"`
	ResultPath             string     `json:"result_path,omitempty"`
	Error                  string     `json:"error,omitempty"`
	FailureKind            string     `json:"failure_kind,omitempty"`
	LastActivityAt         *time.Time `json:"last_activity_at,omitempty"`
	LastOutputAt           *time.Time `json:"last_output_at,omitempty"`
	TerminationConfirmed   bool       `json:"termination_confirmed"`
	TerminationConfirmedAt *time.Time `json:"termination_confirmed_at,omitempty"`
	ConditionMet           *bool      `json:"condition_met,omitempty"`
	ReservationExpiresAt   *time.Time `json:"reservation_expires_at,omitempty"`
	Usage                  *Usage     `json:"usage,omitempty"`

	PromptDelivery            string `json:"prompt_delivery"`
	ResumableSessionConfirmed bool   `json:"resumable_session_confirmed"`
}

const (
	waitConditionTerminal                 = "terminal"
	waitConditionTerminationConfirmed     = "termination_confirmed"
	launchProtocolIntentBeforeStart       = "intent-before-start"
	terminationObservationUncertainLaunch = "launch_intent_without_provider_identity"
	terminationObservationIncompleteID    = "process_identity_incomplete"
	terminationObservationGroupLive       = "process_group_live"
	terminationObservationProviderLive    = "provider_process_not_proven_dead"
	terminationObservationContainerLive   = "isolated_container_not_proven_removed"
	terminationObservationUnconfirmed     = "termination_not_established"
	terminationProofGroupDead             = "process_group_dead"
	terminationProofGroupReused           = "process_group_reused"
	terminationProofPrelaunchNoIntent     = "prelaunch_no_intent"
	terminalReasonCancelledByCaller       = dispatchcontract.TerminalReasonCancelledByCaller
	artifactFinalAnswer                   = "final_answer"
	artifactEvents                        = "events"
)

// WaitRequest identifies one existing dispatch invocation, by handle or
// invocation ID, to await without changing provider work or execution state.
type WaitRequest struct {
	Context context.Context
	Root    string
	// ID is a single positional selector: a conversation handle or invocation UUID.
	ID           string
	Handle       string
	InvocationID string
	// Condition selects the wait target. Empty and "terminal" wait for a
	// terminal outcome. "termination_confirmed" waits for durable termination proof.
	Condition string
	Stdout    io.Writer
	Timeout   time.Duration
	// PollInterval sets how often this request re-reads run state. The CLI
	// leaves it zero and keeps the responsive default; a long MCP wait sets a
	// coarser interval so a 30-minute block does not spend the whole time
	// re-reading run records.
	PollInterval time.Duration
}

// InspectRequest identifies one invocation for a prompt, non-blocking observation.
type InspectRequest struct {
	Root         string
	ID           string
	Handle       string
	InvocationID string
	Stdout       io.Writer
}

// OutputRequest retrieves bounded final-answer or event text for one invocation.
type OutputRequest struct {
	Root         string
	ID           string
	Handle       string
	InvocationID string
	Artifact     string
	// Offset is a byte cursor returned as next_offset. Tail selects the last page.
	Offset int64
	Tail   bool
	Stdout io.Writer
}

// CancelRequest identifies one active invocation by handle or invocation UUID.
type CancelRequest struct {
	Root         string
	ID           string
	Handle       string
	InvocationID string
	Stdout       io.Writer
	Env          []string
}

// OptionsRequest configures an Agent Dispatch options response.
type OptionsRequest struct {
	// Lookup callbacks may be invoked concurrently across providers.
	Context       context.Context
	Root          string
	WorkspaceRoot string
	Env           []string
	Stdout        io.Writer
	LookPath      func(string) (string, error)
	VersionLookup func(path string, agent string) (string, error)
	// NoLiveModels skips live model discovery; availability is still checked.
	NoLiveModels bool
	// Cleanup permits prompt catalog responses in a long-lived owner, which
	// must join cleanup before shutdown or another authenticated operation.
	Cleanup *agentoptions.DiscoveryCleanup
	// fromMCP omits CLI-only options and the Docker probe.
	fromMCP bool
}

// CommandFactory creates a command for a target adapter.
type CommandFactory func(name string, args ...string) *exec.Cmd
