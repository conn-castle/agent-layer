package config

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/envfile"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

type skillTreeFS struct {
	fsys fs.FS
	root string
}

func (s skillTreeFS) Lstat(name string) (os.FileInfo, error) {
	fsPath, err := fsPathFromRoot(s.root, name)
	if err != nil {
		return nil, err
	}
	dir, base := pathpkg.Split(fsPath)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}
	entries, err := fs.ReadDir(s.fsys, dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name() == base {
			return entry.Info()
		}
	}
	return nil, fs.ErrNotExist
}

func (s skillTreeFS) ReadDir(name string) ([]os.DirEntry, error) {
	fsPath, err := fsPathFromRoot(s.root, name)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(s.fsys, fsPath)
}

func (s skillTreeFS) ReadFile(name string) ([]byte, error) {
	return readFileFS(s.fsys, s.root, name)
}

// LoadProjectConfigFS reads and validates the full Agent Layer config from an fs.FS rooted at repo root.
// fsys is the filesystem to read from; root is used for error messages and built-in env values.
func LoadProjectConfigFS(fsys fs.FS, root string) (*ProjectConfig, error) {
	return LoadProjectConfigForWorkspaceFS(fsys, root, root)
}

// LoadProjectConfigForWorkspaceFS reads and validates the full Agent Layer
// config from an fs.FS rooted at configRoot while anchoring workspace-scoped
// built-ins (AL_REPO_ROOT) to workspaceRoot.
func LoadProjectConfigForWorkspaceFS(fsys fs.FS, configRoot, workspaceRoot string) (*ProjectConfig, error) {
	if fsys == nil {
		return nil, fmt.Errorf(messages.ConfigFSRequired)
	}
	if configRoot == "" {
		return nil, fmt.Errorf(messages.ConfigRootRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	paths := DefaultPaths(configRoot)

	cfg, err := LoadConfigFS(fsys, configRoot, paths.ConfigPath)
	if err != nil {
		return nil, err
	}

	return LoadProjectConfigWithConfigForWorkspaceFS(fsys, configRoot, workspaceRoot, cfg)
}

// LoadProjectConfigWithConfigForWorkspaceFS loads project sources from
// configRoot using a proposed parsed config while setting WorkspaceRoot and
// AL_REPO_ROOT to workspaceRoot.
func LoadProjectConfigWithConfigForWorkspaceFS(fsys fs.FS, configRoot, workspaceRoot string, cfg *Config) (*ProjectConfig, error) {
	if fsys == nil {
		return nil, fmt.Errorf(messages.ConfigFSRequired)
	}
	if configRoot == "" {
		return nil, fmt.Errorf(messages.ConfigRootRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	paths := DefaultPaths(configRoot)

	env, err := LoadEnvFS(fsys, configRoot, paths.EnvPath)
	if err != nil {
		return nil, err
	}
	env = WithBuiltInEnv(env, workspaceRoot)

	instructions, err := LoadOrderedInstructionsFS(fsys, configRoot, cfg.Instructions)
	if err != nil {
		return nil, err
	}

	skills, err := LoadSkillsFS(fsys, configRoot, paths.SkillsDir)
	if err != nil {
		return nil, err
	}

	commandsAllow, err := LoadCommandsAllowFS(fsys, configRoot, paths.CommandsAllow)
	if err != nil {
		mode := cfg.Approvals.Mode
		if !errors.Is(err, fs.ErrNotExist) || mode == ApprovalModeCommands || mode == ApprovalModeAll {
			return nil, err
		}
	}

	return &ProjectConfig{
		Config:        *cfg,
		Env:           env,
		Instructions:  instructions,
		Skills:        skills,
		CommandsAllow: commandsAllow,
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
	}, nil
}

// LoadConfigFS reads .agent-layer/config.toml from fsys and validates it.
// root is used for path resolution when path is absolute; path is used for error messages.
func LoadConfigFS(fsys fs.FS, root string, path string) (*Config, error) {
	data, err := readFileFS(fsys, root, path)
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigMissingFileFmt, path, err)
	}
	return ParseConfig(data, path)
}

// LoadEnvFS reads .agent-layer/.env from fsys into a key-value map. A missing
// file is equivalent to an empty environment; malformed or unreadable files
// fail.
// root is used for path resolution when path is absolute; path is used for error messages.
func LoadEnvFS(fsys fs.FS, root string, path string) (map[string]string, error) {
	data, err := readFileFS(fsys, root, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf(messages.ConfigFailedReadEnvFileFmt, path, err)
	}

	env, err := envfile.Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigInvalidEnvFileFmt, path, err)
	}
	return filterAgentLayerEnv(env), nil
}

// LoadSkillsFS reads .agent-layer/skills from fsys.
// root is used for path resolution when dir is absolute; dir is used for error messages.
// Directories without a supported skill file fail loudly.
func LoadSkillsFS(fsys fs.FS, root string, dir string) ([]Skill, error) {
	return loadSkills(
		dir,
		func(path string) ([]skillDirEntry, error) {
			entries, err := readDirFS(fsys, root, path)
			if err != nil {
				return nil, err
			}
			out := make([]skillDirEntry, 0, len(entries))
			for _, entry := range entries {
				info, err := entry.Info()
				if err != nil {
					return nil, err
				}
				out = append(out, skillDirEntry{name: entry.Name(), isDir: entry.IsDir(), mode: info.Mode()})
			}
			return out, nil
		},
		func(path string) (skilltree.Tree, error) {
			return skilltree.Read(skillTreeFS{fsys: fsys, root: root}, path)
		},
	)
}

// LoadImportedSkillsFS reads .agent-layer/skills-imported from fsys using the
// same strict directory-format rules as user-managed skills, and marks every
// result as imported. A missing directory contributes no skills because
// imports are optional; any other read failure is returned.
// root is used for path resolution when dir is absolute; dir is used for error messages.
func LoadImportedSkillsFS(fsys fs.FS, root string, dir string) ([]Skill, error) {
	if _, err := readDirFS(fsys, root, dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf(messages.ConfigFailedReadImportedSkillsDirFmt, dir, err)
	}
	skills, err := LoadSkillsFS(fsys, root, dir)
	if err != nil {
		return nil, err
	}
	for i := range skills {
		skills[i].Imported = true
	}
	return skills, nil
}

// LoadCommandsAllowFS reads .agent-layer/commands.allow from fsys into a slice of prefixes.
// root is used for path resolution when path is absolute; path is used for error messages.
func LoadCommandsAllowFS(fsys fs.FS, root string, path string) ([]string, error) {
	data, err := readFileFS(fsys, root, path)
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigMissingCommandsAllowlistFmt, path, err)
	}

	var commands []string
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		commands = append(commands, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf(messages.ConfigFailedReadCommandsAllowlistFmt, path, err)
	}

	return commands, nil
}

// readFileFS reads a file from fsys using a path relative to root.
// root is used for path resolution when path is absolute.
func readFileFS(fsys fs.FS, root string, path string) ([]byte, error) {
	fsPath, err := fsPathFromRoot(root, path)
	if err != nil {
		return nil, err
	}
	info, err := fs.Stat(fsys, fsPath)
	if err != nil {
		return nil, err
	}
	if err := fsutil.RequireRegularFile(info, path); err != nil {
		return nil, err
	}
	return fs.ReadFile(fsys, fsPath)
}

// readDirFS reads a directory from fsys using a path relative to root.
// root is used for path resolution when dir is absolute.
func readDirFS(fsys fs.FS, root string, dir string) ([]fs.DirEntry, error) {
	fsPath, err := fsPathFromRoot(root, dir)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(fsys, fsPath)
}

// fsPathFromRoot returns an fs.FS-compatible path for a full or relative path under root.
// When targetPath is absolute, it is made relative to root; when relative, it passes through.
func fsPathFromRoot(root string, targetPath string) (string, error) {
	if filepath.IsAbs(targetPath) {
		if root == "" {
			return "", fmt.Errorf(messages.ConfigPathOutsideRootFmt, targetPath, root)
		}
		rel, err := filepath.Rel(root, targetPath)
		if err != nil {
			return "", fmt.Errorf(messages.ConfigPathOutsideRootFmt, targetPath, root)
		}
		rel = filepath.Clean(rel)
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf(messages.ConfigPathOutsideRootFmt, targetPath, root)
		}
		fsPath := filepath.ToSlash(rel)
		return pathpkg.Clean(fsPath), nil
	}
	fsPath := filepath.ToSlash(targetPath)
	return pathpkg.Clean(fsPath), nil
}
