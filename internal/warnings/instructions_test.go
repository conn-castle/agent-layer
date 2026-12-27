package warnings

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCheckInstructions_AgentsMD(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000

	// Create AGENTS.md with small content
	err := os.WriteFile(filepath.Join(tmpDir, "AGENTS.md"), []byte("small content"), 0600)
	require.NoError(t, err)

	warnings, _, err := CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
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

	// Generated instructions take precedence even if loading the sources failed.
	warnings, summary, err := CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, &InstructionFallback{Err: os.ErrNotExist})
	require.NoError(t, err)
	assert.Len(t, warnings, 1)
	assert.Equal(t, CodeInstructionsTooLarge, warnings[0].Code)
	assert.Equal(t, "AGENTS.md", warnings[0].Subject)
	assert.Equal(t, "AGENTS.md", summary.Subject)
	assert.Equal(t, EstimateTokens(string(largeContent)), summary.Tokens)
	assert.Positive(t, summary.Tokens)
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
	payload, _, err := getInstructionPayloadForWorkspace(t.Context(), tmpDir, tmpDir, nil)
	require.NoError(t, err)
	require.Equal(t, "part two\n\npart one", payload)
	warnings, _, err := CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	// Make file B huge
	largeContent := make([]byte, 20000)
	for i := range largeContent {
		largeContent[i] = 'b'
	}
	err = os.WriteFile(filepath.Join(instDir, "02_b.md"), largeContent, 0600)
	require.NoError(t, err)

	warnings, _, err = CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
	require.NoError(t, err)
	assert.Len(t, warnings, 1)
	assert.Equal(t, CodeInstructionsTooLarge, warnings[0].Code)
	assert.Equal(t, "local and imported", warnings[0].Subject)
}

func TestCheckInstructions_NoFiles(t *testing.T) {
	tmpDir := t.TempDir()
	threshold := 4000
	warnings, summary, err := CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
	require.NoError(t, err)
	assert.Empty(t, warnings)
	assert.Equal(t, 0, summary.Tokens)
	assert.Equal(t, "local and imported", summary.Subject)
}

func TestCheckInstructions_AgentsMDLookup(t *testing.T) {
	fallback := &InstructionFallback{Instructions: []config.InstructionFile{{Content: "fallback"}}}
	for kind, wantErr := range map[string]error{
		"missing": nil, "directory": fsutil.ErrNotRegularFile, "symlink loop": syscall.ELOOP,
		"fifo": fsutil.ErrNotRegularFile, "linked fifo": fsutil.ErrNotRegularFile,
	} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "AGENTS.md")
			var summary InstructionSummary
			check := func() (err error) {
				_, summary, err = CheckInstructionsContext(t.Context(), root, root, nil, fallback)
				return err
			}
			var err error
			switch kind {
			case "fifo", "linked fifo":
				err = testutil.BoundedFIFO(t, testutil.MakeFIFO(t, path, kind == "linked fifo"), check)
			case "directory":
				require.NoError(t, os.Mkdir(path, 0o700))
				err = check()
			case "symlink loop":
				require.NoError(t, os.Symlink(path, path))
				err = check()
			default:
				err = check()
			}
			if wantErr == nil {
				require.NoError(t, err)
				require.Equal(t, InstructionSummary{Tokens: EstimateTokens("fallback"), Subject: "local and imported"}, summary)
				return
			}
			require.ErrorIs(t, err, wantErr)
			require.ErrorContains(t, err, path)
		})
	}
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

	_, _, err = CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
	require.Error(t, err)
}

func TestCheckInstructions_UserConfigReadOnlyAndCancellation(t *testing.T) {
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
	warns, _, err := CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
	require.NoError(t, err)
	assert.Empty(t, warns)

	// Active User Config is composed read-only without creating sync.lock.
	xdg := t.TempDir()
	userDir := filepath.Join(xdg, "agent-layer")
	require.NoError(t, os.MkdirAll(filepath.Join(userDir, "instructions"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"big.md\"]\norder = 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "big.md"), make([]byte, 20000), 0o600))
	t.Setenv("XDG_CONFIG_HOME", xdg)

	_, summary, err := CheckInstructionsContext(t.Context(), tmpDir, tmpDir, nil, nil)
	require.NoError(t, err)
	assert.Greater(t, summary.Tokens, 4000)
	require.NoFileExists(t, projectlock.DirPath(userDir))

	// Benchmark isolation disables User Config.
	t.Setenv("AL_BENCHMARK_WORKSPACE", tmpDir)
	_, summary, err = CheckInstructionsContext(t.Context(), tmpDir, tmpDir, nil, nil)
	require.NoError(t, err)
	assert.Less(t, summary.Tokens, 100)

	// Pending User Config staging fails without mutating disk or creating sync.lock.
	t.Setenv("AL_BENCHMARK_WORKSPACE", "")
	staging := filepath.Join(userDir, "skills-imported", ".staging")
	require.NoError(t, os.MkdirAll(staging, 0o700))
	_, _, err = CheckInstructionsContext(t.Context(), tmpDir, tmpDir, &threshold, nil)
	require.ErrorContains(t, err, "unfinished User Config import transaction")
	var pending *config.UserConfigPendingStagingError
	require.ErrorAs(t, err, &pending)
	require.DirExists(t, pending.StagingDir)
	require.DirExists(t, staging)
	require.NoFileExists(t, projectlock.DirPath(userDir))

	require.NoError(t, projectlock.WithDirContext(t.Context(), projectlock.RealSystem{}, userDir, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		// A supplied snapshot or error must bypass this lock.
		fallback := &InstructionFallback{Instructions: []config.InstructionFile{{Content: "cached"}}}
		_, size, err := CheckInstructionsContext(ctx, tmpDir, tmpDir, nil, fallback)
		require.NoError(t, err)
		require.Equal(t, EstimateTokens("cached"), size.Tokens)
		fallback.Err = pending
		_, _, err = CheckInstructionsContext(ctx, tmpDir, tmpDir, nil, fallback)
		require.ErrorIs(t, err, pending)
		_, _, err = CheckInstructionsContext(ctx, tmpDir, tmpDir, &threshold, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		return nil
	}))
}
