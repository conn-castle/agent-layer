package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const inspectCommandName = "inspect"

func newInspectCmd(deps cliDeps) *cobra.Command {
	var asJSON, rendered bool
	cmd := &cobra.Command{
		Use:   inspectCommandName,
		Short: messages.InspectShort,
		Args: func(cmd *cobra.Command, args []string) error {
			err := cobra.NoArgs(cmd, args)
			if err != nil && len(args) == 1 {
				return fmt.Errorf(messages.InspectDispatchHintFmt, err)
			}
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots(deps)
			if err != nil {
				return err
			}
			if rendered {
				requested, _, matches, err := versiondispatch.ReleaseSelectionForRoots(roots.ConfigRoot, roots.WorkspaceRoot, deps.version)
				if err != nil {
					return err
				}
				if !matches {
					if _, err := fmt.Fprintf(cmd.ErrOrStderr(), messages.InspectVersionMismatchFmt, deps.version, requested); err != nil {
						return err
					}
				}
			}
			project, err := sync.LoadSourcesForInspect(cmd.Context(), roots.ConfigRoot, roots.WorkspaceRoot)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if rendered {
				_, err = io.WriteString(out, sync.RenderAgentInstructions(roots.ConfigRoot, roots.WorkspaceRoot, project.Instructions))
				return err
			}
			report := newInspectReport(project)
			if asJSON {
				return json.NewEncoder(out).Encode(report)
			}
			_, err = io.WriteString(out, report.summary())
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, messages.InspectJSONFlag)
	cmd.Flags().BoolVar(&rendered, "rendered", false, messages.InspectRenderedFlag)
	cmd.MarkFlagsMutuallyExclusive("json", "rendered")
	return cmd
}

type inspectReport struct {
	SchemaVersion int `json:"schema_version"`
	UserConfig    struct {
		Path   string `json:"path"`
		Status string `json:"status"`
	} `json:"user_config"`
	Instructions []inspectItem `json:"instructions"`
	Skills       []inspectItem `json:"skills"`
}

type inspectItem struct {
	Name   string       `json:"name"`
	Scope  config.Scope `json:"scope"`
	Source string       `json:"source"`
	Status string       `json:"status"`
}

func newInspectItem(name string, scope config.Scope, imported bool, status string) inspectItem {
	source := "local"
	if imported {
		source = "imported"
	}
	return inspectItem{Name: name, Scope: scope, Source: source, Status: status}
}

func newInspectReport(project *config.ProjectConfig) inspectReport {
	user := project.UserConfig
	r := inspectReport{SchemaVersion: 1, Instructions: []inspectItem{}, Skills: []inspectItem{}}
	if user.Path != "" {
		r.UserConfig.Path = config.UserPaths(user.Path).ConfigPath
	}
	switch {
	case user.DisabledByEnv:
		r.UserConfig.Status = "disabled_by_env"
	case user.DisabledByProject:
		r.UserConfig.Status = "disabled_by_project"
	case user.Active:
		r.UserConfig.Status = "active"
	default:
		r.UserConfig.Status = "missing"
	}
	for _, i := range project.Instructions {
		r.Instructions = append(r.Instructions, newInspectItem(i.Name, i.Scope, i.Imported, "active"))
	}
	for _, s := range project.Skills {
		r.Skills = append(r.Skills, newInspectItem(s.Name, s.Scope, s.Imported, "active"))
	}
	r.Instructions = appendInactive(r.Instructions, user.ShadowedInstructions, user.ExcludedInstructions)
	r.Skills = appendInactive(r.Skills, user.ShadowedSkills, user.ExcludedSkills)
	return r
}

func appendInactive(items []inspectItem, shadowed []config.ShadowedItem, excluded []config.ExcludedItem) []inspectItem {
	for _, s := range shadowed {
		items = append(items, newInspectItem(s.Name, config.ScopeUser, s.Imported, "shadowed"))
	}
	for _, e := range excluded {
		items = append(items, newInspectItem(e.Name, config.ScopeUser, e.Imported, "excluded"))
	}
	return items
}

func (r inspectReport) summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "User Config: %s", r.UserConfig.Status)
	if r.UserConfig.Path != "" {
		fmt.Fprintf(&b, " (%s)", r.UserConfig.Path)
	}
	b.WriteByte('\n')
	section := func(title string, items []inspectItem) {
		fmt.Fprintf(&b, "\n%s:\n", title)
		for _, i := range items {
			fmt.Fprintf(&b, "  %s (%s, %s, %s)\n", i.Name, i.Scope, i.Source, i.Status)
		}
	}
	section("Instructions", r.Instructions)
	section("Skills", r.Skills)
	return b.String()
}
