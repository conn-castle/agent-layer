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

// ConfigLoadStatus identifies usable inputs even when validation failed.
// A missing .env or skills directory counts as available and empty.
type ConfigLoadStatus struct {
	Config          *config.ProjectConfig
	LenientFallback bool
	EnvAvailable    bool
	SkillsAvailable bool
	InstructionsErr error
}
