package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/probe"
	probeantigravity "github.com/conn-castle/agent-layer/internal/probe/antigravity"
	probegrok "github.com/conn-castle/agent-layer/internal/probe/grok"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

var runAntigravityProbe = probeantigravity.ProbeWithOptions
var runGrokProbe = probegrok.ProbeWithOptions

type probeExecution func(context.Context, string, string) (result any, exitCode int, resultError string, err error)

func newProbeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   messages.ProbeUse,
		Short: messages.ProbeShort,
		Long:  messages.ProbeLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newProbeAntigravityCmd())
	cmd.AddCommand(newProbeGrokCmd())
	return cmd
}

// newProbeMCPFixtureCmd serves the probe's deterministic MCP fixture. It is a
// hidden subcommand of this binary rather than a separately built helper so the
// probe never depends on a Go toolchain or a build step at probe time.
func newProbeMCPFixtureCmd() *cobra.Command {
	return &cobra.Command{
		Use:    probe.FixtureSubcommand,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return probe.RunMCPFixture(cmd.Context())
		},
	}
}

func newProbeAntigravityCmd() *cobra.Command {
	return &cobra.Command{
		Use:   messages.ProbeAntigravityUse,
		Short: messages.ProbeAntigravityShort,
		Long:  messages.ProbeAntigravityLong,
		Args:  cobra.NoArgs,
		RunE: probeCommandRunner(func(ctx context.Context, root string, tmpRoot string) (any, int, string, error) {
			apiKey, secrets, err := resolveProbeAuth(root, "antigravity")
			if err != nil {
				return nil, 0, "", err
			}
			result, err := runAntigravityProbe(ctx, tmpRoot, probeantigravity.Options{APIKey: apiKey, RedactSecrets: secrets})
			if err != nil {
				return nil, 0, "", err
			}
			return result, result.ExitCode, result.Error, nil
		}, messages.ProbeAntigravityNonZeroExitFmt),
	}
}

func newProbeGrokCmd() *cobra.Command {
	return &cobra.Command{
		Use:   messages.ProbeGrokUse,
		Short: messages.ProbeGrokShort,
		Long:  messages.ProbeGrokLong,
		Args:  cobra.NoArgs,
		RunE: probeCommandRunner(func(ctx context.Context, root string, tmpRoot string) (any, int, string, error) {
			apiKey, secrets, err := resolveProbeAuth(root, "grok")
			if err != nil {
				return nil, 0, "", err
			}
			authHome := ""
			if apiKey == "" {
				authHome = probegrok.PreferredAuthHome(root)
			}
			result, err := runGrokProbe(ctx, tmpRoot, authHome, probegrok.Options{APIKey: apiKey, RedactSecrets: secrets})
			if err != nil {
				return nil, 0, "", err
			}
			return result, result.ExitCode, result.Error, nil
		}, messages.ProbeGrokNonZeroExitFmt),
	}
}

func resolveProbeAuth(root string, agent string) (string, []string, error) {
	env := os.Environ()
	paths := config.DefaultPaths(root)
	if _, err := os.Stat(paths.ConfigPath); os.IsNotExist(err) {
		return "", config.CollectAPIKeySecrets(env, nil), nil
	}
	cfg, err := config.LoadConfigFS(os.DirFS(root), root, paths.ConfigPath)
	if err != nil {
		return "", nil, err
	}
	projectEnv, err := config.LoadEnv(paths.EnvPath)
	if err != nil {
		return "", nil, err
	}
	secrets := config.CollectAPIKeySecrets(env, projectEnv)
	if !config.UsesAPIKeyAuth(*cfg, agent) {
		return "", secrets, nil
	}
	apiKey, err := config.ResolveAgentAPIKey(agent, env, projectEnv)
	if err != nil {
		return "", nil, err
	}
	return apiKey, config.CollectAPIKeySecrets(env, projectEnv, apiKey), nil
}

func probeCommandRunner(execute probeExecution, nonZeroFormat string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		roots, err := resolveProjectRoots()
		if err != nil {
			return err
		}
		root := roots.ConfigRoot
		result, exitCode, resultError, err := execute(cmd.Context(), root, filepath.Join(root, projectpaths.Working))
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			return err
		}
		// Keep the complete machine-readable result on stdout, then fail the
		// command when the provider or the capability validation failed.
		if exitCode != 0 || resultError != "" {
			return fmt.Errorf(nonZeroFormat, exitCode, resultError)
		}
		return nil
	}
}
