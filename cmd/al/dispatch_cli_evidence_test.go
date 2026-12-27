package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

func writeCLIDispatchRun(t *testing.T, root, id, handle string, fields map[string]any) (string, string) {
	t.Helper()
	dir := filepath.Join(root, projectpaths.Runs, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	answer, events := filepath.Join(dir, "result.md"), filepath.Join(dir, "provider.events")
	record := map[string]any{
		"id": id, "name": handle, "agent": "codex", "provider_version": "0.144.1",
		"mode": "fresh", "state": "pending", "recovery_state": "retry_safe", "revision": 1,
		"started_at": now, "updated_at": now, "answer_path": answer,
		"stdout_path": filepath.Join(dir, "provider.stdout"), "stderr_path": filepath.Join(dir, "provider.stderr"),
		"events_path": events, "launch_protocol": "intent-before-start", "termination_confirmed": false,
	}
	for k, v := range fields {
		record[k] = v
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dispatch.json"), append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return answer, events
}

func TestDispatchInspectAndOutputCLIAddressInvocationID(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatal(err)
	}
	id := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	_, events := writeCLIDispatchRun(t, root, id, "tiny-round-capacitor", map[string]any{"provider_launch_intent": true})
	if err := os.WriteFile(events, []byte("cli-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	inspect := newDispatchInspectCmd()
	var inspectOut bytes.Buffer
	inspect.SetOut(&inspectOut)
	inspect.SetArgs([]string{id})
	if err := inspect.Execute(); err != nil {
		t.Fatalf("al dispatch inspect: %v", err)
	}
	if !bytes.Contains(inspectOut.Bytes(), []byte(id)) {
		t.Fatalf("inspect CLI omitted invocation id: %s", inspectOut.Bytes())
	}
	var inspected struct {
		InvocationID string `json:"invocation_id"`
	}
	if err := json.Unmarshal(inspectOut.Bytes(), &inspected); err != nil {
		t.Fatalf("inspect CLI JSON: %v", err)
	}
	if inspected.InvocationID != id || bytes.Contains(inspectOut.Bytes(), []byte("launch_protocol")) {
		t.Fatalf("inspect CLI = %#v", inspected)
	}

	output := newDispatchOutputCmd()
	var outputOut bytes.Buffer
	output.SetOut(&outputOut)
	output.SetArgs([]string{id, "--artifact", "events"})
	if err := output.Execute(); err != nil {
		t.Fatalf("al dispatch output: %v", err)
	}
	var retrieved struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(outputOut.Bytes(), &retrieved); err != nil {
		t.Fatalf("output CLI JSON: %v", err)
	}
	if retrieved.Content != "cli-bytes" {
		t.Fatalf("output CLI = %#v", retrieved)
	}
	for _, flags := range [][]string{{"--offset", "4"}, {"--tail"}} {
		paged := newDispatchOutputCmd()
		var out bytes.Buffer
		paged.SetOut(&out)
		paged.SetArgs(append([]string{id, "--artifact", "events"}, flags...))
		if err := paged.Execute(); err != nil {
			t.Fatal(err)
		}
		var page struct {
			Content    string `json:"content"`
			Offset     int64  `json:"offset"`
			NextOffset int64  `json:"next_offset"`
		}
		if err := json.Unmarshal(out.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		want := "cli-bytes"
		if flags[0] == "--offset" {
			want = "bytes"
		}
		if page.Content != want || page.NextOffset != 9 {
			t.Fatalf("page=%#v", page)
		}
	}

}

func TestDispatchOutputRequiresArtifactFlag(t *testing.T) {
	output := newDispatchOutputCmd()
	output.SetOut(io.Discard)
	output.SetErr(io.Discard)
	output.SetArgs([]string{"tiny-round-capacitor"})
	err := output.Execute()
	if err == nil {
		t.Fatal("output accepted a missing --artifact flag")
	}
	if !strings.Contains(err.Error(), `required flag(s) "artifact" not set`) {
		t.Fatalf("output missing artifact error = %v", err)
	}
}

func TestDispatchWaitAndCancelCLIJSONAndExitCodes(t *testing.T) {
	root := newReservationTestRepo(t, "")
	t.Setenv("AL_DISPATCH_ACTIVE", "0")
	t.Setenv("AL_DISPATCH_MAX_DEPTH", "")
	now := time.Now().UTC().Format(time.RFC3339Nano)

	completedID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	completedAnswer, _ := writeCLIDispatchRun(t, root, completedID, "small-round-diode", map[string]any{
		"state": "completed", "recovery_state": "resume_required", "completed_at": now,
		"launch_fenced": true, "termination_confirmed": true, "termination_confirmed_at": now,
	})
	if err := os.WriteFile(completedAnswer, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	failedID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	writeCLIDispatchRun(t, root, failedID, "tall-flat-coil", map[string]any{
		"state": "failed", "recovery_state": "acceptance_unknown", "completed_at": now,
		"terminal_reason": "auth expired", "terminal_exit_code": agentdispatch.ExitUnavailable,
		"launch_fenced": true, "termination_confirmed": true, "termination_confirmed_at": now,
	})

	for _, tc := range []struct {
		name       string
		args       []string
		wantCode   int
		wantState  string
		wantErr    string
		wantPath   string
		wantMet    bool
		wantStderr string
	}{
		{"wait completed", []string{"wait", completedID}, 0, "completed", "", completedAnswer, true, ""},
		{"wait failed terminal", []string{"wait", failedID}, agentdispatch.ExitUnavailable, "failed", "auth expired", "", true, "auth expired"},
		{"wait termination_confirmed failed", []string{"wait", failedID, "--condition", "termination_confirmed"}, 0, "failed", "auth expired", "", true, ""},
		{"cancel completed refused", []string{"cancel", completedID}, agentdispatch.ExitUnavailable, "", "", "", false, "already completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, stderr, code := runDispatchCLI(t, tc.args...)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, tc.wantCode, stderr)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr, tc.wantStderr) {
				t.Fatalf("stderr = %q, want %q", stderr, tc.wantStderr)
			}
			if tc.wantState == "" {
				if got.State != "" {
					t.Fatalf("unexpected stdout JSON: %+v", got)
				}
				return
			}
			if got.State != tc.wantState || got.Error != tc.wantErr || got.ResultPath != tc.wantPath ||
				got.ConditionMet == nil || *got.ConditionMet != tc.wantMet {
				t.Fatalf("CLI JSON = %+v", got)
			}
		})
	}
}
