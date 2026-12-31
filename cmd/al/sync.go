package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/updatewarn"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// ErrSyncCompletedWithWarnings is returned when sync completes but warnings were generated.
var ErrSyncCompletedWithWarnings = errors.New(messages.SyncCompletedWithWarnings)

func newSyncCmd(deps cliDeps) *cobra.Command {
	var ifUnsynced bool
	cmd := &cobra.Command{
		Use:   messages.SyncUse,
		Short: messages.SyncShort,
		Long:  messages.SyncLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots(deps)
			if err != nil {
				return err
			}
			quietFlag, _ := cmd.Flags().GetBool("quiet")
			// Only base configuration is read here. The skill sources sync
			// projects are loaded under the project lock so a
			// concurrent `al skills` mutation cannot be observed half-applied.
			cfg, err := config.LoadConfigFS(os.DirFS(roots.ConfigRoot), roots.ConfigRoot, config.DefaultPaths(roots.ConfigRoot).ConfigPath)
			if err != nil {
				return err
			}
			effectiveQuiet := quietFlag || strings.EqualFold(strings.TrimSpace(cfg.Warnings.NoiseMode), warnings.NoiseModeQuiet)
			stderr := cmd.ErrOrStderr()
			if effectiveQuiet {
				stderr = io.Discard
			}
			if roots.LinkedWorktree {
				if notice := projectroot.FormatLinkedWorktreeNotice(roots); notice != "" {
					_, _ = fmt.Fprintln(stderr, notice)
				}
			}
			if cfg.Warnings.VersionUpdateOnSync != nil && *cfg.Warnings.VersionUpdateOnSync {
				updatewarn.WarnIfOutdated(commandContext(cmd), deps.version, stderr)
			}
			runSync := sync.RunForWorkspaceContext
			if ifUnsynced {
				runSync = sync.EnsureForWorkspaceContext
			}
			result, err := runSync(commandContext(cmd), roots.ConfigRoot, roots.WorkspaceRoot)
			if err != nil {
				return err
			}

			if ifUnsynced {
				for _, w := range result.Warnings {
					_, _ = fmt.Fprintln(stderr, w.String())
				}
			} else if len(result.AllWarnings) > 0 {
				if effectiveQuiet {
					return &SilentExitError{Code: 1}
				}
				if len(result.Warnings) > 0 {
					for _, w := range result.Warnings {
						_, _ = fmt.Fprintln(stderr, w.String())
					}
					return ErrSyncCompletedWithWarnings
				}
			}
			if cfg.Approvals.Mode == config.ApprovalModeYOLO {
				_, _ = fmt.Fprintln(stderr, messages.WarningsPolicyYOLOAck)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&ifUnsynced, "if-unsynced", false, messages.SyncFlagIfUnsynced)

	return cmd
}
