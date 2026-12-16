package wizard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

func TestRun_ApprovalModeLabelUnknown(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		SelectFunc: func(title string, options []string, current *string) error {
			if title == "Approval Mode" {
				*current = "unknown-mode-label"
			}
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown approval mode selection")
}

func TestRun_SelectError_Approvals(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc: func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error {
			if title == "Approval Mode" {
				return errors.New("select error")
			}
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "select error")
}

func TestRun_ConfirmError_Apply(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc:        func(title, body string) error { return nil },
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardApplyChangesPrompt {
				return errors.New("apply confirm error")
			}
			*value = true
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "apply confirm error")
}

func TestRun_EnvFileReadError(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	// Create .env as a directory so ReadFile fails with permission-like error
	require.NoError(t, os.Mkdir(filepath.Join(configDir, ".env"), 0700))

	ui := &MockUI{
		NoteFunc:        func(title, body string) error { return nil },
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
}

func TestRun_EnvFileParseError(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	// Invalid env file content
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte("INVALID LINE WITHOUT EQUALS"), 0600))

	ui := &MockUI{
		NoteFunc:        func(title, body string) error { return nil },
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid env file")
}
