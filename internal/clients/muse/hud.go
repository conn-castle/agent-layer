package muse

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/version"
)

const (
	hudMinVersion = "1.4.0"
	hudSetting    = `tui.hud={"branch":true,"context":true}`
)

var versionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

// hudArgs adds Git branch and context usage to Muse's built-in HUD for this
// launch. Muse refuses unknown and repeated -c settings, and -c outranks a HUD
// saved with /hud, so older releases and the user's own HUD are left alone.
func hudArgs(path string, env, passArgs []string) []string {
	for _, arg := range passArgs {
		if strings.Contains(arg, "tui.hud") {
			return nil
		}
	}
	if hudSaved() || !hudSupported(path, env) {
		return nil
	}
	return []string{flagConfig, hudSetting}
}

// hudSaved treats unreadable settings as saved; Muse reports their errors.
func hudSaved() bool {
	dir, err := musepolicy.ConfigDir()
	if err != nil {
		return true
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json")) // #nosec G304 -- Muse's own settings file.
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	var settings struct {
		TUI struct {
			HUD json.RawMessage `json:"hud"`
		} `json:"tui"`
	}
	return json.Unmarshal(data, &settings) != nil || settings.TUI.HUD != nil
}

func hudSupported(path string, env []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if env == nil {
		env = os.Environ()
	}
	cmd := exec.CommandContext(ctx, path, "--version") // #nosec G204 -- path is the Muse binary resolved by LookPath.
	cmd.Env = config.WithoutAPIKeyEnvVars(env)
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	cmp, err := version.Compare(versionPattern.FindString(string(output)), hudMinVersion)
	return err == nil && cmp >= 0
}
