// Package gitref provides generic Git repository reference, ref-kind, and
// object-ID validation shared across packages without coupling them to skill
// lockfiles or subprocess runners.
package gitref

import (
	"fmt"
	"strings"

	"github.com/conn-castle/agent-layer/internal/envref"
)

// Ref kinds recorded from remote resolution evidence.
const (
	// RefKindBranch marks a ref resolved to refs/heads/<name>.
	RefKindBranch = "branch"
	// RefKindTag marks a ref resolved to refs/tags/<name>.
	RefKindTag = "tag"
	// RefKindCommit marks a ref given directly as an object id.
	RefKindCommit = "commit"
)

// TrimRefPadding removes incidental ASCII whitespace around a configured Git
// ref or branch name. Git rejects ASCII space and control characters in ref
// names, so this never changes a valid ref, while Unicode whitespace, which Git
// accepts inside names, is preserved.
func TrimRefPadding(ref string) string { return strings.Trim(ref, " \t\n\v\f\r") }

// ValidateCommitID requires a full lowercase Git object ID (40-character SHA-1
// or 64-character SHA-256).
func ValidateCommitID(commit string) error {
	if len(commit) != 40 && len(commit) != 64 {
		return fmt.Errorf("a git object id is 40 or 64 hexadecimal characters")
	}
	return ValidateLowerHex(commit)
}

// ValidateLowerHex requires every character to be a lowercase hexadecimal digit.
func ValidateLowerHex(value string) error {
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return fmt.Errorf("%q is not lowercase hexadecimal", value)
		}
	}
	return nil
}

// IsCommitID reports whether value is a full object id (case-insensitive, with
// optional ASCII ref padding) rather than a symbolic ref name. Abbreviated ids
// are rejected because they are ambiguous.
func IsCommitID(value string) bool {
	return ValidateCommitID(strings.ToLower(TrimRefPadding(value))) == nil
}

// ValidateRepository rejects a repository reference that embeds a literal
// credential, while accepting one that references a secret by placeholder.
//
// A repository URL is written into config.toml, copied into lockfiles, and
// printed in status output and Git command errors. A literal secret would be
// published to all three, so it is refused. A `${AL_*}` placeholder is not a
// secret: the placeholder text is what stays canonical everywhere, and the
// value it names is resolved only at the Git access boundary. That mirrors how
// MCP server URLs and headers reference secrets.
//
// A literal credential can reach a URL three ways, and all three are refused: a
// password component, userinfo on any scheme that is not a known identity-only
// transport, and a value under a secret-like query key. Only the scp-like
// `user@host:path` form and an `ssh://user@host/path` or `git://user@host/path`
// username are ordinary identifiers rather than secrets, so only those stay
// accepted literally.
func ValidateRepository(repository string) error {
	// The AL_ namespace is the only one `.agent-layer/.env` exposes, so any
	// other placeholder can never resolve and is reported now rather than as a
	// missing value at the first Git access.
	for _, name := range envref.Names(repository) {
		if !envref.IsAgentLayerName(name) {
			return fmt.Errorf("placeholder ${%s} is outside the %s namespace that .agent-layer/.env provides", name, envref.AgentLayerPrefix)
		}
	}

	// A credential can ride in the query string as well as in userinfo. The key
	// vocabulary is the one the MCP policy warning already uses, so both places
	// agree on what counts as a secret parameter.
	if key, found := envref.LiteralSecretQueryKey(repository); found {
		return fmt.Errorf("repository URL embeds a literal secret in its %q query parameter; reference it as ${%sNAME} from .agent-layer/.env, or let a Git credential helper or SSH supply the credential",
			key, envref.AgentLayerPrefix)
	}

	scheme, rest, ok := strings.Cut(repository, "://")
	if !ok {
		return validateRepositoryTransport(repository)
	}
	authority, _, _ := strings.Cut(rest, "/")
	// Userinfo ends at the last "@" in the authority, so a literal "@" inside a
	// password is not mistaken for the host separator.
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return validateRepositoryTransport(repository)
	}
	userinfo := authority[:at]
	username, password, hasPassword := strings.Cut(userinfo, ":")

	// The rejected value is never echoed back: repeating it in the error would
	// reproduce the exposure this rule exists to prevent.
	switch {
	case hasPassword && !envref.IsEntirelyPlaceholders(password):
		return fmt.Errorf("repository URL embeds a literal password; reference it as ${%sNAME} from .agent-layer/.env, or let a Git credential helper or SSH supply it", envref.AgentLayerPrefix)
	case !hasPassword && !allowsLiteralUsername(scheme) && !envref.IsEntirelyPlaceholders(username):
		return fmt.Errorf("repository URL embeds literal credentials in its userinfo; reference them as ${%sNAME} from .agent-layer/.env, or let a Git credential helper or SSH supply them", envref.AgentLayerPrefix)
	}
	return validateRepositoryTransport(repository)
}

func validateRepositoryTransport(repository string) error {
	if index := strings.Index(repository, "::"); index > 0 && isLiteralScheme(repository[:index]) {
		return fmt.Errorf("repository remote-helper transport %q is not supported; use https, ssh, git, file, an scp-style SSH reference, or a local path", strings.ToLower(repository[:index]))
	}
	if scheme, explicit := explicitGitTransport(repository); explicit && !allowedGitTransport(scheme) {
		return fmt.Errorf("repository transport %q is not supported; use https, ssh, git, file, an scp-style SSH reference, or a local path", scheme)
	}
	return nil
}

// explicitGitTransport returns a literal URL transport. Local paths and
// scp-style SSH references have no explicit transport and remain supported.
// Remote helpers are rejected before this function. Placeholder-built schemes
// are resolved only at execution, where the runner's protocol allowlist is
// authoritative.
func explicitGitTransport(repository string) (string, bool) {
	index := strings.Index(repository, "://")
	if index > 0 {
		scheme := repository[:index]
		if isLiteralScheme(scheme) {
			return strings.ToLower(scheme), true
		}
	}
	return "", false
}

func isLiteralScheme(value string) bool {
	for index, char := range value {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z':
		case index > 0 && char >= '0' && char <= '9':
		case index > 0 && (char == '+' || char == '-' || char == '.'):
		default:
			return false
		}
	}
	return value != ""
}

func allowedGitTransport(scheme string) bool {
	switch scheme {
	case "https", "ssh", "git", "file":
		return true
	default:
		return false
	}
}

// identityOnlySchemes are the transports whose userinfo names an account rather
// than carrying a credential, so a literal username stays acceptable.
var identityOnlySchemes = map[string]struct{}{
	"ssh": {},
	"git": {},
}

// allowsLiteralUsername reports whether a bare literal username is an identity
// on this scheme rather than a token.
//
// Only the named transports qualify. Every other scheme — including one built
// from a placeholder, whose resolved value is unknowable here — is treated as
// possibly web, because `${AL_SCHEME}://token@host` would otherwise hand git
// `https://token@host` while passing validation.
func allowsLiteralUsername(scheme string) bool {
	_, ok := identityOnlySchemes[strings.ToLower(strings.TrimSpace(scheme))]
	return ok
}
