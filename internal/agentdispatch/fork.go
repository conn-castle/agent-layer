package agentdispatch

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/version"
)

// ForkOptions only accepts a source and a prompt. The source owns all settings.
type ForkOptions struct {
	Context            context.Context
	Root, Handle       string
	FromInvocationID   *string
	Prompt, PromptFile string
	Stdout, Stderr     io.Writer
	Env                []string
	beforeProvider     func(context.Context, string) (func(), error)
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

// Fork pins the source under its mapping lock. The worker needs only the
// resolved native boundary, even if the source advances or expires.
func Fork(opts ForkOptions) error {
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
	var parent Session
	var record RunRecord
	err = withSessionLock(opts.Root, handle, func() error {
		var err error
		parent, err = loadSession(opts.Root, handle)
		if err != nil {
			return err
		}
		if err := checkDispatchStateAllowed(opts.Root, depth, parent.MaxDepth); err != nil {
			return err
		}
		// Isolated sessions keep provider history in a separate home. Never
		// resolve their native identifiers against the host's credentials.
		if parent.Sandbox == SandboxIsolated {
			return exitError(ExitUnavailable, "fork is unavailable for isolated conversations")
		}
		if parent.State != sessionStateDurable || parent.ProviderSessionID == "" {
			return exitError(ExitUnavailable, "fork requires a durable provider session with a completed invocation")
		}
		record, err = resolveForkRecord(opts.Root, parent, opts.FromInvocationID)
		if err != nil {
			return err
		}
		return hydrateSessionMCPServers(opts.Root, &parent)
	})
	if err != nil {
		return err
	}
	start := StartOptions{
		Context: opts.Context, Root: opts.Root, WorkspaceRoot: parent.OriginWorkspaceRoot, WorkDir: record.CheckpointWorkDir,
		Agent: parent.Agent, Model: record.Model, ReasoningEffort: record.ReasoningEffort,
		AllowedSkills: parent.SessionSkills, SessionMCPServers: parent.SessionMCPServers,
		Prompt: opts.Prompt, PromptFile: opts.PromptFile, Stdout: opts.Stdout, Stderr: opts.Stderr, Env: env, beforeProvider: opts.beforeProvider,
	}
	if parent.MaxDepth > 0 {
		start.MaxDepth = &parent.MaxDepth
	}
	return startConversation(start, &forkSource{
		ForkOrigin: ForkOrigin{Handle: handle, InvocationID: record.ID},
		SessionID:  record.ProviderSessionID, Checkpoint: record.Checkpoint,
	})
}

func resolveForkRecord(root string, s Session, from *string) (RunRecord, error) {
	id := s.RunID
	if from != nil {
		id = strings.TrimSpace(*from)
		if parseUUID(id) != nil {
			return RunRecord{}, exitError(ExitUsage, "from_invocation_id must be a completed invocation UUID")
		}
	}
	for id != "" {
		r, err := loadRunRecord(root, id)
		if err != nil {
			return RunRecord{}, err
		}
		if r.Name != s.Name || r.Agent != s.Agent || r.Sandbox != s.Sandbox || r.ProviderSessionID != s.ProviderSessionID {
			return RunRecord{}, exitError(ExitUnavailable, "fork source does not match the requested conversation and provider session")
		}
		if r.State != dispatchStateCompleted {
			if from != nil || id == s.LastCompletedRunID {
				break
			}
			id = s.LastCompletedRunID
			continue
		}
		if !r.TerminationConfirmed {
			return RunRecord{}, exitError(ExitUnavailable, fmt.Sprintf("wait for termination confirmation of invocation %s before forking", r.ID))
		}
		if r.NotResumable || r.Checkpoint == "" || r.CheckpointWorkDir == "" {
			return RunRecord{}, exitError(ExitUnavailable, fmt.Sprintf("invocation %s has no confirmed fork checkpoint; complete a new turn with a supported provider", r.ID))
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

func recordCheckpoint(command providerCommand, run *dispatchRun) {
	r := &run.Record
	switch command.Provider {
	case AgentMuse:
		r.Checkpoint = r.MuseRootID
	case AgentGrok:
		index, err := grokPromptIndex(command.Env, command.WorkDir, r.ProviderSessionID)
		if err != nil {
			appendWorkerLog(run.Dir, "dispatch: Grok fork checkpoint unavailable: "+err.Error())
			return
		}
		r.Checkpoint = strconv.Itoa(index)
	}
	if r.Checkpoint != "" {
		r.CheckpointWorkDir = command.WorkDir
	}
}

// Grok counts user prompts, not model turns or Agent Layer invocations.
// Reading the native index also handles histories inherited by another fork.
func grokPromptIndex(env []string, cwd, id string) (int, error) {
	home, _ := clients.GetEnv(env, grok.EnvHome)
	if home == "" || parseUUID(id) != nil {
		return 0, fmt.Errorf("invalid Grok home or session ID")
	}
	dir := filepath.Join(home, "sessions", url.PathEscape(cwd), id)
	file, err := openOwnedRegularFile(dir, "chat_history.jsonl")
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
