package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const showCommandName = "show"

func newShowCmd() *cobra.Command {
	var asJSON, rendered bool
	cmd := &cobra.Command{
		Use:   showCommandName,
		Short: "Show effective instructions, skills, and User Config offline",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			if rendered {
				requested, _, matches, err := versiondispatch.ReleaseSelectionForRoots(roots.ConfigRoot, roots.WorkspaceRoot, Version)
				if err != nil {
					return err
				}
				if !matches {
					if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Warning: offline preview uses al %s, but al sync selects %s. Generated instructions may differ.\n", Version, requested); err != nil {
						return err
					}
				}
			}
			project, err := sync.LoadSourcesForShow(cmd.Context(), sync.RealSystem{}, roots.ConfigRoot, roots.WorkspaceRoot)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if rendered {
				_, err = io.WriteString(out, sync.RenderAgentInstructions(roots.ConfigRoot, roots.WorkspaceRoot, project.Instructions))
				return err
			}
			report := newShowReport(project)
			if asJSON {
				return json.NewEncoder(out).Encode(report)
			}
			_, err = io.WriteString(out, report.summary())
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the effective configuration as JSON")
	cmd.Flags().BoolVar(&rendered, "rendered", false, "Print the AGENTS.md content that sync would generate")
	cmd.MarkFlagsMutuallyExclusive("json", "rendered")
	return cmd
}

type showReport struct {
	SchemaVersion int `json:"schema_version"`
	UserConfig    struct {
		Path   string `json:"path"`
		Status string `json:"status"`
	} `json:"user_config"`
	Instructions []showItem `json:"instructions"`
	Skills       []showItem `json:"skills"`
}

type showItem struct {
	Name   string       `json:"name"`
	Scope  config.Scope `json:"scope"`
	Source string       `json:"source"`
	Status string       `json:"status"`
}

func newShowItem(name string, scope config.Scope, imported bool, status string) showItem {
	source := "local"
	if imported {
		source = "imported"
	}
	return showItem{Name: name, Scope: scope, Source: source, Status: status}
}

func newShowReport(project *config.ProjectConfig) showReport {
	user := project.UserConfig
	r := showReport{SchemaVersion: 1, Instructions: []showItem{}, Skills: []showItem{}}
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
		r.Instructions = append(r.Instructions, newShowItem(i.Name, i.Scope, i.Imported, "active"))
	}
	for _, s := range project.Skills {
		r.Skills = append(r.Skills, newShowItem(s.Name, s.Scope, s.Imported, "active"))
	}
	r.Instructions = appendInactive(r.Instructions, user.ShadowedInstructions, user.ExcludedInstructions)
	r.Skills = appendInactive(r.Skills, user.ShadowedSkills, user.ExcludedSkills)
	return r
}

func appendInactive(items []showItem, shadowed []config.ShadowedItem, excluded []config.ExcludedItem) []showItem {
	for _, s := range shadowed {
		items = append(items, newShowItem(s.Name, config.ScopeUser, s.Imported, "shadowed"))
	}
	for _, e := range excluded {
		items = append(items, newShowItem(e.Name, config.ScopeUser, e.Imported, "excluded"))
	}
	return items
}

func (r showReport) summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "User Config: %s", r.UserConfig.Status)
	if r.UserConfig.Path != "" {
		fmt.Fprintf(&b, " (%s)", r.UserConfig.Path)
	}
	b.WriteByte('\n')
	section := func(title string, items []showItem) {
		fmt.Fprintf(&b, "\n%s:\n", title)
		for _, i := range items {
			fmt.Fprintf(&b, "  %s (%s, %s, %s)\n", i.Name, i.Scope, i.Source, i.Status)
		}
	}
	section("Instructions", r.Instructions)
	section("Skills", r.Skills)
	return b.String()
}
