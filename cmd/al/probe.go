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
	probegrok "github.com/conn-castle/agent-layer/internal/probe/grok"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

type probeExecution func(context.Context, string, string, probe.Auth) (result any, exitCode int, resultError string, err error)

func newProbeCmd(deps cliDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   messages.ProbeUse,
		Short: messages.ProbeShort,
		Long:  messages.ProbeLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newProbeAntigravityCmd(deps))
	cmd.AddCommand(newProbeGrokCmd(deps))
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

func newProbeAntigravityCmd(deps cliDeps) *cobra.Command {
	return &cobra.Command{
		Use:   messages.ProbeAntigravityUse,
		Short: messages.ProbeAntigravityShort,
		Long:  messages.ProbeAntigravityLong,
		Args:  cobra.NoArgs,
		RunE: probeCommandRunner(deps, "antigravity", func(ctx context.Context, _, tmpRoot string, auth probe.Auth) (any, int, string, error) {
			result, err := deps.runAntigravityProbe(ctx, tmpRoot, auth)
			if err != nil {
				return nil, 0, "", err
			}
			return result, result.ExitCode, result.Error, nil
		}, messages.ProbeAntigravityNonZeroExitFmt),
	}
}

func newProbeGrokCmd(deps cliDeps) *cobra.Command {
	return &cobra.Command{
		Use:   messages.ProbeGrokUse,
		Short: messages.ProbeGrokShort,
		Long:  messages.ProbeGrokLong,
		Args:  cobra.NoArgs,
		RunE: probeCommandRunner(deps, "grok", func(ctx context.Context, root, tmpRoot string, auth probe.Auth) (any, int, string, error) {
			authHome := ""
			if auth.APIKey == "" {
				authHome = probegrok.PreferredAuthHome(root)
			}
			result, err := deps.runGrokProbe(ctx, tmpRoot, authHome, auth)
			if err != nil {
				return nil, 0, "", err
			}
			return result, result.ExitCode, result.Error, nil
		}, messages.ProbeGrokNonZeroExitFmt),
	}
}

func resolveProbeAuth(root, agent string) (probe.Auth, error) {
	paths := config.DefaultPaths(root)
	method, err := config.LoadAgentAuthMethod(paths.ConfigPath, agent)
	if err != nil {
		return probe.Auth{}, err
	}
	projectEnv, envErr := config.LoadEnv(paths.EnvPath)
	if method != config.AuthMethodAPIKey {
		// Subscription probes do not depend on .env; retain readable AL_* values
		// only so probe artifacts still redact them.
		return probe.Auth{ProjectEnv: projectEnv}, nil
	}
	if envErr != nil {
		return probe.Auth{}, envErr
	}
	apiKey, err := config.ResolveAPIKey(agent, os.Environ(), projectEnv)
	return probe.Auth{APIKey: apiKey, ProjectEnv: projectEnv}, err
}

func probeCommandRunner(deps cliDeps, agent string, execute probeExecution, nonZeroFormat string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		roots, err := resolveProjectRoots(deps)
		if err != nil {
			return err
		}
		root := roots.ConfigRoot
		auth, err := resolveProbeAuth(root, agent)
		if err != nil {
			return err
		}
		result, exitCode, resultError, err := execute(cmd.Context(), root, filepath.Join(root, projectpaths.Working), auth)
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
