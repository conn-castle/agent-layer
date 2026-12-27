package wizard

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestRun_WithSecrets(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	// Config with no MCP servers, so 'tavily' is missing default
	initialConfig := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == "Enable Agents" {
				*selected = []string{}
			}
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		SecretInputFunc: func(title string, value *string) error {
			if title == "Enter AL_TAVILY_API_KEY (leave blank to skip)" {
				*value = "my-token"
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			// Confirm every prompt (apply, warnings, etc.).
			*value = true
			return nil
		},
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)

	// Verify .env
	envData, _ := os.ReadFile(filepath.Join(configDir, ".env"))
	assert.Contains(t, string(envData), `AL_TAVILY_API_KEY=my-token`)
}

func TestRun_SecretsExisting(t *testing.T) {
	const key = "AL_TAVILY_API_KEY"
	t.Setenv(key, "")
	// Make two catalog servers share one key.
	original := templates.ReadFunc
	templates.ReadFunc = func(path string) ([]byte, error) {
		data, err := original(path)
		return bytes.ReplaceAll(data, []byte("AL_CONTEXT7_API_KEY"), []byte(key)), err
	}
	t.Cleanup(func() { templates.ReadFunc = original })

	const env = "# search\nexport " + key + "='stale-token' # mine\n" + key + "=\"old-token\"\n"
	// Another process rotates the value while the wizard waits for confirmation.
	edited := strings.ReplaceAll(env, "old-token", "edited-token")
	for name, tc := range map[string]struct {
		override       bool
		summary        string
		wantEnv        string
		previewChanges bool
	}{
		"no override": {false, messages.WizardSummaryNone, edited, false},
		"override": {true, fmt.Sprintf(messages.WizardSummaryListItemFmt, key),
			"# search\nexport " + key + "=new-token\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root)
			envPath := filepath.Join(root, ".agent-layer", ".env")
			require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(basicAgentConfig()), 0600))
			require.NoError(t, os.WriteFile(envPath, []byte(env), 0600))

			notes := map[string]string{}
			overwritePrompts, warningsPrompts := 0, 0
			ui := &MockUI{
				NoteFunc: func(title, body string) error { notes[title] = body; return nil },
				MultiSelectFunc: func(title string, _ []string, selected *[]string) error {
					if title == messages.WizardEnableDefaultMCPServersTitle {
						*selected = []string{"context7", "tavily"}
					}
					return nil
				},
				ConfirmFunc: func(title string, value *bool) error {
					*value = true
					switch title {
					case fmt.Sprintf(messages.WizardSecretAlreadySetPromptFmt, key):
						overwritePrompts++
						*value = tc.override
					case messages.WizardEnableWarningsPrompt:
						if warningsPrompts++; warningsPrompts == 1 {
							return errWizardBack
						}
					case messages.WizardApplyChangesPrompt:
						return os.WriteFile(envPath, []byte(edited), 0600)
					}
					return nil
				},
				SecretInputFunc: func(_ string, value *string) error { *value = "new-token"; return nil },
			}
			require.NoError(t, Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, ""))

			assert.Equal(t, 1, overwritePrompts, "the answer must cover both servers and survive Esc")
			assert.Equal(t, 2, warningsPrompts)
			assert.Contains(t, notes[messages.WizardSummaryTitle], messages.WizardSummarySecretsHeader+tc.summary)
			preview := notes[messages.WizardRewritePreviewTitle]
			assert.Equal(t, tc.previewChanges, strings.Contains(preview, ".agent-layer/.env (proposed)"))
			assert.Equal(t, tc.previewChanges, strings.Contains(preview, "<redacted proposed>"))
			assert.NotContains(t, preview, "-token")
			got, err := os.ReadFile(envPath)
			require.NoError(t, err)
			assert.Equal(t, tc.wantEnv, string(got))
		})
	}
}

func TestRun_SecretFromEnv(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "env-token")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	require.NoError(t, err)

	envData, _ := os.ReadFile(filepath.Join(configDir, ".env"))
	assert.Contains(t, string(envData), `AL_TAVILY_API_KEY=env-token`)
}

func TestRun_SecretFromEnv_Declined(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "env-token")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	confirmCalls := 0
	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == fmt.Sprintf(messages.WizardEnvSecretFoundPromptFmt, "AL_TAVILY_API_KEY") {
				confirmCalls++
				*value = false
				return nil
			}
			*value = true
			return nil
		},
		SecretInputFunc: func(title string, value *string) error {
			*value = "manual-token"
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	require.NoError(t, err)

	envData, _ := os.ReadFile(filepath.Join(configDir, ".env"))
	assert.Contains(t, string(envData), `AL_TAVILY_API_KEY=manual-token`)
}

func TestRun_SecretBlank_DisableMCP(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	secretInputCalls := 0
	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			*value = true // Yes to all confirms including disable
			return nil
		},
		SecretInputFunc: func(title string, value *string) error {
			secretInputCalls++
			*value = "" // Leave blank
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	require.NoError(t, err)
	assert.Equal(t, 1, secretInputCalls)
}

func TestRun_SecretBlank_Retry(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	secretInputCalls := 0
	confirmCalls := 0
	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == fmt.Sprintf(messages.WizardSecretMissingDisablePromptFmt, "AL_TAVILY_API_KEY", "tavily") {
				confirmCalls++
				*value = false
				return nil
			}
			*value = true
			return nil
		},
		SecretInputFunc: func(title string, value *string) error {
			secretInputCalls++
			if secretInputCalls == 1 {
				*value = "" // First try blank
			} else {
				*value = "retry-token" // Second try with value
			}
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	require.NoError(t, err)
	assert.Equal(t, 2, secretInputCalls)

	envData, _ := os.ReadFile(filepath.Join(configDir, ".env"))
	assert.Contains(t, string(envData), `AL_TAVILY_API_KEY=retry-token`)
}

func TestRun_SecretInputSkip_DisablesServer(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0o600))

	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
		SecretInputFunc: func(title string, value *string) error {
			*value = "skip"
			return nil
		},
	}

	err := Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	require.NoError(t, err)

	configData, err := os.ReadFile(filepath.Join(configDir, "config.toml"))
	require.NoError(t, err)
	// tavily is an absent default that the user selected, but skipping its required
	// secret sets EnabledMCPServers[tavily] = false. A disabled *missing* default is
	// never added, so no tavily block is written. The user can re-enable it later by
	// re-running the wizard and supplying the secret.
	assert.NotContains(t, string(configData), `id = "tavily"`)

	// The skipped secret must not leak into .env: neither the key nor the "skip"
	// sentinel should be persisted.
	envData, err := os.ReadFile(filepath.Join(configDir, ".env"))
	require.NoError(t, err)
	assert.NotContains(t, string(envData), "AL_TAVILY_API_KEY")
	assert.NotContains(t, string(envData), "skip")
}

func TestRun_SecretInputCancel_StopsWithoutApply(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "")
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	validConfig := basicAgentConfig()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0o600))

	syncCalled := false
	ui := &MockUI{
		NoteFunc:   func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"tavily"}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
		SecretInputFunc: func(title string, value *string) error {
			*value = "cancel"
			return nil
		},
	}

	originalConfig, err := os.ReadFile(filepath.Join(configDir, "config.toml"))
	require.NoError(t, err)
	err = Run(root, ui, func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}, "")
	require.NoError(t, err)
	assert.False(t, syncCalled)

	updatedConfig, err := os.ReadFile(filepath.Join(configDir, "config.toml"))
	require.NoError(t, err)
	assert.Equal(t, string(originalConfig), string(updatedConfig))
}
