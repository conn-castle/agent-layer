package doctor

import "github.com/conn-castle/agent-layer/internal/config"

// Status represents the health status of a check (OK, WARN, FAIL).
type Status string

const (
	// StatusOK indicates the check passed.
	StatusOK Status = "OK"
	// StatusWarn indicates a potential issue that doesn't block functionality.
	StatusWarn Status = "WARN"
	// StatusFail indicates a critical issue that must be resolved.
	StatusFail Status = "FAIL"
)

// Result holds the outcome of a single diagnostic check.
type Result struct {
	Status         Status
	CheckName      string
	Message        string
	Recommendation string
}

// ConfigLoadStatus reports the loaded project configuration (when strict or
// lenient loading succeeded) alongside typed availability flags so downstream
// doctor checks do not infer lenient-fallback failures from Result text.
type ConfigLoadStatus struct {
	Config *config.ProjectConfig
	// LenientFallback is true when strict validation failed and Config was
	// populated via lenient loading.
	LenientFallback bool
	// EnvAvailable is true when .env loaded (or was absent) so CheckSecrets
	// can inspect required secrets without cascading on an unreadable .env.
	EnvAvailable bool
	// SkillsAvailable is true when user-managed and imported skills loaded
	// cleanly so CheckSkills and the size summary can inspect them.
	SkillsAvailable bool
	// InstructionsErr holds any error from loading project instructions on the
	// lenient-fallback path. When nil and Config is non-nil, Config.Instructions
	// is populated and ready for User Config composition and sizing reuse.
	InstructionsErr error
}
