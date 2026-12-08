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

	"golang.org/x/mod/semver"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

const (
	hudMinVersion = "v1.4.0"
	projectHUD    = `tui.hud={"branch":true,"context":true}`
)

var hudVersionPattern = regexp.MustCompile(`(?m)^Muse Code (\d+\.\d+\.\d+\S*)(?:[ \t\r]|$)`)

// allowsProjectHUD keeps native commands and explicit configuration on their
// original path. Muse rejects clashing assignments to a setting or its children.
func allowsProjectHUD(args []string) bool {
	seenPositional := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, _, joined := strings.Cut(arg, "=")
		switch name {
		case "-c", "--config", "--help", "-h", "--version", "-V":
			return false
		case flagWorkspace, flagModel, flagReasoningEffort, flagApprovalMode, flagApprovalJudge,
			"--agents", "--provider", "--preset", "--contributor-mode", "--effort", "--base-url",
			"--image", "--worktree-base", "--worktree-existing", "--permission-profile",
			"--echo-delay-ms", "--sandbox-network":
			if !joined && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		case "-w", "--worktree":
			if !joined && i+1 < len(args) {
				switch args[i+1] {
				case "off", "create", "existing":
					i++
				}
			}
			continue
		}
		if strings.HasPrefix(arg, "-c") {
			return false
		}
		if seenPositional || strings.HasPrefix(arg, "-") {
			continue
		}
		seenPositional = true
		switch arg {
		case "resume", "exec", "config", "export", "trace", "model-profile", "skills", "voice", "plugins",
			"sandbox", "schema", "serve", "attach", "acp", "session-message", "sessions", "mcp",
			"auth", "login", "logout", "usage", "init", "help":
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
	return semver.Compare("v"+string(match[1]), hudMinVersion) >= 0
}
