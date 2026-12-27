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
	for _, tmp := range []string{working, repo, alias} {
		t.Setenv("TMPDIR", tmp)
		stageDir, err := CreateStagingDir("grok", working)
		if err != nil {
			t.Fatalf("CreateStagingDir(TMPDIR=%q): %v", tmp, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stageDir) })
		if projectpaths.Contains(providerhome.ResolvePath(repo), providerhome.ResolvePath(stageDir)) {
			t.Fatalf("stageDir %q stayed inside repo %q when TMPDIR=%q", stageDir, repo, tmp)
		}
	}
}

func TestBoundedOutput(t *testing.T) {
	marker := TruncationMarker("Antigravity")
	if _, err := NewBoundedOutput(len(marker)-1, marker); err == nil {
		t.Fatal("expected error when limit is smaller than marker")
	}

	const rawKey, escapedKey = "fixture+key=secret-123456", "fixture%2Bkey%3Dsecret-123456"
	const limit = 128
	prefixLimit := limit - len(marker)

	cases := []struct {
		name      string
		limit     int
		marker    string
		secrets   []string
		chunks    []string
		wantTrunc bool
		wantExact string
		wantHas   []string
		wantNo    []string
	}{
		{
			name:      "exact limit",
			limit:     16,
			chunks:    []string{"01234567", "89abcdef"},
			wantExact: "0123456789abcdef",
		},
		{
			name:      "raw secret crossing cutoff across writes",
			limit:     limit,
			marker:    marker,
			secrets:   []string{rawKey},
			chunks:    []string{strings.Repeat("a", prefixLimit-12) + rawKey[:12], rawKey[12:] + strings.Repeat("b", 1024)},
			wantTrunc: true,
			wantHas:   []string{"[REDACTED]", marker},
			wantNo:    []string{rawKey, rawKey[:12], rawKey[12:]},
		},
		{
			name:      "placeholder straddling cutoff leaks no secret prefix",
			limit:     limit,
			marker:    marker,
			secrets:   []string{rawKey},
			chunks:    []string{strings.Repeat("a", prefixLimit-4) + rawKey[:8], rawKey[8:] + strings.Repeat("b", 512)},
			wantTrunc: true,
			wantHas:   []string{marker},
			wantNo:    []string{rawKey, rawKey[:4], rawKey[8:]},
		},
		{
			name:      "escaped secret crossing cutoff in small chunks",
			limit:     limit,
			marker:    marker,
			secrets:   []string{rawKey},
			chunks:    []string{strings.Repeat("x", prefixLimit-11), escapedKey[:9], escapedKey[9:18], escapedKey[18:] + strings.Repeat("y", 256)},
			wantTrunc: true,
			wantHas:   []string{"[REDACTED]", marker},
			wantNo:    []string{escapedKey, escapedKey[:9], escapedKey[18:]},
		},
		{
			name:      "overlapping prefix secrets across writes",
			limit:     limit,
			marker:    marker,
			secrets:   []string{"secret", "secret-extended"},
			chunks:    []string{"hi secret", "-extended", " and secret"},
			wantExact: "hi [REDACTED] and [REDACTED]",
		},
		{
			name:      "multi-chunk output between prefix limit and limit is not truncated",
			limit:     limit,
			marker:    marker,
			secrets:   []string{rawKey},
			chunks:    []string{strings.Repeat("a", prefixLimit+10), rawKey[:10], rawKey[10:]},
			wantExact: strings.Repeat("a", prefixLimit+10) + "[REDACTED]",
		},
		{
			name:      "raw overflow shrinking below limit still truncates at raw cutoff",
			limit:     limit,
			marker:    marker,
			secrets:   []string{rawKey},
			chunks:    []string{strings.Repeat("a", prefixLimit-12) + rawKey + "PAST_CUTOFF" + rawKey, "xxx"},
			wantTrunc: true,
			wantHas:   []string{"[REDACTED]", marker},
			wantNo:    []string{rawKey, rawKey[:12], rawKey[12:], "PAST_CUTOFF"},
		},
		{
			name:      "short secret expanding past limit stays within bound",
			limit:     64,
			marker:    marker,
			secrets:   []string{"xy"},
			chunks:    []string{strings.Repeat("a", 56) + "xy"},
			wantTrunc: true,
			wantHas:   []string{marker},
			wantNo:    []string{"xy"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := NewBoundedOutput(tc.limit, tc.marker, tc.secrets...)
			if err != nil {
				t.Fatalf("NewBoundedOutput: %v", err)
			}
			for _, chunk := range tc.chunks {
				buf := []byte(chunk)
				n, wErr := out.Write(buf)
				if wErr != nil || n != len(buf) {
					t.Fatalf("Write(%d) = (%d, %v)", len(buf), n, wErr)
				}
				clear(buf) // Verify Write never retains caller buffer slices.
			}
			if got := out.Truncated(); got != tc.wantTrunc {
				t.Fatalf("Truncated() = %v, want %v", got, tc.wantTrunc)
			}
			got := string(out.Bytes())
			if len(got) > tc.limit {
				t.Fatalf("len(Bytes()) = %d > limit %d", len(got), tc.limit)
			}
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("Bytes() = %q, want %q", got, tc.wantExact)
			}
			for _, sub := range tc.wantHas {
				if !strings.Contains(got, sub) {
					t.Fatalf("Bytes() = %q, missing %q", got, sub)
				}
			}
			for _, sub := range tc.wantNo {
				if strings.Contains(got, sub) {
					t.Fatalf("Bytes() = %q, leaked %q", got, sub)
				}
			}
		})
	}
}
