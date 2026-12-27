package probe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

func TestCreateDirAvoidsSecondLevelCollisions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing-root")
	probedAt := time.Date(2026, 5, 22, 3, 46, 18, 0, time.UTC)

	first, err := CreateDir(root, "grok", probedAt)
	if err != nil {
		t.Fatalf("create first probe dir: %v", err)
	}
	second, err := CreateDir(root, "grok", probedAt)
	if err != nil {
		t.Fatalf("create second probe dir: %v", err)
	}

	if first == second {
		t.Fatalf("expected unique probe dirs, got %s twice", first)
	}
	for _, path := range []string{first, second} {
		if !strings.HasPrefix(filepath.Base(path), "probe-grok-20260522T034618Z-") {
			t.Fatalf("probe dir %s does not carry the provider and timestamp", path)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat probe dir %s: %v", path, err)
		}
		if !info.IsDir() {
			t.Fatalf("expected probe path to be a directory: %s", path)
		}
	}
}

func TestExitCode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := ExitCode(nil); got != 0 {
		t.Fatalf("success exit code = %d", got)
	}
	// Cancellation captured during execution wins over other errors.
	if got := ExitCode(errors.Join(ctx.Err(), errors.New("cancelled"))); got != 124 {
		t.Fatalf("cancelled exit code = %d", got)
	}
	if got := ExitCode(context.DeadlineExceeded); got != 124 {
		t.Fatalf("deadline exit code = %d", got)
	}
	err := exec.Command("/bin/sh", "-c", "exit 7").Run()
	if got := ExitCode(err); got != 7 {
		t.Fatalf("process exit code = %d, err %v", got, err)
	}
	if got := ExitCode(errors.New("launch")); got != -1 {
		t.Fatalf("launch exit code = %d", got)
	}
}

func TestCreateStagingDirEscapesRepoTMPDIR(t *testing.T) {
	repo := t.TempDir()
	working := filepath.Join(repo, ".agent-layer", "working")
	if err := os.MkdirAll(working, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "working-link")
	if err := os.Symlink(working, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(repo, ".agent-layer", "worktrees", "task")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: elsewhere\n"), 0o600))
	for _, tmpRoot := range []string{working, nested} {
		for _, tmp := range []string{working, repo, alias} {
			t.Setenv("TMPDIR", tmp)
			stageDir, err := CreateStagingDir("grok", tmpRoot)
			if err != nil {
				t.Fatalf("CreateStagingDir(%q) with TMPDIR=%q: %v", tmpRoot, tmp, err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(stageDir) })
			if projectpaths.Contains(providerhome.ResolvePath(repo), providerhome.ResolvePath(stageDir)) {
				t.Fatalf("stageDir %q stayed inside repo %q when TMPDIR=%q", stageDir, repo, tmp)
			}
		}
	}

	require.NoError(t, os.Symlink("missing", filepath.Join(repo, ".git")))
	_, err := CreateStagingDir("grok", working)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestBoundedOutput(t *testing.T) {
	_, err := NewOutput("Grok", 1)
	require.Error(t, err)
	const key = "fixture+key=secret-123456"
	secrets := []string{"fixture", key, "xy"}
	for _, tc := range []struct{ first, last, want string }{
		{"12345678", "901234567890123456789012", "12345678901234567890123456789012"},
		{"fixture", "+key=secret-123456", "[REDACTED]"},
		{"fixture%2Bkey", "%3Dsecret-123456 more", "[REDACTED]..."},
		{"1234567890123456789" + key[:3], key[3:] + "PAST_CUTOFF", "1234567890123456789[REDACTED]..."},
		{"123456789012345678901234567", key, "123456789012345678901234567[R..."},
		{"xyxy", "xyxy", "[REDACTED][REDACTED][REDACTED..."},
	} {
		out := boundedOutput{limit: 32}
		for _, chunk := range []string{tc.first, tc.last} {
			buf := []byte(chunk)
			n, err := out.Write(buf)
			require.NoError(t, err)
			require.Equal(t, len(buf), n)
			clear(buf)
		}
		require.Equal(t, tc.want, string(out.redact("...", secrets)))
		require.Equal(t, tc.want, string(out.redact("...", secrets)))
	}

	// Preserve leading/trailing whitespace in expanded forms (e.g. %20end%20 -> " end ").
	const encodedSpace = "%20end%20"
	_, envSecrets := Auth{APIKey: encodedSpace}.Environment()
	out, err := NewOutput("Grok", 128)
	require.NoError(t, err)
	_, err = out.Stdout.Write([]byte(`{"type":"end"} and ` + encodedSpace + ` and  end `))
	require.NoError(t, err)
	gotOut, _ := out.Redacted(envSecrets)
	require.Equal(t, `{"type":"end"} and [REDACTED] and [REDACTED]`, string(gotOut))
}

func TestDetectVersionRedactsAndRejectsExpansionOverflow(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-cli")
	script := "#!/bin/sh\n" +
		"if [ \"$TEST_MODE\" = expand ]; then s=\"xy\"; i=0; while [ \"$i\" -lt 13 ]; do s=\"$s$s\"; i=$((i + 1)); done; printf '%s' \"$s\"; exit 0; fi\n" +
		"echo 'cli 1.0 secret-val'\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o700)) // #nosec G306 -- test stub.

	require.Equal(t, "cli 1.0 [REDACTED]", DetectVersion(t.Context(), bin, []string{"secret-val"}))
	t.Setenv("TEST_MODE", "expand")
	require.Empty(t, DetectVersion(t.Context(), bin, []string{"xy"}))
}
