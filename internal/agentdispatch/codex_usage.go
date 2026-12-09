package agentdispatch

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/pricing"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

const codexCompressedSuffix = ".zst"

type codexRolloutPosition struct {
	file   fs.FileInfo
	offset int64
	digest []byte
}

type codexUsageBaseline struct {
	path     string
	position *codexRolloutPosition
	tokens   *pricing.CodexTokens
	model    string
	seen     map[[2]int]bool
	lastTime time.Time
}

func captureCodexUsageBaseline(command providerCommand, runDir string) codexUsageBaseline {
	path, err := findCodexRollout(command, command.SessionID)
	if err == nil {
		baseline := codexUsageBaseline{path: path, seen: make(map[[2]int]bool)}
		baseline.position, err = readCodexRollout(path, command.SessionID, nil, func(model string, timestamp time.Time, count pricing.CodexTokenCount) {
			if timestamp.After(baseline.lastTime) {
				baseline.lastTime = timestamp
			}
			if key := count.Total.RequestKey(); !baseline.seen[key] {
				baseline.tokens, baseline.model = count.Total, model
				baseline.seen[key] = true
			}
		})
		if err == nil {
			return baseline
		}
	}
	appendWorkerLog(runDir, "dispatch: capture Codex usage before resume: "+err.Error())
	return codexUsageBaseline{}
}

func collectCodexUsage(command providerCommand, run *dispatchRun, baseline codexUsageBaseline) *Usage {
	if command.RunMode == dispatchModeResume && baseline.position == nil {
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
	} else if plain, compressed := strings.CutSuffix(path, codexCompressedSuffix); compressed {
		// Codex materializes the compressed rollout before appending to it.
		path = plain
	}

	table, err := pricing.Load()
	canEstimate := err == nil
	var cost pricing.CodexCost
	var pricedInput, pricedCached, pricedOutput int
	var total *pricing.CodexTokens
	model, start := baseline.model, baseline.tokens
	if model == "" {
		model = command.Model
	}
	seen := maps.Clone(baseline.seen)
	if seen == nil {
		seen = make(map[[2]int]bool)
	}
	_, err = readCodexRollout(path, run.Record.ProviderSessionID, baseline.position, func(observedModel string, timestamp time.Time, count pricing.CodexTokenCount) {
		key := count.Total.RequestKey()
		historical := baseline.seen[key]
		newTimestamp := !baseline.lastTime.IsZero() && timestamp.After(baseline.lastTime)
		if historical && !newTimestamp {
			// With no independent ordering evidence, this may be a replay.
			return
		}
		if total == nil && start != nil && key != start.RequestKey() && count.Last != nil &&
			count.Last.InputTokens != nil && count.Last.OutputTokens != nil &&
			count.Total.InputTokens != nil && count.Total.OutputTokens != nil && key == count.Last.RequestKey() {
			// The first request in a fresh counter epoch has last == total.
			// For a key seen in history, require a timestamp beyond that history.
			start = nil
			clear(seen)
		}
		if seen[key] {
			return
		}
		seen[key] = true
		total = count.Total
		if observedModel != "" {
			model = observedModel
		}
		request := count.Last
		if !canEstimate || request == nil || request.InputTokens == nil || request.CachedInputTokens == nil ||
			request.OutputTokens == nil || cost.AddRequest(table, "dispatch", model, *request) != nil {
			canEstimate = false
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
	if total == nil {
		return nil
	}
	tokens := codexTokenDelta(start, total).Tokens()
	if tokens == (pricing.Tokens{}) {
		return nil
	}
	usage := &Usage{Tokens: tokens, Model: model}
	// A sparse rollout can still report factual totals. Estimate the invocation
	// only if its per-request telemetry accounts for every billable counter.
	if canEstimate && matchesCount(tokens.InputTokens, pricedInput) &&
		matchesCount(tokens.CachedInputTokens, pricedCached) && matchesCount(tokens.OutputTokens, pricedOutput) {
		if written, exact := cost.ExactCacheWrites(); !exact || matchesCount(tokens.CacheCreationTokens, written) {
			usage.EstimatedCostUSD = new(cost.Range().Midpoint())
		} else if start != nil && start.CacheWriteInputTokens == nil {
			usage.EstimatedCostUSD = new(cost.CacheWriteBounds().Midpoint())
		}
	}
	return usage
}

func matchesCount(count *int, expected int) bool {
	return count != nil && *count == expected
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
		home = filepath.Join(codexUsageHome(command.WorkDir, userHome), codex.HomeDirName)
	}
	var rollout, newest string
	err := filepath.WalkDir(filepath.Join(codexUsageHome(command.WorkDir, home), "sessions"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			name, compressed := strings.CutSuffix(entry.Name(), codexCompressedSuffix)
			timestamp, thread, revision := codexRolloutName(name)
			key := timestamp + revision
			if thread == revision {
				// A base rollout has no time-ordered revision ID.
				key = timestamp
			}
			if thread == sessionID && (key > newest || (key == newest && !compressed)) {
				// Codex uses a time-ordered UUIDv7 rollout ID to break ties
				// between timestamps in its filename lookup.
				rollout, newest = path, key
			}
		}
		return nil
	})
	if err == nil && rollout == "" {
		err = fmt.Errorf("no Codex rollout for session %s", sessionID)
	}
	return rollout, err
}

func codexUsageHome(workDir, home string) string {
	if workDir != "" && !filepath.IsAbs(home) {
		// Keep symlink/.. pairs intact until physical resolution.
		home = workDir + string(os.PathSeparator) + home
	}
	return providerhome.ResolvePath(home)
}

func codexRolloutName(name string) (timestamp, thread, revision string) {
	core, ok := strings.CutPrefix(name, "rollout-")
	if !ok {
		return "", "", ""
	}
	core, ok = strings.CutSuffix(core, ".jsonl")
	if !ok || len(core) <= 20 || core[19] != '-' {
		return "", "", ""
	}
	if _, err := time.Parse("2006-01-02T15-04-05", core[:19]); err != nil {
		return "", "", ""
	}
	thread, revision, hasRevision := strings.Cut(core[20:], "_")
	if !hasRevision {
		revision = thread
	}
	if parseUUID(thread) != nil || parseUUID(revision) != nil {
		return "", "", ""
	}
	return core[:19], thread, revision
}

func readCodexRollout(path, sessionID string, baseline *codexRolloutPosition, consume func(string, time.Time, pricing.CodexTokenCount)) (*codexRolloutPosition, error) {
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

	position := &codexRolloutPosition{file: info}
	source := io.Reader(io.NewSectionReader(file, 0, info.Size()))
	if strings.HasSuffix(path, codexCompressedSuffix) {
		decoder, err := zstd.NewReader(source, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return nil, err
		}
		defer decoder.Close()
		source = decoder
	}
	digest := sha256.New()
	if baseline != nil {
		if os.SameFile(baseline.file, info) {
			if info.Size() < baseline.offset {
				return nil, errors.New("codex rollout was truncated during resume")
			}
			source = io.NewSectionReader(file, baseline.offset, info.Size()-baseline.offset)
		} else {
			// A materialized rollout has a new inode. Validate its complete
			// historical prefix before attributing anything appended to it.
			if _, err := io.CopyN(digest, source, baseline.offset); err != nil || !bytes.Equal(digest.Sum(nil), baseline.digest) {
				return nil, errors.New("codex rollout history changed during resume")
			}
		}
	}

	model, verified := "", baseline != nil
	_, _, revision := codexRolloutName(filepath.Base(path))
	limit := &io.LimitedReader{R: io.TeeReader(source, digest), N: math.MaxInt64}
	scanner := bufio.NewScanner(limit)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Payload   struct {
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
			if verified {
				// Historical rollouts can contain additional metadata. Newly
				// appended evidence must still belong to the resumed rollout.
				if baseline != nil && event.Payload.ID != sessionID && (revision == "" || event.Payload.ID != revision) {
					return nil, errors.New("codex resumed rollout records an unrelated session ID")
				}
				continue
			}
			if event.Payload.ID != sessionID {
				return nil, errors.New("codex rollout records a different session ID")
			}
			verified = true
		case "turn_context":
			model = event.Payload.Model
		case "event_msg":
			if verified && event.Payload.Type == "token_count" && event.Payload.Info != nil && event.Payload.Info.Total != nil {
				timestamp, _ := time.Parse(time.RFC3339Nano, event.Timestamp)
				consume(model, timestamp, *event.Payload.Info)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !verified {
		return nil, errors.New("codex rollout omitted session metadata")
	}
	position.offset = math.MaxInt64 - limit.N
	position.digest = digest.Sum(nil)
	return position, nil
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
