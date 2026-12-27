package agentdispatch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedsession"
	"github.com/conn-castle/agent-layer/internal/version"
)

// ForkOptions only accepts a source, optional sandbox assertion, and a prompt.
// The source owns all settings.
type ForkOptions struct {
	Context            context.Context
	Root, Handle       string
	Sandbox            string
	FromInvocationID   *string
	Prompt, PromptFile string
	Stdout, Stderr     io.Writer
	Env                []string
	beforeProvider     func(context.Context, string) (func(), error)
	launchWorker       workerLauncher
}

// ForkOrigin identifies the source independently of the caller and the
// previous invocation of the child's own conversation.
type ForkOrigin struct {
	Handle       string `json:"handle"`
	InvocationID string `json:"invocation_id"`
}

type forkSource struct {
	ForkOrigin
	SessionID  string `json:"provider_session_id"`
	Checkpoint string `json:"checkpoint"`
}

// Keep optional fork evidence beside the invocation. Older MCP servers
// strictly decode both dispatch.json and the shared conversation mapping.
const forkCheckpointFile = "fork-checkpoint.json"

type forkCheckpoint struct {
	Boundary string `json:"boundary"`
	WorkDir  string `json:"work_dir"`
}

// Fork pins the source under its mapping lock. The worker needs only the
// resolved native boundary, even if the source advances or expires.
func Fork(opts ForkOptions) error {
	return forkConversation(opts, cliPublisher(opts.Stdout))
}

func forkConversation(opts ForkOptions, publish publishResult) error {
	_, env, depth, err := dispatchRuntimeInputs(opts.Stderr, opts.Env)
	if err != nil {
		return err
	}
	if err := checkDispatchStateAllowed(opts.Root, depth); err != nil {
		return err
	}
	handle := strings.TrimSpace(opts.Handle)
	if !validDispatchName(handle) {
		return exitError(ExitUsage, "dispatch fork requires a valid conversation handle")
	}
	if _, err := normalizeSandbox(opts.Sandbox); err != nil {
		return err
	}
	var parent Session
	var record RunRecord
	var cut forkCheckpoint
	err = withSessionLock(opts.Root, handle, func() error {
		var err error
		parent, err = loadSession(opts.Root, handle)
		if err != nil {
			return err
		}
		if err := checkDispatchStateAllowed(opts.Root, depth, parent.MaxDepth); err != nil {
			return err
		}
		if err := validateSandboxAssertion(opts.Sandbox, parent, "forked"); err != nil {
			return err
		}
		if capability := isolatedCapabilities(parent.Agent).Fork; parent.Sandbox == SandboxIsolated && !capability.Supported {
			return exitError(ExitUnavailable, capability.Reason)
		}
		if parent.State != sessionStateDurable || parent.ProviderSessionID == "" {
			return exitError(ExitUnavailable, "fork requires a durable provider session with a completed invocation")
		}
		record, err = resolveForkRecord(opts.Root, parent, opts.FromInvocationID)
		if err != nil {
			return err
		}
		path := filepath.Join(filepathForRun(opts.Root, record.ID), forkCheckpointFile)
		if err := readJSON(path, &cut); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return wrapExitError(ExitConfig, "read dispatch fork checkpoint", err)
		}
		if record.NotResumable || cut.Boundary == "" || cut.WorkDir == "" {
			return exitError(ExitUnavailable, fmt.Sprintf("invocation %s has no confirmed fork checkpoint; complete another turn or pin an earlier completion with --from-invocation (MCP from_invocation_id)", record.ID))
		}
		return hydrateSessionMCPServers(opts.Root, &parent)
	})
	if err != nil {
		return err
	}
	start := StartOptions{
		Context: opts.Context, Root: opts.Root, WorkspaceRoot: parent.OriginWorkspaceRoot, WorkDir: cut.WorkDir,
		Agent: parent.Agent, Sandbox: parent.Sandbox, Model: record.Model, ReasoningEffort: record.ReasoningEffort,
		AllowedSkills: parent.SessionSkills, SessionMCPServers: parent.SessionMCPServers,
		Prompt: opts.Prompt, PromptFile: opts.PromptFile, Stderr: opts.Stderr, Env: env,
		beforeProvider: opts.beforeProvider, launchWorker: opts.launchWorker,
	}
	if parent.MaxDepth > 0 {
		start.MaxDepth = &parent.MaxDepth
	}
	return startConversation(start, &forkSource{
		ForkOrigin: ForkOrigin{Handle: handle, InvocationID: record.ID},
		SessionID:  record.ProviderSessionID, Checkpoint: cut.Boundary,
	}, publish)
}

func resolveForkRecord(root string, s Session, from *string) (RunRecord, error) {
	id := s.RunID
	if from != nil {
		id = strings.TrimSpace(*from)
		if parseUUID(id) != nil {
			return RunRecord{}, exitError(ExitUsage, "from_invocation_id must be a completed invocation UUID")
		}
	}
	seen := make(map[string]bool)
	for id != "" && !seen[id] {
		seen[id] = true
		r, err := loadRunRecord(root, id)
		if err != nil {
			return RunRecord{}, err
		}
		if r.Name != s.Name || r.Agent != s.Agent || r.Sandbox != s.Sandbox || r.ProviderSessionID != s.ProviderSessionID {
			return RunRecord{}, exitError(ExitUnavailable, "fork source does not match the requested conversation and provider session")
		}
		// An implicit fork uses the latest termination-confirmed completion.
		// A pinned invocation is never replaced.
		if from == nil && r.PreviousRunID != "" && (r.State != dispatchStateCompleted || !r.TerminationConfirmed) {
			id = r.PreviousRunID
			continue
		}
		if r.State != dispatchStateCompleted {
			break
		}
		if !r.TerminationConfirmed {
			return RunRecord{}, exitError(ExitUnavailable, fmt.Sprintf("wait for termination confirmation of invocation %s before forking", r.ID))
		}
		return r, nil
	}
	return RunRecord{}, exitError(ExitUnavailable, "fork requires a completed source invocation")
}

// These are the earliest builds verified with exact checkpoint selection.
// Ordinary start/resume compatibility alone does not establish fork support.
func forkCapability(agent, installed string) CapabilityOption {
	const codexForkVersion = "0.179.0"
	minimum := map[string]string{
		AgentClaude:      "2.1.355",
		AgentCodex:       codexForkVersion,
		AgentAntigravity: "1.6.2",
		AgentGrok:        "1.0.25",
		AgentMuse:        "1.5.1",
	}[agent]
	if minimum == "" || installed == "" {
		return CapabilityOption{Reason: "no available provider with verified fork support"}
	}
	if n, err := version.Compare(installed, minimum); err != nil || n < 0 {
		return CapabilityOption{Reason: fmt.Sprintf("fork requires %s %s or later", agent, minimum)}
	}
	return CapabilityOption{Supported: true}
}

// seedIsolatedSessionDir gives a fork its own copy of the source checkpoint.
// Retention removes the fork checkpoint file before the rest of an invocation,
// so a file that outlives the copy proves the copy is complete.
func seedIsolatedSessionDir(ctx context.Context, root, homeID, sourceRunDir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return dispatchRequestEnded(err)
	}
	target, err := isolatedSessionDirPath(root, homeID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return wrapExitError(ExitConfig, "create isolated fork session directory", err)
	}
	copyErr := isolatedsession.CopyTree(ctx, filepath.Join(sourceRunDir, isolatedsession.CheckpointDir), target)
	if err := ctx.Err(); err != nil {
		return dispatchRequestEnded(err)
	}
	if _, err := os.Stat(filepath.Join(sourceRunDir, forkCheckpointFile)); err != nil {
		return exitError(ExitUnavailable, fmt.Sprintf("invocation %s expired during the fork", filepath.Base(sourceRunDir)))
	}
	if copyErr != nil {
		return wrapExitError(ExitConfig, "copy isolated fork checkpoint", copyErr)
	}
	return nil
}

func recordCheckpoint(command providerCommand, run *dispatchRun) {
	r := &run.Record
	switch command.Provider {
	case AgentMuse:
		run.checkpoint = r.MuseRootID
	case AgentGrok:
		index, err := grokPromptIndex(command, command.WorkDir, r.ProviderSessionID)
		if err != nil {
			appendWorkerLog(run.Dir, "dispatch: Grok fork checkpoint unavailable: "+err.Error())
			return
		}
		run.checkpoint = strconv.Itoa(index)
	}
	if run.checkpoint == "" {
		return
	}
	if r.Sandbox == SandboxIsolated {
		if command.Isolated == nil || command.Isolated.SessionDir == "" {
			return
		}
		if err := isolatedsession.SaveCheckpoint(run.Dir, command.Isolated.SessionDir); err != nil {
			appendWorkerLog(run.Dir, "dispatch: cannot save isolated fork checkpoint: "+err.Error())
			return
		}
	}
	cut := forkCheckpoint{Boundary: run.checkpoint, WorkDir: command.WorkDir}
	if err := writeJSONAtomic(filepath.Join(run.Dir, forkCheckpointFile), cut); err != nil {
		appendWorkerLog(run.Dir, "dispatch: cannot save fork checkpoint: "+err.Error())
	}
}

// Grok counts user prompts, not model turns or Agent Layer invocations.
// Reading the native index also handles histories inherited by another fork.
func grokPromptIndex(command providerCommand, cwd, id string) (int, error) {
	if parseUUID(id) != nil {
		return 0, fmt.Errorf("invalid Grok home or session ID")
	}
	var (
		file *os.File
		err  error
	)
	if command.Isolated != nil {
		if command.Isolated.SessionDir == "" {
			return 0, fmt.Errorf("invalid Grok home or session ID")
		}
		// Isolated mounts are container-writable, so reject symlinks at every
		// component inside the session directory.
		file, err = isolatedsession.OpenRegular(command.Isolated.SessionDir, url.PathEscape(isolatedbridge.WorkspaceDir), id, "chat_history.jsonl")
	} else {
		home, homeErr := resolveCanonicalGrokHome(command.Env)
		if homeErr != nil || home == "" {
			return 0, fmt.Errorf("invalid Grok home or session ID")
		}
		dir := filepath.Join(home, "sessions", url.PathEscape(cwd), id)
		file, err = openOwnedRegularFile(dir, "chat_history.jsonl")
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	index := -1
	for scanner.Scan() {
		var item struct {
			Type  string `json:"type"`
			Index *int   `json:"prompt_index"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &item); err != nil {
			return 0, err
		}
		if item.Type == "user" && item.Index != nil {
			index = *item.Index
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if index < 0 {
		return 0, fmt.Errorf("no user prompt index in Grok history")
	}
	return index, nil
}
