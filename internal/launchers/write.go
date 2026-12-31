package launchers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// System is the minimal interface needed for launcher operations.
type System interface {
	MkdirAll(path string, perm os.FileMode) error
	WriteFileAtomic(filename string, data []byte, perm os.FileMode) error
}

const (
	openVSCodeCommandTemplatePath = "launchers/open-vscode.command"
	openVSCodeShellTemplatePath   = "launchers/open-vscode.sh"
	openVSCodeDesktopTemplatePath = "launchers/open-vscode.desktop"
	openVSCodeAppInfoTemplatePath = "launchers/open-vscode.app/Contents/Info.plist"
	openVSCodeAppExecTemplatePath = "launchers/open-vscode.app/Contents/MacOS/open-vscode"
)

// VSCodeLauncherFile maps one VS Code launcher output path to its embedded template.
type VSCodeLauncherFile struct {
	Path         string
	TemplatePath string
}

// VSCodeTemplateFiles returns the canonical VS Code launcher files and their
// embedded template paths under root (or repo-relative when root is empty).
func VSCodeTemplateFiles(root string) []VSCodeLauncherFile {
	paths := VSCodePaths(root)
	return []VSCodeLauncherFile{
		{Path: paths.Command, TemplatePath: openVSCodeCommandTemplatePath},
		{Path: paths.Shell, TemplatePath: openVSCodeShellTemplatePath},
		{Path: paths.Desktop, TemplatePath: openVSCodeDesktopTemplatePath},
		{Path: paths.AppInfoPlist, TemplatePath: openVSCodeAppInfoTemplatePath},
		{Path: paths.AppExec, TemplatePath: openVSCodeAppExecTemplatePath},
	}
}

type templateReader func(string) ([]byte, error)

// WriteVSCodeLaunchers generates VS Code launchers for macOS and Linux:
// - .agent-layer/open-vscode.command (macOS Terminal script)
// - .agent-layer/open-vscode.app (macOS app bundle - no Terminal window)
// - .agent-layer/open-vscode.desktop (Linux desktop entry)
func WriteVSCodeLaunchers(sys System, root string) error {
	return writeVSCodeLaunchers(sys, VSCodePaths(root), templates.Read)
}

func writeVSCodeLaunchers(sys System, paths VSCodeLauncherPaths, readTemplate templateReader) error {
	if err := sys.MkdirAll(paths.AgentLayerDir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, paths.AgentLayerDir, err)
	}

	if err := writeTemplateFile(sys, readTemplate, paths.Command, openVSCodeCommandTemplatePath, 0o755); err != nil {
		return err
	}

	if err := writeVSCodeAppBundle(sys, paths, readTemplate); err != nil {
		return err
	}

	if err := writeTemplateFile(sys, readTemplate, paths.Shell, openVSCodeShellTemplatePath, 0o755); err != nil {
		return err
	}

	return writeVSCodeDesktopEntry(sys, paths, readTemplate)
}

// writeVSCodeDesktopEntry embeds a fallback for launchers that cannot expand %k.
// Keep the path in a separate argument so it is never interpreted as shell code.
func writeVSCodeDesktopEntry(sys System, paths VSCodeLauncherPaths, readTemplate templateReader) error {
	data, err := readTemplate(openVSCodeDesktopTemplatePath)
	if err != nil {
		return fmt.Errorf(messages.SyncReadTemplateFailedFmt, openVSCodeDesktopTemplatePath, err)
	}
	shellPath, err := filepath.Abs(paths.Shell)
	if err != nil {
		return fmt.Errorf("resolve VS Code launcher path: %w", err)
	}
	// Escape the quoted Exec argument, then the desktop string value. Literal
	// percent signs must be doubled so they are not expanded as field codes.
	escapedPath := strings.NewReplacer(
		`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", `$`, `\\$`, `%`, `%%`,
		"\n", `\n`, "\r", `\r`, "\t", `\t`,
	).Replace(shellPath)
	data = []byte(strings.ReplaceAll(string(data), "__OPEN_VSCODE_SHELL__", escapedPath))
	if err := sys.WriteFileAtomic(paths.Desktop, data, 0o755); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, paths.Desktop, err)
	}
	return nil
}

// writeVSCodeAppBundle creates a macOS .app bundle that launches VS Code without opening Terminal.
func writeVSCodeAppBundle(sys System, paths VSCodeLauncherPaths, readTemplate templateReader) error {
	if err := sys.MkdirAll(paths.AppMacOS, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, paths.AppMacOS, err)
	}

	if err := writeTemplateFile(sys, readTemplate, paths.AppInfoPlist, openVSCodeAppInfoTemplatePath, 0o644); err != nil {
		return err
	}
	return writeTemplateFile(sys, readTemplate, paths.AppExec, openVSCodeAppExecTemplatePath, 0o755)
}

func writeTemplateFile(sys System, readTemplate templateReader, destinationPath string, templatePath string, perm os.FileMode) error {
	data, err := readTemplate(templatePath)
	if err != nil {
		return fmt.Errorf(messages.SyncReadTemplateFailedFmt, templatePath, err)
	}
	if err := sys.WriteFileAtomic(destinationPath, data, perm); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, destinationPath, err)
	}
	return nil
}
