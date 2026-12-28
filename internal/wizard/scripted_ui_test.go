package wizard

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
)

func TestScriptedUIAppliesAnswersAndRequiresAllUsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	data := `{
  "select": {"Mode": "none"},
  "multi_select": {"Agents": ["claude"]},
  "confirm": {"Apply": true},
  "input": {"Model": "sonnet"},
  "secret_input": {"Secret": "token"}
}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}

	var output bytes.Buffer
	ui.out = &output

	selected := "all"
	if err := ui.Select("Mode", []string{"all", "none"}, &selected); err != nil {
		t.Fatalf("select: %v", err)
	}
	if selected != "none" {
		t.Fatalf("selected = %q, want none", selected)
	}
	multi := []string{"codex"}
	if err := ui.MultiSelect("Agents", []string{"claude", "codex"}, &multi); err != nil {
		t.Fatalf("multi-select: %v", err)
	}
	if len(multi) != 1 || multi[0] != "claude" {
		t.Fatalf("multi = %#v, want [claude]", multi)
	}
	confirm := false
	if err := ui.Confirm("Apply", &confirm); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if !confirm {
		t.Fatal("confirm = false, want true")
	}
	input := ""
	if err := ui.Input("Model", &input); err != nil {
		t.Fatalf("input: %v", err)
	}
	if input != "sonnet" {
		t.Fatalf("input = %q, want sonnet", input)
	}
	secret := ""
	if err := ui.SecretInput("Secret", &secret); err != nil {
		t.Fatalf("secret: %v", err)
	}
	if secret != "token" {
		t.Fatalf("secret = %q, want token", secret)
	}
	if err := ui.Note("Summary", "body"); err != nil {
		t.Fatalf("note: %v", err)
	}
	require.Contains(t, output.String(), "Summary\nbody\n")
	require.NotContains(t, output.String(), secret)
	if err := ui.AssertComplete(); err != nil {
		t.Fatalf("answers should be complete: %v", err)
	}
}

func TestScriptedUIMissingAnswerFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"confirm":{}}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	value := false
	err = ui.Confirm("Apply", &value)
	if err == nil || !strings.Contains(err.Error(), `missing confirm prompt "Apply"`) {
		t.Fatalf("expected missing answer error, got %v", err)
	}
	ui.answers.Confirm[messages.WizardInstallPrompt] = true
	root := t.TempDir()
	err = RunWithWriter(context.Background(), root, ui, nil, "0.0.0", &bytes.Buffer{})
	require.ErrorContains(t, err, "missing select")
	require.NoDirExists(t, filepath.Join(root, ".agent-layer"))
}

func TestRun_ScriptedDeclineInstallChecksUnusedAnswers(t *testing.T) {
	root := t.TempDir()
	ui := &ScriptedUI{answers: scriptedAnswers{Confirm: map[string]bool{messages.WizardInstallPrompt: false}}, used: map[string]struct{}{}}
	require.NoError(t, RunWithWriter(t.Context(), root, ui, nil, "0.0.0", &bytes.Buffer{}))
	ui.answers.Confirm[messages.WizardApplyChangesPrompt] = true
	err := RunWithWriter(t.Context(), root, ui, nil, "0.0.0", &bytes.Buffer{})
	require.ErrorContains(t, err, "unused prompt(s): [confirm: "+messages.WizardApplyChangesPrompt+"]")
	require.NoDirExists(t, filepath.Join(root, ".agent-layer"))
}

func TestScriptedUIAcceptsFullTitleBeforeStatusSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"multi_select":{"Features\n  Details for humans":["A"]}}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	selected := []string{}
	if err := ui.MultiSelect("Features\n  Details for humans"+cliSkillsStatusHeading+"\n  Import status", []string{"A", "B"}, &selected); err != nil {
		t.Fatalf("multi-select: %v", err)
	}
	if len(selected) != 1 || selected[0] != "A" {
		t.Fatalf("selected = %#v, want [A]", selected)
	}
	if err := ui.AssertComplete(); err != nil {
		t.Fatalf("answers should be complete: %v", err)
	}
}

func TestScriptedUIInvalidOptionFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"select":{"Mode":"bad"}}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	value := ""
	err = ui.Select("Mode", []string{"all", "none"}, &value)
	if err == nil || !strings.Contains(err.Error(), "not one of") {
		t.Fatalf("expected invalid option error, got %v", err)
	}
	ui.answers.Confirm = map[string]bool{messages.WizardInstallPrompt: true}
	ui.answers.Select = map[string]string{messages.WizardApprovalModeTitle: "bad"}
	root := t.TempDir()
	err = RunWithWriter(context.Background(), root, ui, nil, "0.0.0", &bytes.Buffer{})
	require.ErrorContains(t, err, "not one of")
	require.NoDirExists(t, filepath.Join(root, ".agent-layer"))
}

func TestRun_ScriptedBlankSecretStopsBeforeApply(t *testing.T) {
	t.Setenv("AL_CONTEXT7_API_KEY", "")
	root := t.TempDir()
	ui := &ScriptedUI{used: map[string]struct{}{}, answers: scriptedAnswers{
		Select: map[string]string{messages.WizardApprovalModeTitle: approvalModeLabels()[0]},
		MultiSelect: map[string][]string{messages.WizardEnableAgentsTitle: {},
			messages.WizardEnableCLISkillsTitle: {}, messages.WizardEnableDefaultMCPServersTitle: {"context7"},
		},
		Confirm: map[string]bool{messages.WizardInstallPrompt: true, messages.WizardStatuslinePrompt: false, messages.WizardEnableWarningsPrompt: false, messages.WizardApplyChangesPrompt: true,
			"No value provided for AL_CONTEXT7_API_KEY. Disable MCP server context7?": false},
		SecretInput: map[string]string{"Enter AL_CONTEXT7_API_KEY (leave blank to skip)": " \t "},
	}}
	err := RunWithWriter(context.Background(), root, ui, nil, "0.0.0", &bytes.Buffer{})
	require.ErrorContains(t, err, "wizard answers leave AL_CONTEXT7_API_KEY blank but decline disabling MCP server context7; provide a secret or confirm disabling the server")
	require.NotContains(t, ui.used, scriptedAnswerKey("confirm", messages.WizardEnableWarningsPrompt))
	require.NotContains(t, ui.used, scriptedAnswerKey("confirm", messages.WizardApplyChangesPrompt))
	require.NoDirExists(t, filepath.Join(root, ".agent-layer"))
}

func TestScriptedUILoadRejectsMultipleJSONValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"confirm":{}} {"confirm":{}}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	_, err := NewScriptedUIFromFile(path)
	if err == nil || !strings.Contains(err.Error(), "multiple JSON values") {
		t.Fatalf("expected multiple JSON values error, got %v", err)
	}
}

// TestScriptedUILoadTrailingGarbageSurfacesParseError guards the trailing-data
// branch: non-JSON content after the answer object must surface the underlying
// parse error to aid diagnosis, not be mislabeled as "multiple JSON values".
// Would fail if the branch dropped the real decode error.
func TestScriptedUILoadTrailingGarbageSurfacesParseError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"confirm":{}} not-json`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	_, err := NewScriptedUIFromFile(path)
	if err == nil {
		t.Fatal("expected trailing-data error, got nil")
	}
	if strings.Contains(err.Error(), "multiple JSON values") {
		t.Fatalf("trailing garbage must not be mislabeled as multiple JSON values: %v", err)
	}
	if !strings.Contains(err.Error(), "trailing data") || !strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("expected underlying parse error to be surfaced, got %v", err)
	}
}

// TestScriptedUILoadRejectsUnknownFields guards the DisallowUnknownFields decoder
// setting: a typo'd top-level key must fail loudly rather than be silently ignored.
// Would fail if the decoder stopped rejecting unknown fields.
func TestScriptedUILoadRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"selct":{"Mode":"none"}}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	_, err := NewScriptedUIFromFile(path)
	if err == nil || !strings.Contains(err.Error(), "decode wizard answers") {
		t.Fatalf("expected unknown-field decode error, got %v", err)
	}
}

// TestScriptedUILoadRejectsMalformedJSON guards the Decode error path: malformed
// JSON must surface a decode error rather than yield an empty answer set.
// Would fail if the decode error were swallowed.
func TestScriptedUILoadRejectsMalformedJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"confirm": `), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	_, err := NewScriptedUIFromFile(path)
	if err == nil || !strings.Contains(err.Error(), "decode wizard answers") {
		t.Fatalf("expected malformed JSON decode error, got %v", err)
	}
}

// TestScriptedUILoadMissingFileFails guards the os.ReadFile error path: a missing
// answer file must propagate a not-exist error, not be treated as empty answers.
func TestScriptedUILoadMissingFileFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.json")
	_, err := NewScriptedUIFromFile(path)
	if err == nil || !os.IsNotExist(err) {
		t.Fatalf("expected not-exist error, got %v", err)
	}
}

// TestScriptedUIMissingAnswersFailPerKind verifies each prompt kind reports a
// missing-answer error naming its own kind. Would fail if a handler returned a
// zero value (e.g. empty select) instead of erroring on an absent answer.
func TestScriptedUIMissingAnswersFailPerKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}

	selectValue := ""
	if err := ui.Select("Mode", []string{"a"}, &selectValue); err == nil ||
		!strings.Contains(err.Error(), `missing select prompt "Mode"`) {
		t.Fatalf("expected missing select error, got %v", err)
	}
	multi := []string{}
	if err := ui.MultiSelect("Agents", []string{"a"}, &multi); err == nil ||
		!strings.Contains(err.Error(), `missing multi_select prompt "Agents"`) {
		t.Fatalf("expected missing multi_select error, got %v", err)
	}
	confirm := true
	if err := ui.Confirm("Proceed", &confirm); err == nil ||
		!strings.Contains(err.Error(), `missing confirm prompt "Proceed"`) || !confirm {
		t.Fatalf("expected missing confirm error without assignment, got %v (value %v)", err, confirm)
	}
	input := ""
	if err := ui.Input("Model", &input); err == nil ||
		!strings.Contains(err.Error(), `missing input prompt "Model"`) {
		t.Fatalf("expected missing input error, got %v", err)
	}
	secret := ""
	if err := ui.SecretInput("Secret", &secret); err == nil ||
		!strings.Contains(err.Error(), `missing secret_input prompt "Secret"`) {
		t.Fatalf("expected missing secret_input error, got %v", err)
	}
}

// TestScriptedUIMultiSelectRejectsOptionNotAllowed verifies a multi-select value
// outside the offered options is rejected, naming the offending value. Would fail
// if MultiSelect applied arbitrary values without validating against options.
func TestScriptedUIMultiSelectRejectsOptionNotAllowed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, []byte(`{"multi_select":{"Agents":["claude","ghost"]}}`), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	selected := []string{}
	err = ui.MultiSelect("Agents", []string{"claude", "codex"}, &selected)
	if err == nil || !strings.Contains(err.Error(), `"ghost"`) || !strings.Contains(err.Error(), "not one of") {
		t.Fatalf("expected not-one-of error naming ghost, got %v", err)
	}
}

// TestScriptedUIInputAndSecretAcceptFirstLineTitle covers the short-title fallback
// in the string-answer lookup helper for Input and SecretInput: a multi-line prompt
// title must resolve to the answer keyed by its first line. Would fail if the
// fallback to firstScriptedTitleLine were removed.
func TestScriptedUIInputAndSecretAcceptFirstLineTitle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	data := `{"input":{"Model":"sonnet"},"secret_input":{"API key":"tok"}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}

	input := ""
	if err := ui.Input("Model\n  Which model to use", &input); err != nil {
		t.Fatalf("input: %v", err)
	}
	if input != "sonnet" {
		t.Fatalf("input = %q, want sonnet", input)
	}
	secret := ""
	if err := ui.SecretInput("API key\n  Paste it here", &secret); err != nil {
		t.Fatalf("secret: %v", err)
	}
	if secret != "tok" {
		t.Fatalf("secret = %q, want tok", secret)
	}
	if err := ui.AssertComplete(); err != nil {
		t.Fatalf("answers should be complete: %v", err)
	}
}

// TestScriptedUIUnusedAnswersDetectedAcrossAllKinds verifies AssertComplete reports
// untouched answers for every prompt kind, sorted. Would fail if a kind were dropped
// from the unused-prompt scan (e.g. select or input answers never flagged).
func TestScriptedUIUnusedAnswersDetectedAcrossAllKinds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.json")
	data := `{
  "select": {"Sel": "a"},
  "multi_select": {"Multi": ["a"]},
  "confirm": {"Conf": true},
  "input": {"In": "x"},
  "secret_input": {"Sec": "y"}
}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write answers: %v", err)
	}
	ui, err := NewScriptedUIFromFile(path)
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	err = ui.AssertComplete()
	if err == nil {
		t.Fatal("expected unused-prompt error, got nil")
	}
	for _, want := range []string{
		"select: Sel", "multi_select: Multi", "confirm: Conf", "input: In", "secret_input: Sec",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected unused error to mention %q, got %v", want, err)
		}
	}
}

type recordingModelUI struct {
	UI
	title string
}

func (ui *recordingModelUI) Select(title string, options []string, current *string) error {
	ui.title = title
	return ui.UI.Select(title, options, current)
}

func TestScriptedModelSelectionAcceptsExplicitValue(t *testing.T) {
	title := messages.WizardAntigravityModelTitle
	answers := scriptedAnswers{Select: map[string]string{title: "future-native-model"}}
	ui := &recordingModelUI{UI: &ScriptedUI{answers: answers, used: map[string]struct{}{}}}
	var value string
	require.NoError(t, selectModel(ui, nil, title, &value))
	require.Equal(t, title, ui.title)
	require.Equal(t, "future-native-model", value)
	require.NoError(t, ui.Script().AssertComplete())
}
