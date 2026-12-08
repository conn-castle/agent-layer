package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/version"
)

const (
	hudMinVersion = "1.4.0"
	projectHUD    = `tui.hud={"branch":true,"context":true}`
)

var hudVersionPattern = regexp.MustCompile(`(?m)^Muse Code (\d+\.\d+\.\d+)(?:[ \t\r]|$)`)

// allowsProjectHUD keeps native commands and explicit configuration on their
// original path. Muse rejects clashing assignments to a setting or its children.
func allowsProjectHUD(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "--":
			return true
		case "--config", "--help", "-h", "--version", "-V",
			"resume", "exec", "config", "export", "trace", "model-profile", "skills", "voice", "plugins",
			"sandbox", "schema", "serve", "attach", "acp", "session-message", "sessions", "mcp",
			"auth", "login", "logout", "usage", "init", "help":
			return false
		}
		if strings.HasPrefix(arg, "-c") || strings.HasPrefix(arg, "--config=") {
			return false
		}
	}
	return true
}

// A saved HUD belongs to the user. If we cannot read native settings reliably,
// leave their interpretation to Muse, which reports any settings errors.
func canDefaultHUD(env []string) bool {
	xdg, _ := clients.GetEnv(env, "XDG_CONFIG_HOME")
	home, _ := clients.GetEnv(env, "HOME")
	dir, err := musepolicy.ConfigDirFromEnv(xdg, home)
	if err != nil {
		return false
	}
	data, err := fsutil.ReadRegularFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	var settings struct {
		TUI struct {
			HUD json.RawMessage `json:"hud"`
		} `json:"tui"`
	}
	return json.Unmarshal(data, &settings) == nil && settings.TUI.HUD == nil
}

func supportsHUD(path string, env []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(path, "--version") // #nosec G204 -- the launcher resolved Muse via LookPath.
	cmd.Env = clients.SetUniqueEnv(env, "MUSE_NO_AUTO_UPDATE", "1")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := ownedprocess.Run(ctx, cmd); err != nil {
		return false
	}
	match := hudVersionPattern.FindSubmatch(stdout.Bytes())
	if match == nil {
		return false
	}
	cmp, err := version.Compare(string(match[1]), hudMinVersion)
	return err == nil && cmp >= 0
}
