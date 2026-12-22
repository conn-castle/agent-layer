package agentdispatch

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

// codexUsageBaseline records where a session's rollout ended before a resumed
// invocation, so only later token counts are attributed to that invocation.
type codexUsageBaseline struct {
	path   string
	offset int64
	tokens *pricing.CodexTokens
	model  string
}

func captureCodexUsageBaseline(command providerCommand, runDir string) *codexUsageBaseline {
	path, err := findCodexRollout(command, command.SessionID)
	if err == nil {
		baseline := &codexUsageBaseline{path: path}
		baseline.offset, err = readCodexRollout(path, 0, nil, func(model string, count pricing.CodexTokenCount) {
			baseline.tokens, baseline.model = count.Total, model
		})
		if err == nil {
			return baseline
		}
	}
	appendWorkerLog(runDir, "dispatch: capture Codex usage before resume: "+err.Error())
	return nil
}

// collectCodexUsage reads the token counts an invocation appended to its
// session rollout. A resumed invocation without a baseline reports no usage,
// because the session counters include earlier invocations.
func collectCodexUsage(command providerCommand, run *dispatchRun, baseline *codexUsageBaseline) *Usage {
	start := codexUsageBaseline{}
	if command.RunMode == dispatchModeResume {
		if baseline == nil {
			return nil
		}
		start = *baseline
	} else {
		var err error
		if start.path, err = findCodexRollout(command, run.Record.ProviderSessionID); err != nil {
			appendWorkerLog(run.Dir, "dispatch: find Codex usage: "+err.Error())
			return nil
		}
	}

	table, _ := pricing.Load()
	var cost pricing.CodexCost
	var pricedInput, pricedCached, pricedOutput int
	priced := true
	total, model := start.tokens, cmp.Or(start.model, command.Model)
	var usageModel string
	_, err := readCodexRollout(start.path, start.offset, &run.Record.Checkpoint, func(observedModel string, count pricing.CodexTokenCount) {
		// Codex repeats its latest snapshot, including when a session resumes.
		if total != nil && count.Total.RequestKey() == total.RequestKey() {
			return
		}
		model = cmp.Or(observedModel, model)
		if total == start.tokens {
			usageModel = model
		} else if usageModel != model {
			usageModel = ""
		}
		total = count.Total
		request := count.Last
		if request == nil || request.InputTokens == nil || request.CachedInputTokens == nil || request.OutputTokens == nil ||
			cost.AddRequest(table, "dispatch", model, *request) != nil {
			priced = false
			return
		}
		pricedInput += *request.InputTokens
		pricedCached += *request.CachedInputTokens
		pricedOutput += *request.OutputTokens
	})
	if err != nil {
		appendWorkerLog(run.Dir, "dispatch: read Codex usage: "+err.Error())
		return nil
	}
	if total == start.tokens {
		return nil
	}
	tokens := *total
	if before := start.tokens; before != nil {
		cacheWriteBaseline := before.CacheWriteInputTokens
		if cacheWriteBaseline != nil && *cacheWriteBaseline < 0 {
			cacheWriteBaseline = nil
		}
		tokens = pricing.CodexTokens{
			InputTokens:           countDelta(before.InputTokens, total.InputTokens),
			CachedInputTokens:     countDelta(before.CachedInputTokens, total.CachedInputTokens),
			CacheWriteInputTokens: countDelta(cacheWriteBaseline, total.CacheWriteInputTokens),
			OutputTokens:          countDelta(before.OutputTokens, total.OutputTokens),
			ReasoningOutputTokens: countDelta(before.ReasoningOutputTokens, total.ReasoningOutputTokens),
		}
	}
	usage := &Usage{Tokens: tokens.Tokens(), Model: usageModel}
	// Estimate only when the priced requests account for the reported totals.
	if priced && matchesCount(tokens.InputTokens, pricedInput) &&
		matchesCount(tokens.CachedInputTokens, pricedCached) && matchesCount(tokens.OutputTokens, pricedOutput) {
		usage.EstimatedCostUSD = new(cost.Range().Midpoint())
	}
	return usage
}

func matchesCount(count *int, expected int) bool {
	return count != nil && *count == expected
}

// findCodexRollout returns a session's newest rollout. Codex names the files
// rollout-<timestamp>-<session>[_<revision>].jsonl, so the newest sorts last.
func findCodexRollout(command providerCommand, sessionID string) (string, error) {
	if err := parseUUID(sessionID); err != nil {
		return "", err
	}
	home, _ := clients.GetEnv(command.Env, "CODEX_HOME")
	if home == "" {
		userHome, _ := clients.GetEnv(command.Env, "HOME")
		home = filepath.Join(userHome, codex.HomeDirName)
	}
	if !filepath.IsAbs(home) {
		// The provider resolves a relative home from its working directory.
		home = filepath.Join(command.WorkDir, home)
	}
	const sessionStart = len("rollout-2006-01-02T15-04-05-")
	var rollout string
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, isRollout := strings.CutSuffix(entry.Name(), ".jsonl")
		if entry.Type().IsRegular() && isRollout && strings.HasPrefix(name, "rollout-") && len(name) > sessionStart {
			session, _, _ := strings.Cut(name[sessionStart:], "_")
			if session == sessionID && entry.Name() > filepath.Base(rollout) {
				rollout = path
			}
		}
		return nil
	})
	if err == nil && rollout == "" {
		err = fmt.Errorf("no Codex rollout for session %s", sessionID)
	}
	return rollout, err
}

// readCodexRollout passes each session token count recorded after offset to
// consume, with the model of its turn, and returns the offset it read up to.
func readCodexRollout(path string, offset int64, checkpoint *string, consume func(model string, count pricing.CodexTokenCount)) (int64, error) {
	file, err := os.Open(path) // #nosec G304 -- path matches a validated session ID in the provider's sessions directory.
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	scanner := bufio.NewScanner(io.NewSectionReader(file, offset, info.Size()-offset))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	model := ""
	for scanner.Scan() {
		var event struct {
			Type    string `json:"type"`
			Payload struct {
				TurnID string                   `json:"turn_id"`
				Model  string                   `json:"model"`
				Type   string                   `json:"type"`
				Info   *pricing.CodexTokenCount `json:"info"`
			} `json:"payload"`
		}
		// An interrupted append leaves an undecodable line. Skipping one is
		// safe because estimates require the requests to match the totals.
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if checkpoint != nil && event.Type == "event_msg" {
			switch event.Payload.Type {
			case "task_started":
				*checkpoint = ""
			case "task_complete":
				*checkpoint = event.Payload.TurnID
			}
		}
		switch {
		case event.Type == "turn_context":
			model = event.Payload.Model
		case event.Type == "event_msg" && event.Payload.Type == "token_count" && event.Payload.Info != nil && event.Payload.Info.Total != nil:
			consume(model, *event.Payload.Info)
		}
	}
	return info.Size(), scanner.Err()
}
