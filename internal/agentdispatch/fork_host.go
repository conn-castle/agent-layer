package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedimage"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/stdiorpc"
)

func (r RunRecord) usesForkHost() bool {
	return r.Mode == dispatchModeFork && (r.Agent == AgentCodex || r.Agent == AgentMuse)
}

// Codex and Muse expose exact fork points through a separate stdio host.
// Only the existing supervised resume path may receive the child prompt.
func materializeFork(req dispatchExecution, isolatedImg isolatedimage.Image) (string, error) {
	source := req.Run.Record.Fork
	var id string
	create := func() error {
		if err := dispatchLaunchRefused(req.Root, req.Run.Record.ID); err != nil {
			return err
		}
		var err error
		id, err = runForkHost(req, source, isolatedImg)
		if err != nil {
			return err
		}
		if parseUUID(id) != nil || id == source.SessionID {
			return errors.New("fork did not return a distinct child UUID")
		}
		return nil
	}
	if req.Target.Name == AgentMuse && req.Run.Record.Sandbox != SandboxIsolated {
		// Simultaneous cuts of the same source can fail with InvalidCut on shared host storage.
		// Never take the parent's conversation lock during provider I/O.
		path := filepath.Join(dispatchStatePath(req.Root), source.Handle+".fork.lock")
		_, err := flockAndRun(path, unix.LOCK_EX, "open Muse fork lock", "lock Muse fork source", create)
		return id, err
	}
	err := create()
	return id, err
}

func runForkHost(req dispatchExecution, source *forkSource, isolatedImg isolatedimage.Image) (string, error) {
	if req.Run.Record.Sandbox == SandboxIsolated && req.Target.Name != AgentMuse {
		return "", exitError(ExitUnavailable, isolatedCapabilities(req.Target.Name).Fork.Reason)
	}
	project := req.Project
	env := dispatchEnvironment(req.Env, project, req.Run, req.Depth, req.MaxDepth)
	apiKey, err := project.APIKey(req.Target.Name, req.Env)
	if err != nil {
		return "", exitError(ExitConfig, err.Error())
	}
	hostArgs := []string{"serve"}
	if req.Target.Name == AgentCodex {
		hostArgs = []string{"app-server"}
		env = codex.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), env, project.Config.Agents.Codex, req.Stderr)
		if err := codex.EnsureSelectedHome(project.Root, env, project.Config.Agents.Codex); err != nil {
			return "", err
		}
		if apiKey != "" {
			hostArgs = append(codex.APIKeyArgs(), hostArgs...)
			env = codex.ClearAuthEnv(env)
		}
	} else if req.Run.Record.Sandbox != SandboxIsolated {
		if env, err = muse.ConfigureEnvironment(project, env, req.Stderr); err != nil {
			return "", exitError(ExitConfig, err.Error())
		}
		if apiKey != "" {
			env = clients.SetUniqueEnv(env, muse.EnvAPIKey, apiKey)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpHandshakeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, req.Target.Binary, hostArgs...) // #nosec G204 -- selected from the dispatch registry.
	cmd.Dir, cmd.Env = req.WorkDir, env
	command := providerCommand{Provider: req.Target.Name, Env: env}
	var forkSessionDir, forkDataDir string
	cleanupForkData := true
	defer func() {
		if cleanupForkData && forkDataDir != "" {
			_ = os.RemoveAll(forkDataDir)
		}
	}()
	if req.Run.Record.Sandbox == SandboxIsolated {
		// Fork refuses isolated Codex, so this is Muse. Its offline helper
		// container mounts a per-fork data directory so .fork-staging and
		// sessions/ share one filesystem mount.
		sessionDir, err := ensureIsolatedSessionDir(project.Root, req.Run.Record.IsolatedHomeID)
		if err != nil {
			return "", err
		}
		rawForkDataDir, mountForkDataDir, err := prepareIsolatedMuseForkDataDir(ctx, req.Run.Dir, sessionDir)
		if err != nil {
			return "", err
		}
		forkSessionDir, forkDataDir = sessionDir, rawForkDataDir
		launch := &isolatedProviderLaunch{
			DaemonID: isolatedImg.DaemonID, ImageID: isolatedImg.ImageID, RunID: req.Run.Record.ID, RunDir: req.Run.Dir,
			SessionDir: mountForkDataDir, SessionMountTarget: isolatedMuseDataDir,
		}
		launch.CreateArgs = isolatedMuseServeCreateArgs(launch, "al-isolated-"+launch.RunID+"-muse-fork")
		cmd = exec.CommandContext(ctx, "docker", "start", "-ai") // #nosec G204 -- fixed Docker command; startFencedProvider appends the container ID.
		cmd.Dir, cmd.Env = project.Root, req.Env
		command = providerCommand{Provider: AgentMuse, Env: req.Env, Isolated: launch}
	}
	cmd.WaitDelay = providerShutdownGrace
	prepareProviderProcessGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	cleanupForkData = false
	if err = startFencedProvider(req.Root, req.Run, cmd, command, false); err != nil {
		var unproven *unprovenProviderTerminationError
		cleanupForkData = !errors.As(err, &unproven)
		return "", err
	}
	stop := context.AfterFunc(ctx, func() { _ = out.Close(); _ = in.Close() })
	defer stop()
	limited := io.LimitReader(out, acpMaxFrameBytes)
	var id string
	if req.Target.Name == AgentMuse {
		id, err = forkMuse(in, limited, source, req.Run.Record)
	} else {
		id, err = forkCodex(in, limited, source, req.WorkDir, apiKey)
	}
	_ = in.Close()
	_, drainErr := io.Copy(io.Discard, out)
	waitErr := cmd.Wait()
	err = errors.Join(err, drainErr, waitErr, ctx.Err())
	// Retire only this host's identity, after its group and container have stopped.
	// The revision check prevents racing cancellation from being overwritten.
	r := req.Run.Record
	if !providerProcessGroupDead(r.ProcessGroupID) {
		group := ownedProviderProcessGroup{pid: r.PID, pgid: r.ProcessGroupID, start: r.ProcessStartIdentity}
		if proofErr := group.terminate(providerTerminationGrace); proofErr != nil {
			return "", newUnprovenProviderTerminationError(err, "stop dispatch fork host", proofErr)
		}
	}
	if command.Isolated != nil {
		if rmErr := isolatedRunContainers(command.Env, r).RemoveAndVerify(); rmErr != nil {
			return "", newUnprovenProviderTerminationError(err, "remove isolated dispatch fork host container", rmErr)
		}
		r.IsolatedContainerID = ""
	}
	cleanupForkData = true
	if err == nil && forkDataDir != "" {
		if syncErr := syncIsolatedMuseForkSessions(req.Run.Dir, forkDataDir, forkSessionDir); syncErr != nil {
			id, err = "", syncErr
		}
	}
	r.PID, r.ProcessGroupID, r.ProcessStartIdentity = 0, 0, ""
	r.ProviderLaunchIntent = false
	r.State = dispatchStateStarting
	if writeErr := writeRunRecord(req.Run.Dir, &r); writeErr != nil {
		return "", errors.Join(err, writeErr)
	}
	req.Run.Record = r
	if config.ContainsAnySecret(id, req.redactSecrets) {
		return "", errors.New("fork host returned a session identifier containing a configured API key")
	}
	return id, err
}

func forkMuse(stdin io.Writer, stdout io.Reader, source *forkSource, run RunRecord) (string, error) {
	client, err := newMuseRPCClient(stdin, stdout)
	if err != nil {
		return "", err
	}
	// MSP requires a UUIDv7 idempotency key. Keep the invocation's random
	// suffix and variant, and use its durable creation time for the prefix.
	stamp := run.StartedAt.UnixMilli()
	commandID := fmt.Sprintf("%08x-%04x-7%s", stamp>>16, stamp&0xffff, run.ID[15:])
	params := map[string]any{
		"sessionId": source.SessionID, "commandId": commandID, "excludeItems": true, "cutPoint": map[string]string{"lastTurnId": source.Checkpoint},
	}
	raw, err := callMuseRPC(client, "session/fork", params)
	var rejection *museRPCError
	if errors.As(err, &rejection) && rejection.Code == -32023 && rejection.Data.Kind == "forkBoundaryInvalid" && rejection.Data.Reason == "invalid_cut" {
		// Muse 1.5.1 also returns this for brief contention with the parent.
		// Retry only the explicit rejection, once with the same cut and key.
		time.Sleep(350 * time.Millisecond)
		raw, err = callMuseRPC(client, "session/fork", params)
	}
	if err != nil {
		return "", err
	}
	var result struct {
		Session struct {
			ID     string `json:"sessionId"`
			Source struct {
				ID        string `json:"sessionId"`
				CommandID string `json:"commandId"`
				Explicit  bool   `json:"cutExplicit"`
			} `json:"forkedFrom"`
		} `json:"session"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	origin := result.Session.Source
	if origin.ID != source.SessionID || origin.CommandID != commandID || !origin.Explicit {
		return "", errors.New("missing Muse fork source, command or explicit cutoff confirmation")
	}
	return result.Session.ID, nil
}

func forkCodex(stdin io.Writer, stdout io.Reader, source *forkSource, cwd string, apiKey string) (string, error) {
	var pending string
	client := stdiorpc.New(stdout, stdin, stdiorpc.Options{Version: stdiorpc.Version2, Handle: func(_ *stdiorpc.Client, message stdiorpc.Message) error {
		if message.Method == "" {
			return fmt.Errorf("wrong Codex response ID for %s", pending)
		}
		if len(message.ID) > 0 {
			return fmt.Errorf("unexpected Codex request during fork: %s", message.Method)
		}
		return nil
	}})
	rpc := func(method string, params any) (json.RawMessage, error) {
		pending = method
		raw, err := client.Call(method, params)
		var rejection *stdiorpc.Error
		if errors.As(err, &rejection) {
			// Failure classification recognizes authentication errors by this type.
			return nil, fmt.Errorf("call Codex %s: %w", method, &acpRPCError{Code: rejection.Code, Message: rejection.Message, Data: rejection.Data})
		}
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			return nil, fmt.Errorf("no result from Codex %s", method)
		}
		return raw, nil
	}
	if _, err := rpc(acpMethodInitialize, map[string]any{jsonClientInfoKey: map[string]string{"name": "agent_layer", jsonVersionKey: "1"}}); err != nil {
		return "", err
	}
	if err := client.Notify(rpcInitializedMethod, nil); err != nil {
		return "", err
	}
	if apiKey != "" {
		if _, err := rpc("account/login/start", map[string]any{"type": "apiKey", "apiKey": apiKey}); err != nil {
			return "", err
		}
	}
	raw, err := rpc("thread/fork", map[string]any{jsonThreadIDKey: source.SessionID, "lastTurnId": source.Checkpoint, jsonCWDKey: cwd, "excludeTurns": true})
	if err != nil {
		return "", err
	}
	var result struct {
		Thread struct {
			ID        string `json:"id"`
			Parent    string `json:"forkedFromId"`
			Ephemeral bool   `json:"ephemeral"`
		} `json:"thread"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	if result.Thread.Parent != source.SessionID || result.Thread.Ephemeral {
		return "", errors.New("missing persistent Codex fork of the source thread")
	}
	// Child rollouts may reference the parent without repeating its events.
	// Ask the host for the last inherited header before submitting a prompt.
	raw, err = rpc("thread/turns/list", map[string]any{jsonThreadIDKey: result.Thread.ID, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"})
	if err != nil {
		return "", err
	}
	var turns struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &turns); err != nil {
		return "", err
	}
	if len(turns.Data) != 1 || turns.Data[0].ID != source.Checkpoint || turns.Data[0].Status != dispatchStateCompleted {
		return "", errors.New("unexpected last turn in Codex fork")
	}
	return result.Thread.ID, nil
}
