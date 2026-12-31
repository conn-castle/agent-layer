package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestWriteVSCodeSettingsInvalidJSONCExtraTokensAfterRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vscodeDir := filepath.Join(root, ".vscode")
	if err := os.MkdirAll(vscodeDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	existing := "{\n  \"editor.tabSize\": 2\n}\n}\n"
	if err := os.WriteFile(filepath.Join(vscodeDir, "settings.json"), []byte(existing), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
		},
	}

	if err := writeVSCodeSettings(RealSystem{}, root, project); err == nil {
		t.Fatalf("expected error")
	}
}
