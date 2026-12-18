package warnings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckInstructions_AgentsMD(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000

	// Create AGENTS.md with small content
	err := os.WriteFile(filepath.Join(tmpDir, "AGENTS.md"), []byte("small content"), 0600)
	require.NoError(t, err)

	warnings, err := CheckInstructions(tmpDir, &threshold)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	// Create AGENTS.md with large content
	// Need > 4000 tokens. 4000 tokens ~= 12000 bytes (very roughly).
	// Let's make it 20000 bytes to be safe.
	largeContent := make([]byte, 20000)
	for i := range largeContent {
		largeContent[i] = 'a'
	}
	err = os.WriteFile(filepath.Join(tmpDir, "AGENTS.md"), largeContent, 0600)
	require.NoError(t, err)

	warnings, err = CheckInstructions(tmpDir, &threshold)
	require.NoError(t, err)
	assert.Len(t, warnings, 1)
	assert.Equal(t, CodeInstructionsTooLarge, warnings[0].Code)
	assert.Equal(t, "AGENTS.md", warnings[0].Subject)
}

func TestCheckInstructions_Fallback(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000
	instDir := filepath.Join(tmpDir, ".agent-layer", "instructions")
	err := os.MkdirAll(instDir, 0700)
	require.NoError(t, err)

	// file A
	err = os.WriteFile(filepath.Join(instDir, "01_a.md"), []byte("part one"), 0600)
	require.NoError(t, err)
	// file B
	err = os.WriteFile(filepath.Join(instDir, "02_b.md"), []byte("part two"), 0600)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".agent-layer", "config.toml"), []byte("[[instructions.local]]\nselectors = [\"02_b.md\"]\norder = 0\n[[instructions.local]]\nselectors = [\"01_a.md\"]\norder = 10\n"), 0o600))
	payload, _, err := getInstructionPayload(tmpDir)
	require.NoError(t, err)
	require.Equal(t, "part two\n\npart one", payload)
	warnings, err := CheckInstructions(tmpDir, &threshold)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	// Make file B huge
	largeContent := make([]byte, 20000)
	for i := range largeContent {
		largeContent[i] = 'b'
	}
	err = os.WriteFile(filepath.Join(instDir, "02_b.md"), largeContent, 0600)
	require.NoError(t, err)

	warnings, err = CheckInstructions(tmpDir, &threshold)
	require.NoError(t, err)
	assert.Len(t, warnings, 1)
	assert.Equal(t, CodeInstructionsTooLarge, warnings[0].Code)
	assert.Equal(t, "local and imported", warnings[0].Subject)
}

func TestMeasureInstructions_ReportsTokensAndSubject(t *testing.T) {
	tmpDir := t.TempDir()
	content := make([]byte, 3000)
	for i := range content {
		content[i] = 'a'
	}
	err := os.WriteFile(filepath.Join(tmpDir, "AGENTS.md"), content, 0600)
	require.NoError(t, err)

	tokens, subject, err := MeasureInstructions(tmpDir)
	require.NoError(t, err)
	assert.Equal(t, "AGENTS.md", subject)
	assert.Equal(t, EstimateTokens(string(content)), tokens)
	assert.Positive(t, tokens)
}

func TestMeasureInstructions_NoFilesReturnsZero(t *testing.T) {
	tmpDir := t.TempDir()
	tokens, subject, err := MeasureInstructions(tmpDir)
	require.NoError(t, err)
	assert.Equal(t, 0, tokens)
	assert.Equal(t, "local and imported", subject)
}

func TestCheckInstructions_Disabled(t *testing.T) {
	tmpDir := t.TempDir()
	largeContent := make([]byte, 20000)
	for i := range largeContent {
		largeContent[i] = 'a'
	}
	err := os.WriteFile(filepath.Join(tmpDir, "AGENTS.md"), largeContent, 0600)
	require.NoError(t, err)

	warnings, err := CheckInstructions(tmpDir, nil)
	require.NoError(t, err)
	assert.Empty(t, warnings)
}

func TestCheckInstructions_NoFiles(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000
	warnings, err := CheckInstructions(tmpDir, &threshold)
	require.NoError(t, err)
	assert.Empty(t, warnings)
}

func TestCheckInstructions_AgentsMDReadError(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000
	agentsPath := filepath.Join(tmpDir, "AGENTS.md")

	// Create a directory with the same name to cause ReadFile to fail
	err := os.Mkdir(agentsPath, 0700)
	require.NoError(t, err)

	_, err = CheckInstructions(tmpDir, &threshold)
	require.Error(t, err)
}

func TestCheckInstructions_InstructionsDirReadError(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000
	instDir := filepath.Join(tmpDir, ".agent-layer", "instructions")

	// Create a file instead of a directory to cause ReadDir to fail
	err := os.MkdirAll(filepath.Join(tmpDir, ".agent-layer"), 0700)
	require.NoError(t, err)
	err = os.WriteFile(instDir, []byte("not a directory"), 0600)
	require.NoError(t, err)

	_, err = CheckInstructions(tmpDir, &threshold)
	require.Error(t, err)
}

func TestCheckInstructions_UnresolvableUserConfigDirSucceeds(t *testing.T) {
	tmpDir := t.TempDir()
	instDir := filepath.Join(tmpDir, ".agent-layer", "instructions")
	require.NoError(t, os.MkdirAll(instDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".agent-layer", "config.toml"), []byte(`
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(instDir, "00_rules.md"), []byte("project rules\n"), 0o600))

	t.Setenv("AL_NO_USER_CONFIG", "")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")

	threshold := 4000
	warns, err := CheckInstructions(tmpDir, &threshold)
	require.NoError(t, err)
	assert.Empty(t, warns)

	// Benchmark isolation disables User Config; pending User Config staging fails without mutating.
	xdg := t.TempDir()
	userDir := filepath.Join(xdg, "agent-layer")
	require.NoError(t, os.MkdirAll(filepath.Join(userDir, "instructions"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"big.md\"]\norder = 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "big.md"), []byte(string(make([]byte, 20000))), 0o600))
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("AL_BENCHMARK_WORKSPACE", tmpDir)
	benchTokens, _, err := MeasureInstructions(tmpDir)
	require.NoError(t, err)
	assert.Less(t, benchTokens, 100)

	t.Setenv("AL_BENCHMARK_WORKSPACE", "")
	staging := filepath.Join(userDir, "skills-imported", ".staging")
	require.NoError(t, os.MkdirAll(staging, 0o700))
	_, _, err = MeasureInstructions(tmpDir)
	require.ErrorContains(t, err, "unfinished User Config import transaction")
	require.DirExists(t, staging)
}
