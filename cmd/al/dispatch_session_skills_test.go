package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/clients"
)

func TestDispatchCLISessionSkillsFlagsAndOptions(t *testing.T) {
	root := newReservationTestRepo(t, "")
	t.Setenv("AL_NO_NETWORK", "1")
	t.Setenv(clients.EnvDispatchActive, "0")
	t.Setenv(clients.EnvDispatchMaxDepth, "")
	skillDir := filepath.Join(root, ".agent-layer", "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: alpha\ndescription: alpha\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. `al dispatch options` advertises session_skills.supported for all 5 providers.
	cmd := newDispatchCmd(defaultCLIDeps())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"options"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("al dispatch options: %v (stderr=%s)", err, stderr.String())
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &options); err != nil {
		t.Fatalf("decode options JSON: %v", err)
	}
	if len(options) != 4 || string(options["approvals_mode"]) != `"all"` || options["agents"] == nil || options["reservations"] == nil ||
		!strings.HasPrefix(string(options["sandboxes"]), `{"host":{"supported":true},"isolated":{"supported":`) {
		t.Fatalf("expected only approvals_mode, agents, reservations, and sandboxes in dispatch options: %s", stdout.Bytes())
	}
	var agents []agentdispatch.AgentOption
	if err := json.Unmarshal(options["agents"], &agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) != 5 {
		t.Fatalf("expected 5 agents, got %d", len(agents))
	}
	for _, agent := range agents {
		if !agent.SessionSkills.Supported || agent.SessionSkills.Reason != "" {
			t.Errorf("options[%s].session_skills = %+v, want supported=true", agent.Agent, agent.SessionSkills)
		}
	}

	// 2. CLI validation cases fail fast with ExitUsage before touching providers.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"mutually-exclusive", []string{"start", "--agent", "codex", "--no-skills", "--allow-skill", "alpha", "--prompt", "hi"}, "cannot be combined"},
		{"blank-allow", []string{"start", "--agent", "codex", "--allow-skill", "", "--prompt", "hi"}, "must not be empty"},
		{"duplicate-allow", []string{"start", "--agent", "codex", "--allow-skill", "alpha", "--allow-skill", "alpha", "--prompt", "hi"}, "duplicate"},
		{"unknown-allow", []string{"start", "--agent", "codex", "--allow-skill", "nope", "--prompt", "hi"}, "unknown allowed skill"},
		{"excluded-skill", []string{"start", "--agent", "codex", "--no-skills", "--skill", "alpha", "--prompt", "hi"}, "cannot be used"},
	} {
		_, stderrText, code := runDispatchCLI(t, tc.args...)
		if code != agentdispatch.ExitUsage || !strings.Contains(stderrText, tc.want) {
			t.Errorf("%s: exit=%d stderr=%q, want ExitUsage containing %q", tc.name, code, stderrText, tc.want)
		}
	}
}
