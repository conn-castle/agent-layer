package wizard

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// selectTavily enables the tavily default, which requires AL_TAVILY_API_KEY.
var selectTavily = selectByTitle(map[string][]string{messages.WizardEnableDefaultMCPServersTitle: {"tavily"}})

func TestRun_Secrets(t *testing.T) {
	const key = "AL_TAVILY_API_KEY"
	basic := basicAgentConfig()
	for _, tc := range []struct {
		name, config string
		env          string   // inherited process value of key
		inputs       []string // answers to successive secret prompts; all must be consumed
		// decline is the one confirm answered no; it must be shown.
		decline   string
		wantValue string // empty means the secret and server must not be written
		cancelled bool   // stops without syncing or changing config.toml
	}{
		{name: "entered", config: approveAllConfig(), inputs: []string{"my-token"}, wantValue: "my-token"},
		{name: "from env", config: basic, env: "env-token", wantValue: "env-token"},
		{
			name: "from env declined", config: basic,
			env:       "env-token",
			inputs:    []string{"manual-token"},
			decline:   fmt.Sprintf(messages.WizardEnvSecretFoundPromptFmt, key),
			wantValue: "manual-token",
		},
		{name: "blank disables server", config: basic, inputs: []string{""}},
		{
			name: "blank then retry", config: basic,
			inputs:    []string{"", "retry-token"},
			decline:   fmt.Sprintf(messages.WizardSecretMissingDisablePromptFmt, key, "tavily"),
			wantValue: "retry-token",
		},
		// A disabled *missing* default is never added, so skipping writes no tavily
		// block and must not leak the key or the "skip" sentinel into .env.
		{name: "skip disables server", config: basic, inputs: []string{"skip"}},
		{name: "cancel stops without apply", config: basic, inputs: []string{"cancel"}, cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.env)
			root := setupRunRepo(t, tc.config, "")

			inputCalls, declined, syncCalled := 0, false, false
			ui := &MockUI{
				MultiSelectFunc: selectTavily,
				ConfirmFunc: func(title string, value *bool) error {
					*value = title != tc.decline
					declined = declined || !*value
					return nil
				},
				SecretInputFunc: func(title string, value *string) error {
					require.Equal(t, "Enter AL_TAVILY_API_KEY (leave blank to skip)", title)
					require.Less(t, inputCalls, len(tc.inputs), "unexpected secret prompt")
					*value = tc.inputs[inputCalls]
					inputCalls++
					return nil
				},
			}

			require.NoError(t, Run(root, ui, recordSync(&syncCalled), ""))
			assert.Equal(t, len(tc.inputs), inputCalls)
			assert.Equal(t, tc.decline != "", declined)
			assert.Equal(t, !tc.cancelled, syncCalled)

			configTOML, env := readRepoFile(t, root, "config.toml"), readRepoFile(t, root, ".env")
			if tc.wantValue != "" {
				assert.Contains(t, env, key+"="+tc.wantValue)
			} else {
				assert.NotContains(t, configTOML, `id = "tavily"`)
				assert.NotContains(t, env, key)
				assert.NotContains(t, env, "skip")
			}
			if tc.cancelled {
				assert.Equal(t, tc.config, configTOML)
			}
		})
	}
}

func TestRun_SecretsExisting(t *testing.T) {
	t.Setenv("AL_TAVILY_API_KEY", "")
	const original = "export AL_TAVILY_API_KEY='stale-token' # mine\nAL_TAVILY_API_KEY=\"old-token\"\n"
	edited := strings.Replace(original, "old-token", "edited-token", 1)

	for _, override := range []bool{false, true} {
		root := setupRunRepo(t, basicAgentConfig(), original)
		envPath := filepath.Join(root, ".agent-layer", ".env")

		notes := map[string]string{}
		ui := &MockUI{
			NoteFunc:        func(title, body string) error { notes[title] = body; return nil },
			MultiSelectFunc: selectTavily,
			ConfirmFunc: func(title string, value *bool) error {
				switch title {
				case fmt.Sprintf(messages.WizardSecretAlreadySetPromptFmt, "AL_TAVILY_API_KEY"):
					*value = override
				case messages.WizardApplyChangesPrompt:
					*value = true
					return os.WriteFile(envPath, []byte(edited), 0600)
				}
				return nil
			},
			SecretInputFunc: func(title string, value *string) error {
				*value = "new-token"
				return nil
			},
		}

		require.NoError(t, Run(root, ui, syncOK, ""))

		envData := readRepoFile(t, root, ".env")
		summary, preview := notes[messages.WizardSummaryTitle], notes[messages.WizardRewritePreviewTitle]
		assert.Equal(t, override, strings.Contains(preview, ".agent-layer/.env (proposed)"))
		assert.Equal(t, override, strings.Contains(preview, "<redacted proposed>"))
		assert.NotContains(t, preview, "-token")
		if override {
			assert.Contains(t, summary, messages.WizardSummarySecretsHeader+"- AL_TAVILY_API_KEY\n")
			assert.Equal(t, "export AL_TAVILY_API_KEY=new-token\n", envData)
		} else {
			assert.Contains(t, summary, messages.WizardSummarySecretsHeader+messages.WizardSummaryNone)
			assert.Equal(t, edited, envData)
		}
	}
}
