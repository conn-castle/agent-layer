package agentdispatch

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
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

type codexUsageBaseline struct {
	path   string
	file   fs.FileInfo
	tokens *pricing.CodexTokens
	model  string
}

func captureCodexUsageBaseline(command providerCommand, runDir string) codexUsageBaseline {
	path, err := findCodexRollout(command, command.SessionID)
	if err == nil {
		var baseline codexUsageBaseline
		baseline.path = path
		baseline.file, err = readCodexRollout(path, command.SessionID, codexUsageBaseline{}, func(model string, count pricing.CodexTokenCount) {
			baseline.tokens, baseline.model = count.Total, model
		})
		if err == nil {
			return baseline
		}
	}
	appendWorkerLog(runDir, "dispatch: capture Codex usage before resume: "+err.Error())
	return codexUsageBaseline{}
}

func collectCodexUsage(command providerCommand, run *dispatchRun, baseline codexUsageBaseline) *Usage {
	if command.RunMode == dispatchModeResume && baseline.file == nil {
		return nil
	}
	path := baseline.path
	if path == "" {
		var err error
		path, err = findCodexRollout(command, run.Record.ProviderSessionID)
		if err != nil {
			appendWorkerLog(run.Dir, "dispatch: find Codex usage: "+err.Error())
			return nil
		}
	}

	table, err := pricing.Load()
	canEstimate := err == nil
	var cost pricing.CodexCost
	var total *pricing.CodexTokens
	model, start, previous := baseline.model, baseline.tokens, baseline.tokens
	_, err = readCodexRollout(path, run.Record.ProviderSessionID, baseline, func(observedModel string, count pricing.CodexTokenCount) {
		next := count.Total
		if previous != nil && next.RequestKey() == previous.RequestKey() {
			return
		}
		if total == nil && baseline.tokens != nil && count.Last != nil && next.RequestKey() == count.Last.RequestKey() {
			// Codex may start new counters when opening a saved session.
			// A first total equal to the last request identifies a reset.
			start, previous = nil, nil
		}
		request := codexTokenDelta(previous, next)
		previous, total = next, next
		if observedModel != "" {
			model = observedModel
		} else if model == "" {
			model = command.Model
		}
		canEstimate = canEstimate && request.InputTokens != nil && request.OutputTokens != nil &&
			cost.AddRequest(table, "dispatch", model, request) == nil
	})
	if err != nil {
		appendWorkerLog(run.Dir, "dispatch: read Codex usage: "+err.Error())
		return nil
	}
	if total == nil {
		return nil
	}
	tokens := codexTokenDelta(start, total).Tokens()
	if tokens == (pricing.Tokens{}) {
		return nil
	}
	usage := &Usage{Tokens: tokens, Model: model}
	if canEstimate {
		usage.EstimatedCostUSD = new(cost.Range().Midpoint())
	}
	return usage
}

func findCodexRollout(command providerCommand, sessionID string) (string, error) {
	if err := parseUUID(sessionID); err != nil {
		return "", err
	}
	home, _ := clients.GetEnv(command.Env, "CODEX_HOME")
	if home == "" {
		userHome, _ := clients.GetEnv(command.Env, "HOME")
		if userHome == "" {
			return "", errors.New("codex home is unavailable in the provider environment")
		}
		home = filepath.Join(userHome, codex.HomeDirName)
	}
	var rollout string
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, "-"+sessionID+".jsonl") {
			return nil
		}
		if rollout != "" {
			return fmt.Errorf("multiple Codex rollouts match session %s", sessionID)
		}
		rollout = path
		return nil
	})
	if err == nil && rollout == "" {
		err = fmt.Errorf("no Codex rollout for session %s", sessionID)
	}
	return rollout, err
}

func readCodexRollout(path, sessionID string, baseline codexUsageBaseline, consume func(string, pricing.CodexTokenCount)) (fs.FileInfo, error) {
	file, err := os.Open(path) // #nosec G304 -- path matches a validated session ID in the provider's sessions directory.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("codex rollout is not a regular file")
	}
	model, verified := baseline.model, false
	var offset int64
	if baseline.file != nil {
		if !os.SameFile(baseline.file, info) || info.Size() < baseline.file.Size() {
			return nil, errors.New("codex rollout changed identity or was truncated during resume")
		}
		offset = baseline.file.Size()
		verified = true
	}
	scanner := bufio.NewScanner(io.NewSectionReader(file, offset, info.Size()-offset))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type    string `json:"type"`
			Payload struct {
				ID    string                   `json:"id"`
				Model string                   `json:"model"`
				Type  string                   `json:"type"`
				Info  *pricing.CodexTokenCount `json:"info"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			// An interrupted response-item append carries no usage.
			if bytes.Contains(scanner.Bytes(), []byte(`"type":"response_item"`)) {
				continue
			}
			return nil, fmt.Errorf("decode Codex rollout usage: %w", err)
		}
		switch event.Type {
		case "session_meta":
			if event.Payload.ID != sessionID {
				return nil, errors.New("codex rollout records a different session ID")
			}
			verified = true
		case "turn_context":
			model = event.Payload.Model
		case "event_msg":
			if verified && event.Payload.Type == "token_count" && event.Payload.Info != nil && event.Payload.Info.Total != nil {
				consume(model, *event.Payload.Info)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !verified {
		return nil, errors.New("codex rollout omitted session metadata")
	}
	return info, nil
}

func codexTokenDelta(before, after *pricing.CodexTokens) pricing.CodexTokens {
	if before == nil {
		return *after
	}
	return pricing.CodexTokens{
		InputTokens:           countDelta(before.InputTokens, after.InputTokens),
		CachedInputTokens:     countDelta(before.CachedInputTokens, after.CachedInputTokens),
		CacheWriteInputTokens: countDelta(before.CacheWriteInputTokens, after.CacheWriteInputTokens),
		OutputTokens:          countDelta(before.OutputTokens, after.OutputTokens),
		ReasoningOutputTokens: countDelta(before.ReasoningOutputTokens, after.ReasoningOutputTokens),
	}
}

func countDelta(before, after *int) *int {
	if before == nil || after == nil || *before < 0 || *after < *before {
		return nil
	}
	return new(*after - *before)
}
