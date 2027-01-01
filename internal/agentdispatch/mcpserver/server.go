// Package mcpserver serves Agent Dispatch as MCP tools over stdio. It sits above
// agentdispatch, which owns dispatch state, workers and provider runners.
package mcpserver

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

// MCP tool names. They are the canonical agent-facing Agent Dispatch surface
// and are deliberately terse: every enabled caller carries all of their schemas in
// its always-present context.
const (
	ToolOptions  = "dispatch_options"
	ToolStart    = "dispatch_start"
	ToolWait     = "dispatch_wait"
	ToolContinue = "dispatch_continue"
	ToolFork     = "dispatch_fork"
	ToolSteer    = "dispatch_steer"
	ToolCancel   = "dispatch_cancel"
	ToolInspect  = "dispatch_inspect"
	ToolOutput   = "dispatch_output"
)

// mcpServerName identifies this server to MCP clients.
const mcpServerName = "agent-layer"

// mcpProgressInterval is how often a long wait relays a progress notification
// to clients that supplied a progress token.
const mcpProgressInterval = 30 * time.Second

// mcpWaitPollInterval is coarser than the CLI default because an MCP wait can
// last many minutes.
const mcpWaitPollInterval = time.Second

// Options configures one Agent Dispatch MCP stdio server.
type Options struct {
	// Root is the Agent Layer configuration root.
	Root string
	// WorkspaceRoot is the active workspace root (linked worktree root when
	// invoked in a linked worktree, or Root in an ordinary checkout).
	WorkspaceRoot string
	// WorkDir is the caller's working directory, which differs from Root when a
	// linked worktree uses an ancestor checkout's configuration.
	WorkDir string
	// Version is reported to clients during initialization.
	Version string
	// Env is the process environment used for dispatch depth and benchmark
	// policy discovery. Nil reads os.Environ.
	Env []string
	// Set only by the process owner, which joins cleanup before server exit.
	discoveryCleanup *agentoptions.DiscoveryCleanup
}

// dispatchToolServer holds the resolved per-process configuration shared by
// every tool handler.
type dispatchToolServer struct {
	root             string
	workspaceRoot    string
	version          string
	sha256           string
	workDir          string
	env              []string
	waitTimeout      time.Duration
	toolTimeout      time.Duration
	progressInterval time.Duration
	discoveryOnce    sync.Once
	discoveryGate    chan struct{}
	discoveryCleanup *agentoptions.DiscoveryCleanup
	// start is the release selection at server start; freshness compares it.
	start       releaseSelection
	development developmentSelection
	snapshot    bool
}

// optionsInput is the (empty) input of dispatch_options.
type optionsInput struct{}

// startInput mirrors the CLI's `al dispatch start` selection flags. Exactly one
// prompt source is required, matching the CLI contract.
type startInput struct {
	Agent           string    `json:"agent"`
	Model           string    `json:"model,omitempty"`
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	Role            string    `json:"role,omitempty"`
	Skill           string    `json:"skill,omitempty"`
	AllowedSkills   *[]string `json:"allowed_skills,omitempty"`
	MaxDepth        *int      `json:"max_depth,omitempty"`
	Prompt          string    `json:"prompt,omitempty"`
	PromptFile      string    `json:"prompt_file,omitempty"`
}

// continueInput mirrors the CLI's `al dispatch continue` inputs.
type continueInput struct {
	Handle     string `json:"handle"`
	Prompt     string `json:"prompt,omitempty"`
	PromptFile string `json:"prompt_file,omitempty"`
}

// forkInput selects a completed boundary in the source conversation.
type forkInput struct {
	Handle           string  `json:"handle"`
	FromInvocationID *string `json:"from_invocation_id,omitempty"`
	Prompt           string  `json:"prompt,omitempty"`
	PromptFile       string  `json:"prompt_file,omitempty"`
}

// steerInput selects one running invocation and the prompt to give it.
type steerInput struct {
	Handle       string `json:"handle,omitempty"`
	InvocationID string `json:"invocation_id,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
	PromptFile   string `json:"prompt_file,omitempty"`
}

// selectorInput identifies one invocation by exactly one of handle or invocation_id.
type selectorInput struct {
	Handle       string `json:"handle,omitempty"`
	InvocationID string `json:"invocation_id,omitempty"`
}

// waitInput waits for one invocation. Condition applies only to wait.
type waitInput struct {
	Handle       string `json:"handle,omitempty"`
	InvocationID string `json:"invocation_id,omitempty"`
	Condition    string `json:"condition,omitempty"`
}

// outputInput retrieves bounded artifact content for one invocation.
type outputInput struct {
	Handle       string `json:"handle,omitempty"`
	InvocationID string `json:"invocation_id,omitempty"`
	Artifact     string `json:"artifact"`
	Offset       int64  `json:"offset,omitempty"`
	Tail         bool   `json:"tail,omitempty"`
}

// Run serves the Agent Dispatch tools over stdio until the client
// disconnects or ctx is cancelled. Only the SDK writes to stdout.
func Run(ctx context.Context, opts Options) error {
	stop := suppressMCPSIGPIPE()
	defer stop()
	return runMCPServer(ctx, opts, os.Stdin, os.Stdout, os.Stderr)
}

func newDispatchMCPServer(opts Options) (*mcp.Server, error) {
	tools, err := newDispatchToolServer(opts)
	if err != nil {
		return nil, err
	}
	server := mcp.NewServer(&mcp.Implementation{Name: mcpServerName, Version: opts.Version}, nil)
	if err := tools.register(server); err != nil {
		return nil, err
	}
	return server, nil
}

// newDispatchToolServer resolves the configuration every tool handler shares.
// It fails before any tool is served when the project config, benchmark policy,
// or root cannot be resolved.
func newDispatchToolServer(opts Options) (*dispatchToolServer, error) {
	env := opts.Env
	if env == nil {
		env = os.Environ()
	}
	project, err := agentdispatch.LoadServerProject(opts.Root, opts.WorkspaceRoot, env)
	if err != nil {
		return nil, err
	}
	root, workspaceRoot := opts.Root, project.EffectiveWorkspaceRoot()
	// Capture before discovery can overlap image replacement on platforms without procfs.
	executable, sha256 := agentdispatch.ExecutableIdentity()
	tools := &dispatchToolServer{
		root:          root,
		workspaceRoot: workspaceRoot,
		// MCP initialization includes display metadata; CLI selection uses the version alone.
		version:          strings.SplitN(opts.Version, " ", 2)[0],
		sha256:           sha256,
		workDir:          opts.WorkDir,
		env:              env,
		waitTimeout:      config.DispatchMCPWaitTimeout(project.Config),
		toolTimeout:      config.DispatchMCPToolTimeout(project.Config),
		progressInterval: mcpProgressInterval,
		snapshot:         versiondispatch.RunningFromImageCache(),
		discoveryCleanup: opts.discoveryCleanup,
	}
	if tools.workDir == "" {
		tools.workDir = workspaceRoot
	}
	tools.start = selectReleaseForRoots(root, workspaceRoot, tools.version)
	tools.development = tools.selectDevelopment(executable)
	return tools, nil
}

func (s *dispatchToolServer) register(server *mcp.Server) error {
	catalog, err := loadMCPToolDescriptions()
	if err != nil {
		return err
	}
	wait := catalog.Tools[ToolWait]
	wait.Description = renderMCPToolDescription(wait.Description, int(s.waitTimeout/time.Minute))
	if err := addDispatchTool(server, s.toolTimeout, ToolOptions, catalog.Tools[ToolOptions], readOnlyToolAnnotations(), s.handleOptions); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolStart, catalog.Tools[ToolStart], destructiveToolAnnotations(), s.handleStart); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolWait, wait, readOnlyToolAnnotations(), s.handleWait); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolContinue, catalog.Tools[ToolContinue], destructiveToolAnnotations(), s.handleContinue); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolFork, catalog.Tools[ToolFork], destructiveToolAnnotations(), s.handleFork); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolSteer, catalog.Tools[ToolSteer], destructiveToolAnnotations(), s.handleSteer); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolCancel, catalog.Tools[ToolCancel], destructiveToolAnnotations(), s.handleCancel); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolInspect, catalog.Tools[ToolInspect], readOnlyToolAnnotations(), s.handleInspect); err != nil {
		return err
	}
	if err := addDispatchTool(server, s.toolTimeout, ToolOutput, catalog.Tools[ToolOutput], readOnlyToolAnnotations(), s.handleOutput); err != nil {
		return err
	}
	return nil
}

func addDispatchTool[In, Out any](server *mcp.Server, timeout time.Duration, name string, tool mcpToolDescription, annotations *mcp.ToolAnnotations, handler mcp.ToolHandlerFor[In, Out]) error {
	schema, err := mcpInputSchema[In](name, tool)
	if err != nil {
		return err
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        name,
		Description: tool.Description,
		InputSchema: schema,
		Annotations: annotations,
	}, withoutPublishedOutputSchema(guard(timeout, handler)))
	return nil
}

func readOnlyToolAnnotations() *mcp.ToolAnnotations {
	openWorld := true
	return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld}
}

func destructiveToolAnnotations() *mcp.ToolAnnotations {
	destructive, openWorld := true, true
	return &mcp.ToolAnnotations{DestructiveHint: &destructive, OpenWorldHint: &openWorld}
}

// withoutPublishedOutputSchema preserves typed handlers and structured results
// while using the SDK's `any` output escape hatch to omit the optional schema
// from every caller's permanently loaded tool definitions.
func withoutPublishedOutputSchema[In, Out any](handler mcp.ToolHandlerFor[In, Out]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, request *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		result, output, err := handler(ctx, request, input)
		if err != nil {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			}, map[string]int{"exit_code": dispatchcontract.ExitCode(err)}, nil
		}
		return result, output, nil
	}
}

// guard applies the configured hard timeout to one handler. Every client gets
// this bound, including clients with no per-server tool timeout of their own,
// so a wedged handler always releases the caller.
func guard[In, Out any](timeout time.Duration, handler mcp.ToolHandlerFor[In, Out]) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, request *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		type response struct {
			result *mcp.CallToolResult
			output Out
			err    error
		}
		completed := make(chan response, 1)
		go func() {
			if err := ctx.Err(); err != nil {
				completed <- response{err: err}
				return
			}
			result, output, err := handler(ctx, request, input)
			completed <- response{result: result, output: output, err: err}
		}()
		select {
		case response := <-completed:
			return response.result, response.output, response.err
		case <-ctx.Done():
			var zero Out
			return nil, zero, ctx.Err()
		}
	}
}

func (s *dispatchToolServer) handleOptions(ctx context.Context, _ *mcp.CallToolRequest, _ optionsInput) (*mcp.CallToolResult, *agentdispatch.OptionsResponse, error) {
	if err := s.checkFreshness(); err != nil {
		return nil, nil, err
	}
	release, err := s.acquireDiscovery(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	options, err := agentdispatch.BuildOptions(agentdispatch.OptionsRequest{
		Context: ctx, Root: s.root, WorkspaceRoot: s.workspaceRoot,
		Env: s.env, Cleanup: s.discoveryCleanup, OmitCLIOnly: true,
	})
	if err != nil {
		return nil, nil, err
	}
	options.Server = s.serverCode()
	return nil, options, nil
}

func (s *dispatchToolServer) handleStart(ctx context.Context, _ *mcp.CallToolRequest, input startInput) (*mcp.CallToolResult, *agentdispatch.Result, error) {
	if err := s.checkProviderWork(); err != nil {
		return nil, nil, err
	}
	result, err := agentdispatch.StartConversation(agentdispatch.StartOptions{
		Context: ctx, Root: s.root, WorkspaceRoot: s.workspaceRoot,
		WorkDir: s.workDir, Agent: strings.TrimSpace(input.Agent),
		Model: strings.TrimSpace(input.Model), ReasoningEffort: strings.TrimSpace(input.ReasoningEffort),
		Role: strings.TrimSpace(input.Role), Skill: strings.TrimSpace(input.Skill),
		AllowedSkills: input.AllowedSkills, MaxDepth: input.MaxDepth, Prompt: input.Prompt, PromptFile: input.PromptFile,
		Stderr: io.Discard, Env: s.env,
		BeforeProvider: s.acquireProvider,
	})
	return nil, result, err
}

func (s *dispatchToolServer) handleWait(ctx context.Context, request *mcp.CallToolRequest, input waitInput) (*mcp.CallToolResult, *agentdispatch.Result, error) {
	stop := relayProgress(ctx, request, s.progressInterval)
	defer stop()
	result, err := agentdispatch.WaitInvocation(agentdispatch.WaitRequest{
		Context: ctx, Root: s.root, Handle: strings.TrimSpace(input.Handle),
		InvocationID: strings.TrimSpace(input.InvocationID), Condition: strings.TrimSpace(input.Condition),
		Timeout: s.waitTimeout, PollInterval: mcpWaitPollInterval,
	})
	return nil, result, err
}

func (s *dispatchToolServer) handleFork(ctx context.Context, _ *mcp.CallToolRequest, input forkInput) (*mcp.CallToolResult, *agentdispatch.Result, error) {
	if err := s.checkProviderWork(); err != nil {
		return nil, nil, err
	}
	result, err := agentdispatch.ForkConversation(agentdispatch.ForkOptions{
		Context: ctx, Root: s.root, Handle: input.Handle, FromInvocationID: input.FromInvocationID,
		Prompt: input.Prompt, PromptFile: input.PromptFile, Stderr: io.Discard, Env: s.env,
		BeforeProvider: s.acquireProvider,
	})
	return nil, result, err
}

func (s *dispatchToolServer) handleContinue(ctx context.Context, _ *mcp.CallToolRequest, input continueInput) (*mcp.CallToolResult, *agentdispatch.Result, error) {
	if err := s.checkProviderWork(); err != nil {
		return nil, nil, err
	}
	result, err := agentdispatch.ContinueConversation(agentdispatch.ContinueOptions{
		Context: ctx, Root: s.root, WorkspaceRoot: s.workspaceRoot,
		WorkDir: s.workDir, Handle: strings.TrimSpace(input.Handle),
		Prompt: input.Prompt, PromptFile: input.PromptFile,
		Stderr: io.Discard, Env: s.env,
		BeforeProvider: s.acquireProvider,
	})
	return nil, result, err
}

func (s *dispatchToolServer) handleSteer(ctx context.Context, _ *mcp.CallToolRequest, input steerInput) (*mcp.CallToolResult, *agentdispatch.SteerResult, error) {
	if err := s.checkProviderWork(); err != nil {
		return nil, nil, err
	}
	result, err := agentdispatch.SteerInvocation(agentdispatch.SteerOptions{
		InvocationID: strings.TrimSpace(input.InvocationID),
		ContinueOptions: agentdispatch.ContinueOptions{
			Context: ctx, Root: s.root, WorkspaceRoot: s.workspaceRoot,
			WorkDir: s.workDir, Handle: strings.TrimSpace(input.Handle),
			Prompt: input.Prompt, PromptFile: input.PromptFile,
			Stderr: io.Discard, Env: s.env,
			BeforeProvider: s.acquireProvider,
		},
	})
	return nil, result, err
}

func (s *dispatchToolServer) acquireProvider(ctx context.Context, agent string) (func(), error) {
	if agent != agentdispatch.AgentClaude {
		return func() {}, ctx.Err()
	}
	return s.acquireDiscovery(ctx)
}

// Hold the gate through discovery or Claude launch, so another probe cannot
// register between waiting for credential persistence and starting Claude.
func (s *dispatchToolServer) acquireDiscovery(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.discoveryOnce.Do(func() { s.discoveryGate = make(chan struct{}, 1) })
	select {
	case s.discoveryGate <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for Claude model discovery shutdown: %w", ctx.Err())
	}
	release := func() { <-s.discoveryGate }
	if s.discoveryCleanup != nil {
		if err := s.discoveryCleanup.Wait(ctx); err != nil {
			release()
			return nil, fmt.Errorf("wait for Claude model discovery shutdown: %w", err)
		}
	} else if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (s *dispatchToolServer) handleCancel(_ context.Context, _ *mcp.CallToolRequest, input selectorInput) (*mcp.CallToolResult, *agentdispatch.Result, error) {
	result, err := agentdispatch.CancelInvocation(agentdispatch.CancelRequest{
		Root: s.root, Handle: strings.TrimSpace(input.Handle),
		InvocationID: strings.TrimSpace(input.InvocationID), Env: s.env,
	})
	return nil, result, err
}

func (s *dispatchToolServer) handleInspect(_ context.Context, _ *mcp.CallToolRequest, input selectorInput) (*mcp.CallToolResult, *agentdispatch.InspectResult, error) {
	result, err := agentdispatch.InspectInvocation(agentdispatch.InspectRequest{
		Root: s.root, Handle: strings.TrimSpace(input.Handle),
		InvocationID: strings.TrimSpace(input.InvocationID),
	})
	return nil, result, err
}

func (s *dispatchToolServer) handleOutput(_ context.Context, _ *mcp.CallToolRequest, input outputInput) (*mcp.CallToolResult, *agentdispatch.OutputResult, error) {
	result, err := agentdispatch.OutputInvocation(agentdispatch.OutputRequest{
		Root: s.root, Handle: strings.TrimSpace(input.Handle),
		InvocationID: strings.TrimSpace(input.InvocationID), Artifact: strings.TrimSpace(input.Artifact),
		Offset: input.Offset, Tail: input.Tail,
	})
	return nil, result, err
}

// relayProgress emits standards-based progress notifications while a long wait
// blocks, but only when the client supplied a progress token. It returns a stop
// function that must be called before the handler returns.
func relayProgress(ctx context.Context, request *mcp.CallToolRequest, interval time.Duration) func() {
	if request == nil || request.Session == nil || request.Params == nil || interval <= 0 {
		return func() {}
	}
	token := request.Params.GetProgressToken()
	if token == nil {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		started := time.Now()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				elapsed := now.Sub(started)
				// Progress notifications are best effort: a client that stopped
				// listening must not fail an otherwise healthy wait.
				_ = request.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: token,
					Progress:      elapsed.Seconds(),
					Message:       fmt.Sprintf("dispatch still running after %s", elapsed.Round(time.Second)),
				})
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}
