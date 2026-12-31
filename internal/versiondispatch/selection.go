package versiondispatch

import (
	"strings"

	"github.com/conn-castle/agent-layer/internal/alenv"
)

// SourceCurrent labels a selection that neither a pin nor AL_VERSION made.
const SourceCurrent = sourceCurrent

// ReleaseSelectionForRoots resolves the CLI's pin/AL_VERSION policy for
// configRoot while allowing development bypass when AL_DEV_SOURCE_ROOT matches
// either configRoot or workspaceRoot.
func ReleaseSelectionForRoots(configRoot, workspaceRoot, currentVersion string) (requested string, source string, matches bool, err error) {
	current, err := normalizeCurrentVersion(currentVersion)
	if err != nil {
		return "", "", false, err
	}
	sys := RealSystem{}
	if strings.TrimSpace(sys.Getenv(alenv.EnvDevelopmentBypassVersionDispatch)) != "" &&
		(sys.Getenv(alenv.EnvDevelopmentSourceRoot) == "" || sameDevelopmentRootAny(sys.Getenv(alenv.EnvDevelopmentSourceRoot), configRoot, workspaceRoot)) {
		return current, sourceCurrent, true, nil
	}
	requested, source, _, _, _, err = resolveRequestedVersion(sys, configRoot, true, current) //nolint:dogsled // CLI diagnostics are not needed for a freshness check.
	return requested, source, requested == current, err
}
