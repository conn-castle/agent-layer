package agentdispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
)

func TestStateAPIsRejectMissingAndInvalidInputs(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"", "UPPER", "under_score", "../escape"} {
		if err := persistSession(root, Session{Name: name}); err == nil {
			t.Fatalf("persistSession accepted %q", name)
		}
	}
	if _, err := loadSession(root, "tiny-round-capacitor"); err == nil {
		t.Fatal("loadSession accepted a missing mapping")
	} else {
		requireDispatchExitCode(t, err, ExitUsage)
	}
	for _, id := range []string{"not-a-uuid", "11111111x1111-4111-8111-111111111111", "g111111-1111-4111-8111-111111111111"} {
		if err := dispatchcontract.ValidateUUID(id); err == nil {
			t.Fatalf("ValidateUUID accepted %q", id)
		}
	}
	if _, err := loadRunRecord(root, "11111111-1111-4111-8111-111111111111"); err == nil {
		t.Fatal("loadRunRecord accepted a missing record")
	} else {
		requireDispatchExitCode(t, err, ExitUsage)
	}
	now := time.Now().UTC()
	kinded := RunRecord{
		RunEvidence:   dispatchcontract.RunEvidence{ID: "11111111-1111-4111-8111-111111111111", State: dispatchStateFailed},
		RecoveryState: recoveryResumeRequired, CompletedAt: &now, FailureKind: FailureKindAuthRequired,
	}
	mustNoErr(t, validateRunRecord(kinded))
	// Future failure_kind values from newer binaries remain readable on failed runs.
	kinded.FailureKind = "quota_exceeded"
	mustNoErr(t, validateRunRecord(kinded))
	kinded.State = dispatchStateCompleted
	if err := validateRunRecord(kinded); err == nil || !strings.Contains(err.Error(), "failure kind") {
		t.Fatalf("completed run kept a failure kind: %v", err)
	}
	kinded.State, kinded.FailureKind = dispatchStateFailed, " auth_required "
	if err := validateRunRecord(kinded); err == nil || !strings.Contains(err.Error(), "failure kind") {
		t.Fatalf("whitespace-padded failure kind accepted: %v", err)
	}
}

func TestStateStorageReportsCorruptionAndFilesystemFailures(t *testing.T) {
	root := t.TempDir()
	if err := writeRunRecord(root, nil); err == nil {
		t.Fatal("writeRunRecord accepted nil")
	} else {
		requireDispatchExitCode(t, err, ExitConfig)
	}
	if err := writeRunRecord("/dev/null", &RunRecord{}); err == nil {
		t.Fatal("writeRunRecord accepted a non-directory")
	} else {
		requireDispatchExitCode(t, err, ExitConfig)
	}
	if _, err := newDispatchRun("/dev/null", AgentCodex, "version", "fresh"); err == nil {
		t.Fatal("newDispatchRun accepted a non-directory root")
	} else {
		requireDispatchExitCode(t, err, ExitConfig)
	}
	if err := writeJSONAtomic(filepath.Join("/dev/null", "state.json"), map[string]string{"x": "y"}); err == nil {
		t.Fatal("writeJSONAtomic accepted a non-directory parent")
	}
	if err := writeJSONAtomic(filepath.Join(root, "unsupported.json"), make(chan int)); err == nil {
		t.Fatal("writeJSONAtomic accepted unsupported JSON")
	}

	jsonPath := filepath.Join(root, "multiple.json")
	if err := os.WriteFile(jsonPath, []byte(`{} {}`), 0o600); err != nil {
		t.Fatalf("write multiple values: %v", err)
	}
	var decoded map[string]any
	if err := readJSON(jsonPath, &decoded); err == nil {
		t.Fatal("readJSON accepted multiple JSON values")
	}
	if _, err := listSessions("/dev/null"); err == nil {
		t.Fatal("listSessions accepted invalid root")
	} else {
		requireDispatchExitCode(t, err, ExitConfig)
	}
}

func TestStateHelpersDescribeSafeNameFacts(t *testing.T) {
	for version, generate := range map[byte]func() (string, error){'4': dispatchcontract.NewUUID, '7': dispatchcontract.NewUUIDv7} {
		if id, err := generate(); err != nil || id[14] != version {
			t.Fatalf("version %c UUID = %q, %v", version, id, err)
		} else if err := dispatchcontract.ValidateUUID(id); err != nil {
			t.Fatalf("generated UUID invalid: %v", err)
		}
	}
	if name, err := defaultDispatchNamePool().random(); err != nil || !validDispatchName(name) {
		t.Fatalf("random name = %q, %v", name, err)
	}
}
