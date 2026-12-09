package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/doctor"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

var (
	checkInstructions             = warnings.CheckInstructions
	checkInstructionsForWorkspace = func(configRoot, workspaceRoot string, threshold *int) ([]warnings.Warning, error) {
		if configRoot == workspaceRoot {
			return checkInstructions(configRoot, threshold)
		}
		return warnings.CheckInstructionsForWorkspace(configRoot, workspaceRoot, threshold)
	}
	measureInstructions             = warnings.MeasureInstructions
	measureInstructionsForWorkspace = func(configRoot, workspaceRoot string) (int, string, error) {
		if configRoot == workspaceRoot {
			return measureInstructions(configRoot)
		}
		return warnings.MeasureInstructionsForWorkspace(configRoot, workspaceRoot)
	}
	checkMCPServers = warnings.CheckMCPServers
	checkPolicy     = warnings.CheckPolicy
	checkModels     = doctor.CheckModelsWithProgress
)

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   messages.DoctorUse,
		Short: messages.DoctorShort,
		Long:  messages.DoctorLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()
			quiet, _ := cmd.Flags().GetBool("quiet")
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}

			if roots.LinkedWorktree {
				_, _ = fmt.Fprintf(out, messages.DoctorHealthCheckWorktreeFmt, roots.WorkspaceRoot, roots.ConfigRoot)
				// The notice is informational, so it honors both quiet settings
				// like `al sync` and the launchers do. The header above still
				// names both roots, and doctor's diagnostics are unaffected.
				if !quiet && !quietFromConfigRoot(roots.ConfigRoot) {
					if notice := clients.FormatLinkedWorktreeNotice(roots); notice != "" {
						_, _ = fmt.Fprintln(out, notice)
					}
				}
			} else {
				_, _ = fmt.Fprintf(out, messages.DoctorHealthCheckFmt, roots.ConfigRoot)
			}

			hasFail := false
			report := func(results ...doctor.Result) {
				for _, r := range results {
					if r.Status == doctor.StatusFail {
						hasFail = true
					}
					if quiet && r.Status == doctor.StatusWarn {
						continue
					}
					printResult(out, r)
				}
			}

			// 1. Check Structure
			report(doctor.CheckStructureForWorkspace(roots.ConfigRoot, roots.WorkspaceRoot)...)

			// 2. Check Config
			configResults, cfg := doctor.CheckConfigForWorkspace(roots.ConfigRoot, roots.WorkspaceRoot)
			report(configResults...)
			// Start discovery alongside the remaining checks; no sync is needed.
			var modelResults chan doctor.Result
			var pendingModels []string
			if cfg != nil {
				pendingModels = doctor.ModelCheckAgents(cfg)
				modelResults = make(chan doctor.Result, len(pendingModels))
				if len(pendingModels) > 0 && !quiet {
					_, _ = fmt.Fprintf(out, "Checking harness models: %s\n", strings.Join(pendingModels, ", "))
				}
				go func() {
					req := agentoptions.DefaultDiscoveryRequest()
					req.Context = ctx
					checkModels(cfg, req, func(result doctor.Result) { modelResults <- result })
					close(modelResults)
				}()
			}

			updateResults := make(chan doctor.Result, 1)
			go func() { updateResults <- checkDoctorUpdate(ctx) }()

			// 3. Check for stale flat-format skills (runs regardless of config load
			// state, since flat-format skills cause config loading to fail).
			report(doctor.CheckFlatFormatSkills(roots.ConfigRoot)...)

			if cfg != nil {
				// 4. Check Secrets.
				// CheckConfig's lenient fallback emits a Secrets FAIL when .env is
				// malformed/unreadable (it cannot populate cfg.Env in that case).
				// Skipping CheckSecrets here avoids a misleading "Missing secret"
				// cascade layered on top of the real root cause.
				if !doctor.HasFailResultForCheck(configResults, messages.DoctorCheckNameSecrets) {
					report(doctor.CheckSecrets(cfg)...)
				}

				// 5. Check Agents
				report(doctor.CheckAgents(ctx, cfg)...)

				// 6. Check Skills.
				// CheckConfig's lenient fallback already emits a Skills result when
				// skills loading failed (it cannot populate cfg.Skills in that case).
				// Skipping CheckSkills here avoids a contradictory second "No skills
				// configured" OK line layered on top of that FAIL.
				if !doctor.HasFailResultForCheck(configResults, messages.DoctorCheckNameSkills) {
					report(doctor.CheckSkills(cfg)...)
				}

				// 7. Check CLI Skills (catalog-installed skills' binaries on PATH).
				report(doctor.CheckCLISkills(ctx, cfg)...)
			}
			for modelResults != nil || updateResults != nil {
				select {
				case result, ok := <-modelResults:
					if !ok {
						modelResults = nil
						continue
					}
					report(result)
					name := strings.TrimSuffix(result.CheckName, " models")
					pendingModels = slices.DeleteFunc(pendingModels, func(agent string) bool { return agent == name })
					if len(pendingModels) > 0 && !quiet {
						_, _ = fmt.Fprintf(out, "Waiting for harness models: %s\n", strings.Join(pendingModels, ", "))
					}
				case result := <-updateResults:
					report(result)
					updateResults = nil
				}
			}
			// An interrupt ends doctor once in-flight discovery has returned;
			// warning discovery would only start more provider work.
			if err := ctx.Err(); err != nil {
				return err
			}

			// 9. Run Warning System (Instructions + MCP)
			// Only run if basic config loaded successfully, otherwise we might crash or be useless.
			var (
				warningList []warnings.Warning
				instTokens  int
				instSubject string
				instErr     error
				mcpSummary  warnings.MCPSummary
			)
			if cfg != nil {
				if !quiet {
					_, _ = fmt.Fprintln(out, messages.DoctorWarningSystemHeader)
				}

				// Instructions check
				instWarnings, err := checkInstructionsForWorkspace(roots.ConfigRoot, roots.WorkspaceRoot, cfg.Config.Warnings.InstructionTokenThreshold)
				if err != nil {
					_, _ = fmt.Fprintln(out, color.RedString(messages.DoctorInstructionsCheckFailedFmt, err))
					hasFail = true
				} else {
					warningList = append(warningList, instWarnings...)
				}
				// Measure instructions for the size summary (independent of the threshold check
				// above, which is skipped entirely when the threshold is disabled).
				instTokens, instSubject, instErr = measureInstructionsForWorkspace(roots.ConfigRoot, roots.WorkspaceRoot)

				// MCP check (Doctor runs discovery)
				enabledServerIDs := projection.EffectiveEnabledServerIDs(cfg.Config)
				progressOut := out
				if quiet {
					progressOut = io.Discard
				}
				reportProgress, stopProgress := startMCPDiscoveryReporter(enabledServerIDs, progressOut)
				mcpWarnings, summary, err := checkMCPServers(ctx, cfg, nil, reportProgress)
				stopProgress()
				var skipped []config.MCPServer
				if err == nil && !quiet {
					skipped = projection.MCPServersSkippedByOS(cfg.Config)
				}
				finishMCPDiscovery(progressOut, len(enabledServerIDs), skipped)
				if err != nil {
					_, _ = fmt.Fprintln(out, color.RedString(messages.DoctorMCPCheckFailedFmt, err))
					hasFail = true
				} else {
					mcpSummary = summary
					warningList = append(warningList, mcpWarnings...)
				}

				warningList = append(warningList, checkPolicy(cfg)...)
				noiseMode := cfg.Config.Warnings.NoiseMode
				if quiet {
					noiseMode = warnings.NoiseModeQuiet
				} else if strings.EqualFold(strings.TrimSpace(noiseMode), warnings.NoiseModeQuiet) {
					noiseMode = warnings.NoiseModeDefault
				}
				warningList = warnings.ApplyNoiseControl(warningList, noiseMode)
			}

			if len(warningList) > 0 && !quiet {
				for _, w := range warningList {
					_, _ = fmt.Fprintln(out, w.String())
					_, _ = fmt.Fprintln(out) // Spacer
				}
				hasFail = true // Warnings cause exit 1 per spec
				_, _ = fmt.Fprintln(out)
			}

			// Size summary: always printed when config loaded, even with --quiet or a quiet
			// noise mode. It is informational, not a warning, so its visibility is independent
			// of warning suppression.
			if cfg != nil {
				skillText := doctor.SkillCatalogMetadata(cfg)
				// Skills are unmeasurable (not merely empty) when the lenient
				// fallback emitted a Skills FAIL because loading failed. Naming
				// them as excluded avoids silently reporting 0 tokens, mirroring
				// how instructions and MCP unavailability are surfaced.
				skillsAvailable := !doctor.HasFailResultForCheck(configResults, messages.DoctorCheckNameSkills)
				renderSizeSummary(out, cfg.Config.Warnings, instTokens, instSubject, instErr, warnings.EstimateTokens(skillText), skillsAvailable, mcpSummary)
			}

			if hasFail {
				_, _ = fmt.Fprintln(out, color.RedString(messages.DoctorFailureSummary))
				return fmt.Errorf(messages.DoctorFailureError)
			} else {
				_, _ = fmt.Fprintln(out, color.GreenString(messages.DoctorSuccessSummary))
			}

			return nil
		},
	}
}

func printResult(out io.Writer, r doctor.Result) {
	var status string
	switch r.Status {
	case doctor.StatusOK:
		status = color.GreenString(messages.DoctorStatusOKLabel)
	case doctor.StatusWarn:
		status = color.YellowString(messages.DoctorStatusWarnLabel)
	case doctor.StatusFail:
		status = color.RedString(messages.DoctorStatusFailLabel)
	}

	_, _ = fmt.Fprintf(out, messages.DoctorResultLineFmt, status, r.CheckName, r.Message)
	if r.Recommendation != "" {
		printRecommendation(out, r.Recommendation)
	}
}

// printRecommendation renders a multi-line recommendation with consistent indentation.
func printRecommendation(out io.Writer, recommendation string) {
	lines := strings.Split(recommendation, "\n")
	for i, line := range lines {
		if i == 0 {
			_, _ = fmt.Fprintf(out, "%s%s\n", messages.DoctorRecommendationPrefix, line)
			continue
		}
		if line == "" {
			_, _ = fmt.Fprintf(out, "%s\n", messages.DoctorRecommendationIndent)
			continue
		}
		_, _ = fmt.Fprintf(out, "%s%s\n", messages.DoctorRecommendationIndent, line)
	}
}

// renderSizeSummary prints the informational context-size summary: estimated instruction
// tokens, the skill catalog-metadata token estimate, and MCP totals. Configurable metrics
// show configured thresholds; the skill catalog uses the fixed doctor token budget. A nil
// threshold renders as "(no limit set)" rather than assuming a default. The final line sums
// the three token-denominated, always-loaded costs
// (instructions + skill catalog + MCP tool schemas); any component that is unavailable is
// named in an "(excludes ...)" note rather than being silently counted as zero.
func renderSizeSummary(out io.Writer, w config.WarningsConfig, instTokens int, instSubject string, instErr error, skillTokens int, skillsAvailable bool, mcp warnings.MCPSummary) {
	_, _ = fmt.Fprintln(out, messages.DoctorSizeSummaryHeader)

	switch {
	case instErr != nil:
		_, _ = fmt.Fprintf(out, messages.DoctorSizeInstructionsUnavailableFmt, instErr)
	case w.InstructionTokenThreshold != nil:
		_, _ = fmt.Fprintf(out, messages.DoctorSizeInstructionsFmt, instSubject, instTokens, *w.InstructionTokenThreshold)
	default:
		_, _ = fmt.Fprintf(out, messages.DoctorSizeInstructionsNoLimitFmt, instSubject, instTokens)
	}

	if skillsAvailable {
		_, _ = fmt.Fprintf(out, messages.DoctorSizeSkillsFmt, skillTokens, doctor.MaxSkillCatalogMetadataTokens)
	} else {
		_, _ = fmt.Fprint(out, messages.DoctorSizeSkillsUnavailable)
	}

	if !mcp.Available {
		_, _ = fmt.Fprint(out, messages.DoctorSizeMCPUnavailable)
	} else {
		if w.MCPServerThreshold != nil {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPServersFmt, mcp.EnabledServers, *w.MCPServerThreshold)
		} else {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPServersNoLimitFmt, mcp.EnabledServers)
		}

		if w.MCPToolsTotalThreshold != nil {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPToolsFmt, mcp.TotalTools, *w.MCPToolsTotalThreshold)
		} else {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPToolsNoLimitFmt, mcp.TotalTools)
		}

		if w.MCPSchemaTokensTotalThreshold != nil {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPSchemaFmt, mcp.TotalSchemaTokens, *w.MCPSchemaTokensTotalThreshold)
		} else {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPSchemaNoLimitFmt, mcp.TotalSchemaTokens)
		}

		if unreachable := mcp.EnabledServers - mcp.ReachableServers - mcp.OAuthUnvalidatedServers; unreachable > 0 {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPPartialFmt, unreachable, mcp.EnabledServers)
		}
		if mcp.OAuthUnvalidatedServers > 0 {
			_, _ = fmt.Fprintf(out, messages.DoctorSizeMCPOAuthPartialFmt, mcp.OAuthUnvalidatedServers, mcp.EnabledServers)
		}
	}

	// Total always-loaded context (estimated): sum of the token-denominated metrics.
	// Components that could not be measured are excluded and named, never counted as zero.
	total := 0
	var excludes []string
	if skillsAvailable {
		total += skillTokens
	} else {
		excludes = append(excludes, "skills")
	}
	if instErr != nil {
		excludes = append(excludes, "instructions")
	} else {
		total += instTokens
	}
	if mcp.Available {
		total += mcp.TotalSchemaTokens
	} else {
		excludes = append(excludes, "MCP tool schemas")
	}
	if len(excludes) == 0 {
		_, _ = fmt.Fprintf(out, messages.DoctorSizeTotalFmt, total)
	} else {
		_, _ = fmt.Fprintf(out, messages.DoctorSizeTotalExcludesFmt, total, strings.Join(excludes, ", "))
	}
}

// startMCPDiscoveryReporter prints the check header and starts reporting discovery events.
// Stopping it waits for the last redraw so the caller can print the remaining check output.
func startMCPDiscoveryReporter(serverIDs []string, out io.Writer) (warnings.MCPDiscoveryStatusFunc, func()) {
	_, _ = fmt.Fprintf(out, messages.DoctorMCPCheckStartFmt, len(serverIDs))
	if len(serverIDs) == 0 {
		return nil, func() {}
	}

	_, _ = fmt.Fprintln(out)
	reporter := newMCPDiscoveryReporter(serverIDs, isTerminal(), out)
	reporter.start()

	return reporter.report, sync.OnceFunc(reporter.stop)
}

func finishMCPDiscovery(out io.Writer, enabledCount int, skipped []config.MCPServer) {
	if enabledCount == 0 && len(skipped) > 0 {
		_, _ = fmt.Fprintln(out)
	}
	hostOS := runtime.GOOS
	if hostOS == "darwin" {
		hostOS = "macOS (darwin)"
	}
	for _, server := range skipped {
		_, _ = fmt.Fprintf(out, messages.DoctorMCPSkippedOSFmt, server.ID, hostOS)
	}
	_, _ = fmt.Fprintln(out, messages.DoctorMCPCheckDone)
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

func checkDoctorUpdate(ctx context.Context) doctor.Result {
	updateResult := doctor.Result{CheckName: messages.DoctorCheckNameUpdate}
	if strings.TrimSpace(os.Getenv(versiondispatch.EnvNoNetwork)) != "" {
		updateResult.Status = doctor.StatusWarn
		updateResult.Message = fmt.Sprintf(messages.DoctorUpdateSkippedFmt, versiondispatch.EnvNoNetwork)
		updateResult.Recommendation = fmt.Sprintf(messages.DoctorUpdateSkippedRecommendFmt, versiondispatch.EnvNoNetwork)
	} else {
		result, err := checkForUpdate(ctx, Version)
		switch {
		case err != nil && update.IsRateLimitError(err):
			updateResult.Status = doctor.StatusWarn
			updateResult.Message = messages.DoctorUpdateRateLimited
		case err != nil:
			updateResult.Status = doctor.StatusWarn
			updateResult.Message = fmt.Sprintf(messages.DoctorUpdateFailedFmt, err)
			updateResult.Recommendation = messages.DoctorUpdateFailedRecommend
		case result.CurrentIsDev:
			updateResult.Status = doctor.StatusWarn
			updateResult.Message = fmt.Sprintf(messages.DoctorUpdateDevBuildFmt, result.Latest)
			updateResult.Recommendation = messages.DoctorUpdateDevBuildRecommend
		case result.Outdated:
			updateResult.Status = doctor.StatusWarn
			updateResult.Message = fmt.Sprintf(messages.DoctorUpdateAvailableFmt, result.Latest, result.Current)
			updateResult.Recommendation = messages.DoctorUpdateAvailableRecommend
		default:
			updateResult.Status = doctor.StatusOK
			updateResult.Message = fmt.Sprintf(messages.DoctorUpToDateFmt, result.Current)
		}
	}
	return updateResult
}
