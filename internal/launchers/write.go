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

// vscodeLauncherWriter renders embedded templates to launcher files.
type vscodeLauncherWriter struct {
	sys          System
	readTemplate func(path string) ([]byte, error)
}

// WriteVSCodeLaunchers generates VS Code launchers for macOS and Linux:
// - .agent-layer/open-vscode.command (macOS Terminal script)
// - .agent-layer/open-vscode.app (macOS app bundle - no Terminal window)
// - .agent-layer/open-vscode.desktop (Linux desktop entry)
func WriteVSCodeLaunchers(sys System, root string) error {
	return vscodeLauncherWriter{sys: sys, readTemplate: templates.Read}.write(VSCodePaths(root))
}

func (w vscodeLauncherWriter) write(paths VSCodeLauncherPaths) error {
	if err := w.sys.MkdirAll(paths.AgentLayerDir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, paths.AgentLayerDir, err)
	}

	if err := w.writeTemplateFile(paths.Command, openVSCodeCommandTemplatePath, 0o755); err != nil {
		return err
	}

	if err := w.writeAppBundle(paths); err != nil {
		return err
	}

	if err := w.writeTemplateFile(paths.Shell, openVSCodeShellTemplatePath, 0o755); err != nil {
		return err
	}

	return w.writeDesktopEntry(paths)
}

// writeDesktopEntry embeds a fallback for launchers that cannot expand %k.
// Keep the path in a separate argument so it is never interpreted as shell code.
func (w vscodeLauncherWriter) writeDesktopEntry(paths VSCodeLauncherPaths) error {
	data, err := w.readTemplate(openVSCodeDesktopTemplatePath)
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
	if err := w.sys.WriteFileAtomic(paths.Desktop, data, 0o755); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, paths.Desktop, err)
	}
	return nil
}

// writeAppBundle creates a macOS .app bundle that launches VS Code without opening Terminal.
func (w vscodeLauncherWriter) writeAppBundle(paths VSCodeLauncherPaths) error {
	if err := w.sys.MkdirAll(paths.AppMacOS, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, paths.AppMacOS, err)
	}

	writes := []struct {
		destPath     string
		templatePath string
		perm         os.FileMode
	}{
		{paths.AppInfoPlist, openVSCodeAppInfoTemplatePath, 0o644},
		{paths.AppExec, openVSCodeAppExecTemplatePath, 0o755},
	}

	for _, file := range writes {
		if err := w.writeTemplateFile(file.destPath, file.templatePath, file.perm); err != nil {
			return err
		}
	}

	return nil
}

func (w vscodeLauncherWriter) writeTemplateFile(destinationPath string, templatePath string, perm os.FileMode) error {
	data, err := w.readTemplate(templatePath)
	if err != nil {
		return fmt.Errorf(messages.SyncReadTemplateFailedFmt, templatePath, err)
	}
	if err := w.sys.WriteFileAtomic(destinationPath, data, perm); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, destinationPath, err)
	}
	return nil
}
