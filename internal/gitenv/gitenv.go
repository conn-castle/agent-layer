// Package gitenv builds environments for invoking git as a subprocess.
//
// Git exports its repository-discovery variables to every hook it runs, so any
// process a hook starts inherits them — including `go test ./...` run by a
// pre-commit hook. Those variables take precedence over a `-C <dir>` argument,
// so an inheriting subprocess operates on the hook's repository rather than the
// directory it was pointed at. For a test that runs `git init` in a temporary
// fixture, that means re-initializing the developer's own checkout.
package gitenv

import (
	"os"
	"slices"
	"strings"
)

// discoveryVariables are the environment variables that override how git decides
// which repository it is operating on. Credentials, transport settings, and
// configuration overrides are deliberately absent: they do not redirect git to a
// different repository, and dropping them would change behavior the caller asked
// for.
var discoveryVariables = []string{
	"GIT_DIR",
	"GIT_WORK_TREE",
	"GIT_COMMON_DIR",
	"GIT_INDEX_FILE",
	"GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_CEILING_DIRECTORIES",
	"GIT_DISCOVERY_ACROSS_FILESYSTEM",
	"GIT_PREFIX",
}

// nonInteractiveVariables are dropped by FilterNonInteractive. GIT_NAMESPACE
// stays out of discoveryVariables so launched agent sessions keep user-selected
// ref namespaces; pathspec overrides would change how git reads literal paths;
// the rest are replaced with values that disable prompts and optional locks.
var nonInteractiveVariables = []string{
	"GIT_NAMESPACE",
	"GIT_LITERAL_PATHSPECS",
	"GIT_GLOB_PATHSPECS",
	"GIT_NOGLOB_PATHSPECS",
	"GIT_ICASE_PATHSPECS",
	"GIT_TERMINAL_PROMPT",
	"GIT_ASKPASS",
	"SSH_ASKPASS",
	"GIT_OPTIONAL_LOCKS",
}

// WithoutDiscovery returns the current process environment with every
// repository-discovery variable removed, so git resolves the repository from the
// directory it is given. Assign it to exec.Cmd.Env whenever a git subprocess is
// pointed at a specific directory.
func WithoutDiscovery() []string {
	return withoutDiscovery(os.Environ())
}

// FilterDiscovery returns a copy of environ with every Git repository-discovery
// variable removed, while preserving Git credentials, transport settings, and
// configuration overrides.
func FilterDiscovery(environ []string) []string {
	return withoutDiscovery(environ)
}

// FilterNonInteractive returns a copy of environ with discovery and pathspec
// variables removed and credential prompts and optional index locks disabled,
// so git fails fast instead of blocking on a terminal. Discovery variables named
// in keep are preserved.
func FilterNonInteractive(environ []string, keep ...string) []string {
	cleaned := slices.DeleteFunc(withoutDiscovery(environ, keep...), func(entry string) bool {
		name, _, found := strings.Cut(entry, "=")
		return found && slices.Contains(nonInteractiveVariables, name)
	})
	return append(cleaned, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=", "GIT_OPTIONAL_LOCKS=0")
}

// withoutDiscovery filters an explicit environment, so the behavior is testable
// without mutating the process. Variables named in keep are preserved.
func withoutDiscovery(environ []string, keep ...string) []string {
	cleaned := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, found := strings.Cut(entry, "=")
		if found && slices.Contains(discoveryVariables, name) && !slices.Contains(keep, name) {
			continue
		}
		cleaned = append(cleaned, entry)
	}
	return cleaned
}
