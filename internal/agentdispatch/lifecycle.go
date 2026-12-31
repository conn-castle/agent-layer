package agentdispatch

import (
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/conn-castle/agent-layer/internal/executableimage"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

type agentLayerBuildIdentity struct {
	Executable    string `json:"executable,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	ModuleVersion string `json:"module_version,omitempty"`
	GoVersion     string `json:"go_version,omitempty"`
	Revision      string `json:"revision,omitempty"`
	Modified      string `json:"modified,omitempty"`
}

var buildIdentityOnce sync.Once
var executingBuild agentLayerBuildIdentity

// ExecutableIdentity returns the process image path and SHA-256 captured for dispatch.
func ExecutableIdentity() (path, sha256 string) {
	build := currentBuildIdentity()
	return build.Executable, build.SHA256
}

// currentBuildIdentity captures executable provenance once for this process.
func currentBuildIdentity() agentLayerBuildIdentity {
	buildIdentityOnce.Do(func() {
		executingBuild.Executable, _ = os.Executable()
		executable, _ := executableimage.Self()
		executingBuild.SHA256, _ = fsutil.SHA256File(executable)
		if info, ok := debug.ReadBuildInfo(); ok {
			executingBuild.ModuleVersion = info.Main.Version
			executingBuild.GoVersion = info.GoVersion
			for _, setting := range info.Settings {
				switch setting.Key {
				case "vcs.revision":
					executingBuild.Revision = setting.Value
				case "vcs.modified":
					executingBuild.Modified = setting.Value
				}
			}
		}
	})
	return executingBuild
}

// Fixed categories, IDs and local observations only. Never copy a provider
// error, prompt, answer, command arguments or tool payload into this snapshot.
type providerLifecycleSnapshot struct {
	ObservedAt           time.Time               `json:"observed_at"`
	Trigger              string                  `json:"trigger"`
	TriggeredAt          *time.Time              `json:"triggered_at,omitempty"`
	Deadline             *time.Time              `json:"deadline,omitempty"`
	SemanticTerminal     bool                    `json:"semantic_terminal"`
	PendingWorkflow      bool                    `json:"pending_workflow"`
	LeaderReaped         bool                    `json:"leader_reaped"`
	LeaderReapedKnown    bool                    `json:"leader_reaped_known"`
	LeaderObservation    ownedprocess.PIDState   `json:"leader_observation"`
	ExitStatus           string                  `json:"exit_status,omitempty"`
	GroupProof           string                  `json:"group_proof,omitempty"`
	GroupObservation     string                  `json:"group_observation"`
	TerminationRequested bool                    `json:"termination_requested"`
	StdoutWritersClosed  bool                    `json:"stdout_writers_closed"`
	StderrWritersClosed  bool                    `json:"stderr_writers_closed"`
	StdoutDrained        bool                    `json:"stdout_drained"`
	StdoutReaderDone     bool                    `json:"stdout_reader_done"`
	StderrDrained        bool                    `json:"stderr_drained"`
	StderrReaderDone     bool                    `json:"stderr_reader_done"`
	LastReceivedAt       *time.Time              `json:"last_received_at,omitempty"`
	RootID               string                  `json:"root_id,omitempty"`
	CandidateRootID      string                  `json:"candidate_root_id,omitempty"`
	BackgroundID         string                  `json:"background_id,omitempty"`
	Cursor               string                  `json:"cursor,omitempty"`
	Sequence             string                  `json:"sequence,omitempty"`
	LineageSource        string                  `json:"lineage_source,omitempty"`
	Recovery             *museRecoveryBaseline   `json:"recovery,omitempty"`
	RootEvidence         *museRecoveryBaseline   `json:"root_evidence,omitempty"`
	Build                agentLayerBuildIdentity `json:"agent_layer_build"`
}

func processStatus(pid int, start string) ownedprocess.PIDState {
	if pid <= 0 || start == "" {
		return ownedprocess.PIDUnknown
	}
	current := ownedprocess.StartIdentity(pid)
	if current != "" && current != start {
		return ownedprocess.PIDDead
	}
	state, _ := ownedprocess.ObservePID(pid)
	if current == "" {
		if state == ownedprocess.PIDDead || state == ownedprocess.PIDZombie {
			return ownedprocess.PIDDead
		}
		return ownedprocess.PIDUnknown
	}
	return state
}
