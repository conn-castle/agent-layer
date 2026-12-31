package wizard

import (
	"context"
	"io"
	"os"

	"github.com/conn-castle/agent-layer/internal/config"
)

// Run starts the interactive wizard.
// pinVersion is written to .agent-layer/al.version when install is needed.
func Run(root string, ui UI, runSync SyncFunc, pinVersion string) error {
	return RunWithWriter(context.Background(), root, ui, runSync, pinVersion, os.Stdout)
}

func promptWizardFlow(root string, ui UI, choices *Choices) error {
	return newRunner().runPrompts(context.Background(), &config.ProjectConfig{Root: root}, ui, choices, io.Discard)
}

// Mock wizard runs must never launch installed providers.
func init() { _ = os.Setenv("AL_NO_NETWORK", "1") }
