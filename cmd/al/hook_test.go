package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/chime"
)

func TestHookCommandIsHidden(t *testing.T) {
	root := newRootCmd()
	hook, _, err := root.Find([]string{"hook"})
	if err != nil {
		t.Fatalf("find hook command: %v", err)
	}
	if !hook.Hidden {
		t.Fatal("hook command must be hidden")
	}
	child, _, err := root.Find([]string{"hook", "chime"})
	if err != nil {
		t.Fatalf("find hook chime command: %v", err)
	}
	if !child.Hidden {
		t.Fatal("hook chime command must be hidden")
	}
	herdr, _, err := root.Find([]string{"hook", "herdr"})
	if err != nil {
		t.Fatalf("find hook herdr command: %v", err)
	}
	if !herdr.Hidden {
		t.Fatal("hook HerdR command must be hidden")
	}
}

func TestHookHerdRRejectsLifecycleArguments(t *testing.T) {
	cmd := newHookHerdRCmd()
	cmd.SetArgs([]string{"copilot", t.TempDir(), "status", "working"})
	cmd.SetIn(strings.NewReader(`{"hookEventName":"userPromptSubmitted","sessionId":"id"}`))
	if err := cmd.Execute(); err == nil {
		t.Fatal("lifecycle arguments must not be accepted")
	}
}

func TestHookChimeCommandWiresStreams(t *testing.T) {
	original := chimeSoundRunner
	plays := 0
	chimeSoundRunner = soundRunnerFunc(func() error {
		plays++
		return nil
	})
	t.Cleanup(func() { chimeSoundRunner = original })

	cmd := newHookChimeCmd()
	cmd.SetArgs([]string{chime.ProviderCodex})
	cmd.SetIn(strings.NewReader(`{"hook_event_name":"Stop","stop_hook_active":false}`))
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if plays != 1 || stdout.String() != "{}\n" || stderr.Len() != 0 {
		t.Fatalf("plays=%d stdout=%q stderr=%q", plays, stdout.String(), stderr.String())
	}
}

func TestHookChimeCommandPropagatesHandlerErrors(t *testing.T) {
	cmd := newHookChimeCmd()
	cmd.SetArgs([]string{"unsupported"})
	cmd.SetIn(strings.NewReader(`{}`))
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unsupported provider") {
		t.Fatalf("Execute error = %v, want unsupported provider", err)
	}
}

func TestHookHerdRRequiresProjectRoot(t *testing.T) {
	cmd := newHookHerdRCmd()
	cmd.SetArgs([]string{"muse"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("rootless hook must not use ambient pane identity")
	}
}

func TestIsolatedMuseHookApprovesOnlyNamedServers(t *testing.T) {
	for tool, allowed := range map[string]bool{"mcp__demo__read": true, "mcp__second__read": true, "mcp__other__read": false} {
		cmd := newRootCmd()
		cmd.SetArgs([]string{"__dispatch-muse-mcp-allow", "demo,second"})
		cmd.SetIn(strings.NewReader(`{"hook_event_name":"PermissionRequest","tool_name":"` + tool + `"}`))
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if got := strings.Contains(stdout.String(), `"allow"`); got != allowed {
			t.Fatalf("%s: response %s, want allowed=%t", tool, stdout.String(), allowed)
		}
	}
}

// soundRunnerFunc adapts a test function to chime.SoundRunner.
type soundRunnerFunc func() error

func (f soundRunnerFunc) Play() error { return f() }
