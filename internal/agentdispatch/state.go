package agentdispatch

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

const (
	dispatchStateDir = "dispatch"
	dispatchRunFile  = "dispatch.json"
)

const (
	dispatchStateReserved    = "reserved"
	dispatchStatePending     = "pending"
	dispatchStateStarting    = "starting"
	dispatchStateRunning     = "running"
	dispatchStateCompleted   = "completed"
	dispatchStateFailed      = "failed"
	dispatchStateCancelled   = "cancelled"
	dispatchStateInterrupted = "interrupted"

	recoveryRetrySafe         = "retry_safe"
	recoveryResumeRequired    = "resume_required"
	recoveryAcceptanceUnknown = "acceptance_unknown"
	recoveryNotResumable      = "not_resumable"
	sessionStateDurable       = "durable"
	sessionStatePending       = "pending"
	sessionStateReserved      = "reserved"
)

var (
	errDispatchRunNotFound     = errors.New("dispatch run record not found")
	errDispatchSessionNotFound = errors.New("dispatch session not found")
)

// Session is the durable, name-keyed mapping owned by Agent Layer. Provider
// transcripts remain provider-owned; this record contains only the alias
// needed for explicit continuation.
type Session struct {
	Name                      string             `json:"name"`
	Agent                     string             `json:"agent"`
	Model                     string             `json:"model,omitempty"`
	ReasoningEffort           string             `json:"reasoning_effort,omitempty"`
	TargetPinned              bool               `json:"target_pinned,omitempty"`
	MaxDepth                  int                `json:"max_depth,omitempty"`
	ProviderSessionID         string             `json:"provider_session_id,omitempty"`
	SessionMCPID              string             `json:"session_mcp_id,omitempty"`
	SessionMCPDigest          string             `json:"session_mcp_digest,omitempty"`
	SessionMCPServers         []SessionMCPServer `json:"-"`
	SessionSkills             *[]string          `json:"session_skills,omitempty"`
	CreatedAt                 time.Time          `json:"created_at"`
	LastUsedAt                time.Time          `json:"last_used_at"`
	State                     string             `json:"state,omitempty"`
	RunID                     string             `json:"run_id,omitempty"`
	ActiveRunID               string             `json:"active_run_id,omitempty"`
	ActiveClaimKnown          bool               `json:"active_claim_known,omitempty"`
	ContinuationReservationID string             `json:"continuation_reservation_id,omitempty"`
	OriginWorkspaceRoot       string             `json:"origin_workspace_root,omitempty"`
	OriginWorkDir             string             `json:"origin_work_dir,omitempty"`
	Sandbox                   string             `json:"sandbox,omitempty"`
	IsolatedHomeID            string             `json:"isolated_home_id,omitempty"`
}

// RunRecord is private, recoverable dispatch evidence. It never contains the
// caller prompt or a provider transcript.
type RunRecord struct {
	Fork *forkSource `json:"fork,omitempty"`

	ID                      string     `json:"id"`
	Name                    string     `json:"name"`
	Agent                   string     `json:"agent"`
	ProviderVersion         string     `json:"provider_version"`
	Model                   string     `json:"model,omitempty"`
	ReasoningEffort         string     `json:"reasoning_effort,omitempty"`
	Role                    string     `json:"role,omitempty"`
	Skill                   string     `json:"skill,omitempty"`
	Mode                    string     `json:"mode"`
	State                   string     `json:"state"`
	RecoveryState           string     `json:"recovery_state"`
	Revision                uint64     `json:"revision"`
	Attempt                 int        `json:"attempt"`
	PID                     int        `json:"pid,omitempty"`
	ProcessGroupID          int        `json:"process_group_id,omitempty"`
	ProcessStartIdentity    string     `json:"process_start_identity,omitempty"`
	SupervisorPID           int        `json:"supervisor_pid,omitempty"`
	SupervisorStartIdentity string     `json:"supervisor_start_identity,omitempty"`
	LauncherPID             int        `json:"launcher_pid,omitempty"`
	LauncherStartIdentity   string     `json:"launcher_start_identity,omitempty"`
	StartedAt               time.Time  `json:"started_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
	CompletedAt             *time.Time `json:"completed_at,omitempty"`
	ProviderSessionID       string     `json:"provider_session_id,omitempty"`
	PreviousRunID           string     `json:"previous_run_id,omitempty"`
	ParentRunID             string     `json:"parent_run_id,omitempty"`
	NotResumable            bool       `json:"not_resumable,omitempty"`
	TerminalReason          string     `json:"terminal_reason,omitempty"`
	TerminalExitCode        int        `json:"terminal_exit_code,omitempty"`
	FailureKind             string     `json:"failure_kind,omitempty"`
	LastOutputAt            *time.Time `json:"last_output_at,omitempty"`
	LastActivityAt          *time.Time `json:"last_activity_at,omitempty"`
	AnswerPath              string     `json:"answer_path"`
	StdoutPath              string     `json:"stdout_path"`
	StderrPath              string     `json:"stderr_path"`
	EventsPath              string     `json:"events_path,omitempty"`
	LineagePath             string     `json:"lineage_path,omitempty"`
	ProviderLogPath         string     `json:"provider_log_path,omitempty"`
	LaunchProtocol          string     `json:"launch_protocol,omitempty"`
	PromptDelivery          string     `json:"prompt_delivery,omitempty"`
	ProviderLaunchIntent    bool       `json:"provider_launch_intent,omitempty"`
	LaunchFenced            bool       `json:"launch_fenced,omitempty"`
	TerminationConfirmed    bool       `json:"termination_confirmed,omitempty"`
	TerminationConfirmedAt  *time.Time `json:"termination_confirmed_at,omitempty"`
	TerminationObservation  string     `json:"termination_observation,omitempty"`
	TerminationAttemptError string     `json:"termination_attempt_error,omitempty"`
	TerminationProof        string     `json:"termination_proof,omitempty"`

	AgentLayerBuild      agentLayerBuildIdentity `json:"agent_layer_build,omitempty"`
	MuseRecovery         *museRecoveryBaseline   `json:"muse_recovery,omitempty"`
	MuseRootID           string                  `json:"muse_root_id,omitempty"`
	MuseRootCursor       string                  `json:"muse_root_cursor,omitempty"`
	MuseRootSequence     string                  `json:"muse_root_sequence,omitempty"`
	Sandbox              string                  `json:"sandbox,omitempty"`
	IsolatedHomeID       string                  `json:"isolated_home_id,omitempty"`
	IsolatedContainerID  string                  `json:"isolated_container_id,omitempty"`
	IsolatedDaemonID     string                  `json:"isolated_daemon_id,omitempty"`
	IsolatedCreateIntent bool                    `json:"isolated_create_intent,omitempty"`

	// ReservationExpiresAt marks a record created by `al dispatch reserve`.
	ReservationExpiresAt *time.Time `json:"reservation_expires_at,omitempty"`
	// LaunchDigest is the durable claim marker for a reservation start. Older
	// records contain a launch-argument digest; new records use "claimed".
	LaunchDigest    string `json:"launch_digest,omitempty"`
	Usage           *Usage `json:"usage,omitempty"`
	UsageNormalized bool   `json:"usage_normalized,omitempty"`
}

type dispatchRun struct {
	checkpoint string
	Record     RunRecord
	Dir        string
}

func dispatchStatePath(root string) string {
	return filepath.Join(root, ".agent-layer", "state", dispatchStateDir)
}

func dispatchRunPath(root string) string {
	return filepath.Join(root, projectpaths.Runs)
}

func sessionPath(root string, name string) (string, error) {
	if !validDispatchName(name) {
		return "", exitError(ExitUsage, fmt.Sprintf("invalid dispatch name %q", name))
	}
	return filepath.Join(dispatchStatePath(root), name+".json"), nil
}

func lockPath(root string, name string) (string, error) {
	if !validDispatchName(name) {
		return "", exitError(ExitUsage, fmt.Sprintf("invalid dispatch name %q", name))
	}
	return filepath.Join(dispatchStatePath(root), name+".lock"), nil
}

func validDispatchName(name string) bool {
	if name == "" || len(name) > 128 || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && r != '-' {
			return false
		}
	}
	return true
}

func newDispatchRun(root string, agent string, version string, mode string) (*dispatchRun, error) {
	return createDispatchRun(root, agent, version, mode, Session{}, "", nil)
}

// newReservedDispatchRun creates an invocation record that launches nothing
// until `al dispatch start --reservation` claims it.
func newReservedDispatchRun(root string, expiresAt time.Time) (*dispatchRun, error) {
	return createDispatchRun(root, "", "", dispatchModeFresh, Session{}, "", &expiresAt)
}

// newReservedContinuationRun creates a reserved continuation invocation record
// for an existing conversation that launches nothing until
// `al dispatch continue --reservation` claims it.
func newReservedContinuationRun(root string, session Session, previousRunID string, mode string, expiresAt time.Time) (*dispatchRun, error) {
	return createDispatchRun(root, session.Agent, "", mode, session, previousRunID, &expiresAt)
}

func createDispatchRun(root string, agent string, version string, mode string, session Session, previousRunID string, reservationExpiresAt *time.Time) (*dispatchRun, error) {
	var claudeLineage bool
	if reservationExpiresAt == nil {
		var err error
		claudeLineage, err = providerLineageSupported(agent, version)
		if err != nil {
			return nil, err
		}
	}
	id, err := newUUID()
	if err != nil {
		return nil, wrapExitError(ExitTargetFailure, "allocate dispatch run ID", err)
	}
	dir := filepath.Join(dispatchRunPath(root), id)
	if err := os.MkdirAll(dispatchRunPath(root), 0o700); err != nil {
		return nil, wrapExitError(ExitConfig, "create dispatch run directory", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, wrapExitError(ExitConfig, "create isolated dispatch run directory", err)
	}
	now := time.Now().UTC()
	record := RunRecord{
		ID:                id,
		Name:              session.Name,
		ProviderSessionID: session.ProviderSessionID,
		Agent:             agent,
		ProviderVersion:   version,
		Mode:              mode,
		State:             dispatchStatePending,
		RecoveryState:     recoveryRetrySafe,
		PreviousRunID:     previousRunID,
		// The launcher identity is the only crash evidence for the window
		// before a worker identity is published; without it a run abandoned
		// there could never be reconciled.
		LauncherPID:           os.Getpid(),
		LauncherStartIdentity: processStartIdentity(os.Getpid()),
		StartedAt:             now,
		UpdatedAt:             now,
		AnswerPath:            filepath.Join(dir, "result.md"),
		StdoutPath:            filepath.Join(dir, "provider.stdout"),
		StderrPath:            filepath.Join(dir, "provider.stderr"),
		EventsPath:            filepath.Join(dir, "provider.events"),
		LaunchProtocol:        launchProtocolIntentBeforeStart,
	}
	if reservationExpiresAt != nil {
		record.State = dispatchStateReserved
		record.PromptDelivery = promptNotDelivered
		expires := reservationExpiresAt.UTC()
		record.ReservationExpiresAt = &expires
	}
	if claudeLineage {
		record.LineagePath = filepath.Join(dir, "provider.lineage")
	}
	if err := writeRunRecord(dir, &record); err != nil {
		return nil, err
	}
	return &dispatchRun{Record: record, Dir: dir}, nil
}

func providerLineageSupported(agent string, version string) (bool, error) {
	if agent != AgentClaude {
		return false, nil
	}
	supported, err := claudeLineageSupported(version)
	if err != nil {
		return false, wrapExitError(ExitConfig, "evaluate Claude lineage capability", err)
	}
	return supported, nil
}

func newUUID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(buf)
	return fmt.Sprintf("%s-%s-%s-%s-%s", encoded[:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:]), nil
}

var nameSizes = []string{
	"big", "small", "tiny", "short", "calm", "compact", "micro", "nimble", "slim",
	"wide", "tall", "long", "thin", "thick", "dense", "light", "heavy", "vast",
	"slight", "grand", "mini", "nano", "bulky", "lean", "broad", "narrow", "huge",
	"modest", "spare", "stout", "faint", "solid", "tight", "loose", "deep", "flat",
	"mega",
}
var nameShapes = []string{
	"round", "bright", "silent", "rapid", "steady", "curved", "gentle", "linear",
	"square", "swift", "oval", "sharp", "smooth", "jagged", "planar", "angular",
	"circular", "spiral", "radial", "quiet", "slow", "still", "vivid", "dim",
	"even", "bent", "arched", "conical", "cubic", "blunt", "flared", "tapered",
	"rigid", "polar", "axial", "convex", "concave",
	"red", "blue", "green", "gold", "silver", "amber", "copper", "bronze",
	"azure", "coral", "crimson", "indigo", "violet", "orange", "yellow", "purple",
	"pink", "teal", "navy", "gray", "white", "black", "brown", "scarlet",
	"lucky", "merry", "jolly", "clever", "eager", "bold", "brave", "wild",
	"warm", "cool", "quirky", "plucky", "jaunty", "peppy", "zesty", "zippy",
	"magnetic", "static", "sleek", "shiny", "fiery", "sunny", "playful", "cheery",
}
var nameElectrical = []string{
	"capacitor", "inductor", "resistor", "transistor", "rectifier", "amplifier",
	"diode", "oscillator", "relay", "transformer", "thyristor", "varistor",
	"thermistor", "solenoid", "armature", "stator", "rotor", "breaker", "fuse",
	"switch", "ballast", "coupler", "inverter", "converter", "regulator",
	"encoder", "decoder", "attenuator", "isolator", "jumper", "terminal", "anode",
	"cathode", "winding", "coil", "choke", "sensor",
	"mosfet", "triac", "diac", "zener", "led", "photodiode", "optocoupler",
	"memristor", "comparator", "multiplexer", "battery", "servo", "stepper",
	"speaker", "microphone", "buzzer", "crystal", "antenna", "ferrite", "balun",
	"connector",
}

func randomDispatchName() (string, error) {
	pick := func(values []string) (string, error) {
		if len(values) == 0 {
			return "", errors.New("empty dispatch name vocabulary")
		}
		limit := bigInt(len(values))
		value, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		return values[value.Int64()], nil
	}
	first, err := pick(nameSizes)
	if err != nil {
		return "", err
	}
	second, err := pick(nameShapes)
	if err != nil {
		return "", err
	}
	third, err := pick(nameElectrical)
	if err != nil {
		return "", err
	}
	return first + "-" + second + "-" + third, nil
}

// bigInt is a narrow seam that keeps randomDispatchName's selection readable.
func bigInt(value int) *big.Int { return big.NewInt(int64(value)) }

func reserveSession(root string, run *dispatchRun, retention time.Duration) (Session, error) {
	return reserveSessionWithMaxDepth(root, run, retention, 0)
}

func reserveSessionWithMaxDepth(root string, run *dispatchRun, retention time.Duration, maxDepth int) (Session, error) {
	if err := os.MkdirAll(dispatchStatePath(root), 0o700); err != nil {
		return Session{}, wrapExitError(ExitConfig, "create dispatch state directory", err)
	}
	for attempts := 0; attempts < 256; attempts++ {
		name, err := randomDispatchName()
		if err != nil {
			return Session{}, wrapExitError(ExitTargetFailure, "generate dispatch name", err)
		}
		session, reserved, err := createExclusiveSession(root, name, run, maxDepth)
		if err != nil {
			return Session{}, err
		}
		if reserved {
			return session, nil
		}
	}
	unused, err := unusedDispatchPoolNames(root)
	if err != nil {
		return Session{}, err
	}
	if err := shuffleStrings(unused); err != nil {
		return Session{}, wrapExitError(ExitTargetFailure, "shuffle unused dispatch names", err)
	}
	for _, name := range unused {
		session, reserved, err := createExclusiveSession(root, name, run, maxDepth)
		if err != nil {
			return Session{}, err
		}
		if reserved {
			return session, nil
		}
	}
	return Session{}, dispatchNamePoolExhaustedError(root, retention)
}

func createExclusiveSession(root string, name string, run *dispatchRun, maxDepth int) (Session, bool, error) {
	path, err := sessionPath(root, name)
	if err != nil {
		return Session{}, false, err
	}
	now := time.Now().UTC()
	state := sessionStatePending
	if run.Record.State == dispatchStateReserved {
		state = sessionStateReserved
	}
	session := Session{
		Name: name, Agent: run.Record.Agent, MaxDepth: maxDepth,
		CreatedAt: now, LastUsedAt: now, State: state,
		RunID: run.Record.ID, ActiveRunID: run.Record.ID, ActiveClaimKnown: true,
		Sandbox: run.Record.Sandbox, IsolatedHomeID: run.Record.IsolatedHomeID,
	}
	reserved, err := createJSONExclusive(path, session)
	if err != nil {
		return Session{}, false, wrapExitError(ExitConfig, "reserve dispatch name", err)
	}
	if !reserved {
		return Session{}, false, nil
	}
	previousName := run.Record.Name
	run.Record.Name = name
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		run.Record.Name = previousName
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			return Session{}, false, errors.Join(err, wrapExitError(ExitConfig, "remove failed dispatch reservation", removeErr))
		}
		return Session{}, false, err
	}
	return session, true, nil
}

func unusedDispatchPoolNames(root string) ([]string, error) {
	occupied := make(map[string]struct{})
	entries, err := os.ReadDir(dispatchStatePath(root))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, wrapExitError(ExitConfig, "list dispatch sessions for name allocation", err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		occupied[strings.TrimSuffix(entry.Name(), ".json")] = struct{}{}
	}
	unused := make([]string, 0, dispatchNamePoolCapacity())
	for _, size := range nameSizes {
		for _, shape := range nameShapes {
			for _, electrical := range nameElectrical {
				name := size + "-" + shape + "-" + electrical
				if _, exists := occupied[name]; !exists {
					unused = append(unused, name)
				}
			}
		}
	}
	return unused, nil
}

func dispatchNamePoolCapacity() int {
	return len(nameSizes) * len(nameShapes) * len(nameElectrical)
}

func inDispatchNamePool(name string) bool {
	size, shape, electrical, ok := splitDispatchName(name)
	if !ok {
		return false
	}
	return slices.Contains(nameSizes, size) && slices.Contains(nameShapes, shape) && slices.Contains(nameElectrical, electrical)
}

func splitDispatchName(name string) (string, string, string, bool) {
	first := strings.IndexByte(name, '-')
	if first <= 0 {
		return "", "", "", false
	}
	rest := name[first+1:]
	second := strings.IndexByte(rest, '-')
	if second <= 0 {
		return "", "", "", false
	}
	electrical := rest[second+1:]
	if electrical == "" || strings.ContainsRune(electrical, '-') {
		return "", "", "", false
	}
	return name[:first], rest[:second], electrical, true
}

func shuffleStrings(values []string) error {
	for i := len(values) - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return err
		}
		j := int(n.Int64())
		values[i], values[j] = values[j], values[i]
	}
	return nil
}

func dispatchNamePoolExhaustedError(root string, retention time.Duration) error {
	retained, active, unreadable, err := classifyDispatchPoolOccupancy(root)
	if err != nil {
		return err
	}
	days := int(retention / (24 * time.Hour))
	capacity := dispatchNamePoolCapacity()
	occupancy := fmt.Sprintf(messages.ConfigDispatchNamePoolExhaustedFmt, retained, active, capacity)
	if unreadable > 0 {
		occupancy = fmt.Sprintf(messages.ConfigDispatchNamePoolExhaustedUnreadableFmt, retained, active, unreadable, capacity)
	}
	return exitError(ExitConfig, occupancy+dispatchNamePoolExhaustionGuidance(retained, active, unreadable, days))
}

func dispatchNamePoolExhaustionGuidance(retained, active, unreadable, days int) string {
	parts := make([]string, 0, 3)
	if retained > 0 {
		parts = append(parts, fmt.Sprintf(messages.ConfigDispatchNamePoolRetentionHintFmt, days))
	}
	if active > 0 {
		parts = append(parts, messages.ConfigDispatchNamePoolActiveHint)
	}
	if unreadable > 0 {
		parts = append(parts, messages.ConfigDispatchNamePoolRepairHint)
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

func classifyDispatchPoolOccupancy(root string) (retained int, active int, unreadable int, err error) {
	entries, err := os.ReadDir(dispatchStatePath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, wrapExitError(ExitConfig, "list dispatch sessions for name allocation", err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		if !inDispatchNamePool(name) {
			continue
		}
		if entry.IsDir() {
			unreadable++
			continue
		}
		session, loadErr := loadSession(root, name)
		if errors.Is(loadErr, errDispatchSessionNotFound) {
			// A concurrent retention pass removed it after the listing.
			continue
		}
		if loadErr != nil {
			unreadable++
			continue
		}
		activeClaim, _, reservationUnreadable := dispatchSessionActivity(root, session)
		if reservationUnreadable {
			unreadable++
			continue
		}
		if activeClaim {
			active++
			continue
		}
		retained++
	}
	return retained, active, unreadable, nil
}

func hydrateSessionMCPServers(root string, session *Session) error {
	if session == nil || session.SessionMCPDigest == "" {
		return nil
	}
	if session.SessionMCPID == "" {
		return exitError(ExitConfig, fmt.Sprintf("dispatch session %q is missing session MCP identifier", session.Name))
	}
	servers, err := loadPrivateSessionMCPServers(root, session.SessionMCPID, session.SessionMCPDigest)
	if err != nil {
		return err
	}
	session.SessionMCPServers = servers
	return nil
}

func persistSession(root string, session Session) error {
	path, err := sessionPath(root, session.Name)
	if err != nil {
		return err
	}
	return withSessionLock(root, session.Name, func() error {
		allocatedNewID := false
		if len(session.SessionMCPServers) > 0 {
			if session.SessionMCPID == "" {
				var existing Session
				if readErr := readJSON(path, &existing); readErr == nil && existing.SessionMCPID != "" {
					session.SessionMCPID = existing.SessionMCPID
				} else {
					id, idErr := newUUID()
					if idErr != nil {
						return wrapExitError(ExitTargetFailure, "allocate session MCP identifier", idErr)
					}
					session.SessionMCPID = id
					allocatedNewID = true
				}
			}
			digest, saveErr := persistPrivateSessionMCPServers(root, session.SessionMCPID, session.SessionMCPServers)
			if saveErr != nil {
				return saveErr
			}
			session.SessionMCPDigest = digest
		}
		if err := writeJSONAtomic(path, session); err != nil {
			if allocatedNewID {
				_ = removePrivateSessionMCPServers(root, session.SessionMCPID)
			}
			return err
		}
		return nil
	})
}

// persistOwnedSession updates worker-owned fields on the current on-disk
// session under the session lock, refusing to overwrite if another invocation
// or a pending continuation reservation has taken ownership.
func persistOwnedSession(root string, name string, runID string, update func(*Session)) (Session, error) {
	path, err := sessionPath(root, name)
	if err != nil {
		return Session{}, err
	}
	var updated Session
	err = withSessionLock(root, name, func() error {
		current, err := loadSession(root, name)
		if err != nil {
			return err
		}
		if current.RunID != runID || (current.ActiveClaimKnown && current.ActiveRunID != runID) || current.ContinuationReservationID != "" {
			return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s no longer owns conversation %q", runID, name))
		}
		update(&current)
		if err := writeJSONAtomic(path, current); err != nil {
			return wrapExitError(ExitConfig, "update owned dispatch mapping", err)
		}
		updated = current
		return nil
	})
	return updated, err
}

func claimConversation(root string, name string, runID string) (Session, error) {
	return claimConversationWithMaxDepth(root, name, runID, "", 0, 0)
}

func claimConversationWithMaxDepth(root string, name string, runID string, expectedPrev string, depth int, maxDepth int) (Session, error) {
	var claimed Session
	err := withSessionLock(root, name, func() error {
		path, err := sessionPath(root, name)
		if err != nil {
			return err
		}
		var session Session
		if err := readJSON(path, &session); err != nil {
			return wrapExitError(ExitConfig, "read dispatch mapping for active claim", err)
		}
		if err := checkExplicitDepthCap(depth, session.MaxDepth, maxDepth); err != nil {
			return err
		}
		pending, hasPending, err := settlePendingContinuationReservationLocked(root, &session, time.Now().UTC())
		if err != nil {
			return err
		}
		if hasPending {
			return pendingContinuationReservationError(name, pending.ID)
		}
		if err := hydrateSessionMCPServers(root, &session); err != nil {
			return err
		}
		ownerRunID := sessionOwnerRunID(session)
		if ownerRunID != "" && ownerRunID != runID {
			active, loadErr := loadRunRecord(root, ownerRunID)
			if loadErr == nil && activeClaimBlocksReplacement(active) {
				return exitError(ExitUnavailable, fmt.Sprintf("dispatch conversation %q is already active in run %s", name, ownerRunID))
			}
			if loadErr != nil && !errors.Is(loadErr, errDispatchRunNotFound) {
				return loadErr
			}
		}
		if expectedPrev != "" && session.RunID != expectedPrev {
			return exitError(ExitUnavailable, fmt.Sprintf("dispatch conversation %q advanced to invocation %s while preparing continuation; retry with fresh state", name, session.RunID))
		}
		session.ActiveRunID = runID
		session.ActiveClaimKnown = true
		session.RunID = runID
		if tightened := minPositive(session.MaxDepth, maxDepth); tightened > 0 {
			session.MaxDepth = tightened
		}
		session.LastUsedAt = time.Now().UTC()
		if err := writeJSONAtomic(path, session); err != nil {
			return wrapExitError(ExitConfig, "publish dispatch active claim", err)
		}
		claimed = session
		return nil
	})
	return claimed, err
}

// Retire unused grants even when an ambiguous launch requires keeping
// the provisional ID for diagnosis. Only a proven fresh retry discards it.
func releaseProvisionalSession(root string, session *Session, r RunRecord) (bool, error) {
	if session.RunID != r.ID || session.ProviderSessionID == "" || !r.TerminationConfirmed || (r.Mode != dispatchModeFresh && r.Mode != dispatchModeFork) || r.State == dispatchStateCompleted {
		return false, nil
	}
	if session.Agent == AgentMuse && r.ProviderSessionID == "" {
		if err := musepolicy.RemoveSessionMCPGrant(root, session.ProviderSessionID); err != nil {
			return false, wrapExitError(ExitConfig, "remove provisional Muse session MCP grant", err)
		}
	}
	if !r.freshRetryAllowed() {
		return false, nil
	}
	session.ProviderSessionID = ""
	session.State = sessionStatePending
	return true, nil
}

func releaseConversation(root string, record RunRecord) error {
	return withSessionLock(root, record.Name, func() error {
		return releaseConversationLocked(root, record)
	})
}

func releaseConversationLocked(root string, record RunRecord) error {
	path, err := sessionPath(root, record.Name)
	if err != nil {
		return err
	}
	var session Session
	if err := readJSON(path, &session); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return wrapExitError(ExitConfig, "read dispatch mapping for claim release", err)
	}
	changed, err := releaseProvisionalSession(root, &session, record)
	if err != nil {
		return err
	}
	if session.ActiveRunID == record.ID {
		session.ActiveRunID = ""
		session.ActiveClaimKnown = true
		changed = true
	}
	if session.ContinuationReservationID == record.ID {
		session.ContinuationReservationID = ""
		// Retiring a pending continuation reservation counts as recent
		// conversation activity so a subsequent reserve does not immediately
		// prune a conversation when retention is shorter than reservation expiry.
		if retiredAt := reservationRetirementTime(record); retiredAt.After(session.LastUsedAt) {
			session.LastUsedAt = retiredAt
		}
		changed = true
	}
	if !changed {
		return nil
	}
	return writeJSONAtomic(path, session)
}

func reservationRetirementTime(record RunRecord) time.Time {
	if record.TerminationConfirmedAt != nil {
		return *record.TerminationConfirmedAt
	}
	if record.CompletedAt != nil {
		return *record.CompletedAt
	}
	return time.Time{}
}

func terminalDispatchState(state string) bool {
	switch state {
	case dispatchStateCompleted, dispatchStateFailed, dispatchStateCancelled, dispatchStateInterrupted:
		return true
	default:
		return false
	}
}

// activeClaimBlocksReplacement keeps the conversation owned until termination
// is durably confirmed. Terminal outcome is independent of that proof: a
// cancelled or failed invocation may still have a live or uncertain provider.
func activeClaimBlocksReplacement(record RunRecord) bool {
	return !record.TerminationConfirmed
}

// sessionOwnerRunID resolves the explicit active claim and the compatibility
// representation used before ActiveRunID existed.
func sessionOwnerRunID(session Session) string {
	if session.ActiveRunID != "" {
		return session.ActiveRunID
	}
	if session.ActiveClaimKnown {
		return ""
	}
	return session.RunID
}

func loadSession(root string, name string) (Session, error) {
	path, err := sessionPath(root, name)
	if err != nil {
		return Session{}, err
	}
	var session Session
	if err := readJSON(path, &session); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Opening a dangling symlink also returns not-exist. Only a
			// missing directory entry means the mapping was removed.
			if _, statErr := os.Lstat(path); errors.Is(statErr, fs.ErrNotExist) {
				return Session{}, notFoundExitError(fmt.Sprintf("dispatch session %q was not found", name), errDispatchSessionNotFound)
			}
		}
		return Session{}, wrapExitError(ExitConfig, fmt.Sprintf("read dispatch mapping %q", name), err)
	}
	// A reservation has no agent until `start --reservation` claims it.
	unclaimedReservation := session.State == sessionStateReserved && session.Agent == ""
	if session.Name != name || !validDispatchName(session.Name) || (!isProvider(session.Agent) && !unclaimedReservation) || session.MaxDepth < 0 {
		return Session{}, exitError(ExitConfig, fmt.Sprintf("dispatch session %q is invalid", name))
	}
	if session.SessionSkills != nil {
		normalized, syntaxErr := validateSessionSkillsSyntax(session.SessionSkills)
		if syntaxErr != nil {
			return Session{}, exitError(ExitConfig, fmt.Sprintf("dispatch session %q has invalid session_skills: %v", name, syntaxErr))
		}
		session.SessionSkills = normalized
	}
	if session.Sandbox != "" && session.Sandbox != SandboxIsolated {
		return Session{}, exitError(ExitConfig, fmt.Sprintf("dispatch session %q has invalid sandbox %q", name, session.Sandbox))
	}
	if session.IsolatedHomeID != "" {
		if parseUUID(session.IsolatedHomeID) != nil || session.Sandbox != SandboxIsolated {
			return Session{}, exitError(ExitConfig, fmt.Sprintf("dispatch session %q has invalid isolated_home_id", name))
		}
	}
	return session, nil
}

// pruneExpiredSessions removes inactive, valid mappings whose last use is
// older than the retention window. Corrupt mappings are preserved so normal
// diagnostics can report them instead of silently erasing state.
func pruneExpiredSessions(root string, now time.Time, retention time.Duration, preserveSession string) error {
	entries, err := os.ReadDir(dispatchStatePath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return wrapExitError(ExitConfig, "list dispatch sessions for retention", err)
	}
	cutoff := now.UTC().Add(-retention)
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		if name == preserveSession || !validDispatchName(name) {
			continue
		}
		if err := pruneExpiredSession(root, name, cutoff); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func pruneDispatchEvidence(root string, now time.Time, retention time.Duration) error {
	return pruneDispatchEvidenceExcept(root, now, retention, "")
}

func pruneDispatchEvidenceExcept(root string, now time.Time, retention time.Duration, preserveSession string, preserveRuns ...string) error {
	if err := pruneExpiredSessions(root, now, retention, preserveSession); err != nil {
		return err
	}
	snapshotStart := time.Now()
	sessions, err := listSessions(root)
	if err != nil {
		return err
	}
	current := make(map[string]bool, len(sessions)+len(preserveRuns))
	for _, id := range preserveRuns {
		if id != "" {
			current[id] = true
		}
	}
	activeMuseSessions := make(map[string]bool)
	for _, session := range sessions {
		// Keep the chain needed by an implicit fork while a continuation
		// is active or has failed. Stop at the first confirmed completion.
		for id := session.RunID; id != "" && !current[id]; {
			current[id] = true
			r, loadErr := loadRunRecord(root, id)
			if loadErr != nil || r.Name != session.Name || (r.State == dispatchStateCompleted && r.TerminationConfirmed) {
				break
			}
			id = r.PreviousRunID
		}
		if session.ActiveRunID != "" {
			current[session.ActiveRunID] = true
		}
		if session.ContinuationReservationID != "" {
			current[session.ContinuationReservationID] = true
		}
		if session.Agent == AgentMuse && session.ProviderSessionID != "" {
			activeMuseSessions[session.ProviderSessionID] = true
		}
	}
	if err := musepolicy.PruneSessionMCPGrants(root, activeMuseSessions, snapshotStart.Add(-2*time.Second), func(sessionID string) bool {
		fresh, listErr := listSessions(root)
		if listErr != nil {
			return true
		}
		for _, session := range fresh {
			if session.Agent == AgentMuse && session.ProviderSessionID == sessionID {
				return true
			}
		}
		return false
	}); err != nil {
		return wrapExitError(ExitConfig, "prune expired Muse session MCP grants", err)
	}
	cutoff := now.UTC().Add(-retention)
	for _, runsDir := range []string{dispatchRunPath(root), filepath.Join(root, projectpaths.LegacyRuns)} {
		entries, err := os.ReadDir(runsDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return wrapExitError(ExitConfig, "list dispatch evidence for retention", err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if tombTime, retired := parseRetiredPruningRunDir(entry.Name()); retired {
				if err := cleanupRetiredPruningRunDir(filepath.Join(runsDir, entry.Name()), tombTime, now.UTC()); err != nil {
					return err
				}
				continue
			}
			if parseUUID(entry.Name()) != nil {
				continue
			}
			dir := filepath.Join(runsDir, entry.Name())
			if filepathForRun(root, entry.Name()) != dir {
				continue
			}
			record, loadErr := loadRunRecord(root, entry.Name())
			if loadErr == nil && record.State == dispatchStateReserved {
				if record, loadErr = retireExpiredReservation(root, record.ID, now.UTC()); loadErr != nil {
					return loadErr
				}
			}
			if loadErr != nil || current[entry.Name()] || !record.TerminationConfirmed || !terminalDispatchState(record.State) || record.CompletedAt == nil || !record.CompletedAt.Before(cutoff) {
				continue
			}
			if err := pruneExpiredRunDir(runsDir, entry.Name(), dir, now.UTC()); err != nil {
				return err
			}
		}
	}
	return pruneLegacyFanoutState(root)
}

const (
	pruningRunDirPrefix = ".pruning-"
	retiredPruningGrace = 5 * time.Second
)

func parseRetiredPruningRunDir(name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, pruningRunDirPrefix)
	if !ok {
		return time.Time{}, false
	}
	sep := strings.LastIndexByte(rest, '-')
	if sep <= 0 || parseUUID(rest[:sep]) != nil {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(rest[sep+1:], 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos).UTC(), true
}

// pruneExpiredRunDir coordinates deletion with any concurrent isolated fork
// pinning the run's checkpoint. If a fork holds LOCK_SH, pruning skips the run
// until the next retention pass. Otherwise it renames the directory out of
// sight while holding LOCK_EX and keeps the lock until removal finishes so
// interrupted removals can be retried safely by later retention passes.
func pruneExpiredRunDir(runsDir, entryName, dir string, now time.Time) error {
	lockPath := filepath.Join(dir, isolatedCheckpointLockFile)
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- path is an expired invocation run directory lock file.
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return wrapExitError(ExitConfig, "open dispatch checkpoint retention lock", err)
	}
	defer func() { _ = file.Close() }()
	if err := flockFile(file, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil
		}
		return wrapExitError(ExitConfig, "lock expired dispatch evidence for retention", err)
	}
	if err := removeSessionMCPRuntimeDir(dir); err != nil {
		return err
	}
	tomb := filepath.Join(runsDir, fmt.Sprintf("%s%s-%d", pruningRunDirPrefix, entryName, now.UTC().UnixNano()))
	if err := os.Rename(dir, tomb); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return wrapExitError(ExitConfig, "prune expired dispatch evidence", err)
	}
	if err := os.RemoveAll(tomb); err != nil {
		return wrapExitError(ExitConfig, "prune expired dispatch evidence", err)
	}
	return nil
}

// cleanupRetiredPruningRunDir retries deletion of an already-retired run
// directory left behind by an earlier failed or interrupted prune.
func cleanupRetiredPruningRunDir(dir string, tombTime, now time.Time) error {
	lockPath := filepath.Join(dir, isolatedCheckpointLockFile)
	file, err := os.OpenFile(lockPath, os.O_RDWR, 0o600) // #nosec G304 -- path is an already-retired run directory lock file.
	switch {
	case err == nil:
		defer func() { _ = file.Close() }()
		if lockErr := flockFile(file, unix.LOCK_EX|unix.LOCK_NB); lockErr != nil {
			if errors.Is(lockErr, unix.EWOULDBLOCK) || errors.Is(lockErr, unix.EAGAIN) {
				return nil
			}
			return wrapExitError(ExitConfig, "lock retired dispatch evidence for retention", lockErr)
		}
	case errors.Is(err, fs.ErrNotExist):
		// If the lock file was already unlinked by an active RemoveAll, wait
		// briefly before retrying so concurrent pruners do not race its rmdir.
		if now.Sub(tombTime) < retiredPruningGrace {
			return nil
		}
	default:
		return wrapExitError(ExitConfig, "open retired dispatch evidence lock", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return wrapExitError(ExitConfig, "prune retired dispatch evidence", err)
	}
	return nil
}

// pruneLegacyFanoutState removes the retired synchronous fanout state root.
// Fanouts no longer exist: any remaining manifests were written by an earlier
// version, their synchronous coordinators are gone, and nothing can read or
// change them again.
func pruneLegacyFanoutState(root string) error {
	if err := os.RemoveAll(filepath.Join(root, projectpaths.LegacyTmp, "fanouts")); err != nil {
		return wrapExitError(ExitConfig, "remove retired fanout state", err)
	}
	return nil
}

func pruneExpiredSession(root string, name string, cutoff time.Time) error {
	return withSessionLock(root, name, func() error {
		session, err := loadSession(root, name)
		if errors.Is(err, errDispatchSessionNotFound) {
			// A concurrent retention pass already removed it.
			return nil
		}
		if err != nil {
			// Retention must not hide or erase corrupt state.
			return err
		}
		lastUsed := session.LastUsedAt
		if lastUsed.IsZero() {
			lastUsed = session.CreatedAt
		}
		if session.State == sessionStateReserved {
			// A retired reservation's handle is last used when it was retired,
			// so the handle is kept as long as the invocation evidence.
			if record, err := loadRunRecord(root, session.RunID); err == nil && record.CompletedAt != nil && record.CompletedAt.After(lastUsed) {
				lastUsed = *record.CompletedAt
			}
		}
		if lastUsed.IsZero() || !lastUsed.Before(cutoff) {
			return nil
		}
		active, retiredAt, reservationUnreadable := dispatchSessionActivity(root, session)
		// Reconcile pre-launch invocations whose launcher died before worker
		// publication (for example, SIGKILL mid-checkpoint copy) so retention
		// can reclaim their owned isolated session directory without touching
		// forks whose launcher is still alive.
		if active {
			if activeRunID := sessionOwnerRunID(session); activeRunID != "" {
				if rec, loadErr := loadRunRecord(root, activeRunID); loadErr == nil && rec.State == dispatchStatePending && rec.beforeLaunch() {
					if reconciled, recErr := tryReconcileOrphan(root, rec); recErr == nil && reconciled.TerminationConfirmed {
						active, retiredAt, reservationUnreadable = dispatchSessionActivity(root, session)
					}
				}
			}
		}
		if reservationUnreadable || active || !retiredAt.Before(cutoff) {
			return nil
		}
		path, err := sessionPath(root, name)
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return wrapExitError(ExitConfig, "prune expired dispatch mapping", err)
		}
		if session.SessionMCPID != "" && parseUUID(session.SessionMCPID) == nil {
			_ = removePrivateSessionMCPServers(root, session.SessionMCPID)
		}
		if session.IsolatedHomeID != "" && parseUUID(session.IsolatedHomeID) == nil {
			_ = removeIsolatedSessionDir(root, session.IsolatedHomeID)
		}
		if session.Agent == AgentMuse && session.ProviderSessionID != "" {
			if err := musepolicy.RemoveSessionMCPGrant(root, session.ProviderSessionID); err != nil {
				return wrapExitError(ExitConfig, "prune expired Muse session MCP grant", err)
			}
		}
		return nil
	})
}

// dispatchSessionActivity uses one reservation snapshot for both activity and
// retirement time, including when retirement has not reached the session file.
// Reservation read errors preserve the mapping and feed occupancy diagnostics.
func dispatchSessionActivity(root string, session Session) (active bool, retiredAt time.Time, reservationUnreadable bool) {
	activeRunID := sessionOwnerRunID(session)
	if activeRunID != "" {
		record, err := loadRunRecord(root, activeRunID)
		if err != nil {
			// Retention must not erase a mapping when its active claim cannot be
			// interpreted conservatively. Explicit operations surface the error.
			return true, time.Time{}, false
		}
		if activeClaimBlocksReplacement(record) {
			return true, time.Time{}, false
		}
	}
	if session.ContinuationReservationID != "" {
		record, err := loadContinuationReservation(root, session)
		if err != nil {
			return false, time.Time{}, true
		}
		if record.ID != "" {
			return activeClaimBlocksReplacement(record), reservationRetirementTime(record), false
		}
	}
	return false, time.Time{}, false
}

func withSessionLock(root string, name string, fn func() error) error {
	acquired, err := withSessionLockMode(root, name, unix.LOCK_EX, fn)
	if err != nil {
		return err
	}
	if !acquired {
		return wrapExitError(ExitConfig, "lock dispatch session", errors.New("session lock was not acquired"))
	}
	return nil
}

func tryWithSessionLock(root string, name string, fn func() error) (bool, error) {
	return withSessionLockMode(root, name, unix.LOCK_EX|unix.LOCK_NB, fn)
}

func withSessionLockMode(root string, name string, how int, fn func() error) (bool, error) {
	path, err := lockPath(root, name)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, wrapExitError(ExitConfig, "create dispatch state directory", err)
	}
	return flockAndRun(path, how, "open dispatch session lock", "lock dispatch session", fn)
}

func flockAndRun(path string, how int, openMsg, lockMsg string, fn func() error) (bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- path is validated dispatch state.
	if err != nil {
		return false, wrapExitError(ExitConfig, openMsg, err)
	}
	defer func() { _ = file.Close() }()
	for {
		err = unix.Flock(int(file.Fd()), how) //nolint:gosec // supported Unix file descriptor.
		if errors.Is(err, unix.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return false, nil
		}
		return false, wrapExitError(ExitConfig, lockMsg, err)
	}
	defer func() { _ = unix.Flock(int(file.Fd()), unix.LOCK_UN) }() //nolint:gosec // supported Unix file descriptor.
	return true, fn()
}

func writeRunRecord(dir string, record *RunRecord) error {
	return writeRunRecordWithPublisher(dir, record, writeJSONAtomic)
}

// writeRunRecordWithPublisher publishes the next record revision without
// advancing caller-owned concurrency state until publication succeeds.
func writeRunRecordWithPublisher(dir string, record *RunRecord, publish func(string, any) error) error {
	if record == nil {
		return exitError(ExitConfig, "write nil dispatch run record")
	}
	next := *record
	next.Revision++
	next.UpdatedAt = time.Now().UTC()
	if err := validateRunRecord(next); err != nil {
		return err
	}
	return withRunLock(dir, func() error {
		path := filepath.Join(dir, dispatchRunFile)
		var current RunRecord
		if err := readJSON(path, &current); err == nil {
			if current.Revision != record.Revision {
				return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s changed concurrently (expected revision %d, active revision %d)", record.ID, record.Revision, current.Revision))
			}
			if terminalDispatchState(current.State) {
				return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is already terminal (%s)", record.ID, current.State))
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return wrapExitError(ExitConfig, "read dispatch run record before update", err)
		}
		if err := publish(path, next); err != nil {
			return wrapExitError(ExitConfig, "write dispatch run record", err)
		}
		record.Revision = next.Revision
		record.UpdatedAt = next.UpdatedAt
		return nil
	})
}

func withRunLock(dir string, fn func() error) error {
	acquired, err := withRunLockMode(dir, unix.LOCK_EX, fn)
	if err != nil {
		return err
	}
	if !acquired {
		return wrapExitError(ExitConfig, "lock dispatch run record", errors.New("run lock was not acquired"))
	}
	return nil
}

func tryWithRunLock(dir string, fn func() error) (bool, error) {
	return withRunLockMode(dir, unix.LOCK_EX|unix.LOCK_NB, fn)
}

func withRunLockMode(dir string, how int, fn func() error) (bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	return flockAndRun(filepath.Join(dir, ".record.lock"), how, "open dispatch run lock", "lock dispatch run record", fn)
}

// updateRunEvidence applies a monotonic evidence mutation under the run lock.
// It may run after the outcome is terminal. It cannot change a terminal
// outcome, erase cancellation, un-confirm termination, or lower the launch fence.
func updateRunEvidence(dir string, apply func(*RunRecord) error) (RunRecord, error) {
	var next RunRecord
	err := withRunLock(dir, func() error {
		var err error
		next, err = applyRunEvidenceLocked(dir, apply)
		return err
	})
	return next, err
}

func applyRunEvidenceLocked(dir string, apply func(*RunRecord) error) (RunRecord, error) {
	path := filepath.Join(dir, dispatchRunFile)
	var current RunRecord
	if err := readJSON(path, &current); err != nil {
		return RunRecord{}, wrapExitError(ExitConfig, "read dispatch run record before evidence update", err)
	}
	before := current
	if err := apply(&current); err != nil {
		return RunRecord{}, err
	}
	if before.TerminationConfirmed && !current.TerminationConfirmed {
		return RunRecord{}, exitError(ExitConfig, fmt.Sprintf("dispatch run %s cannot retract termination confirmation", before.ID))
	}
	if before.LaunchFenced && !current.LaunchFenced {
		return RunRecord{}, exitError(ExitConfig, fmt.Sprintf("dispatch run %s cannot lower its launch fence", before.ID))
	}
	if before.State == dispatchStateCancelled && current.State != dispatchStateCancelled {
		return RunRecord{}, exitError(ExitConfig, fmt.Sprintf("dispatch run %s cannot erase cancellation", before.ID))
	}
	if terminalDispatchState(before.State) && current.State != before.State {
		return RunRecord{}, exitError(ExitConfig, fmt.Sprintf("dispatch run %s cannot change terminal outcome %s", before.ID, before.State))
	}
	if before.TerminationConfirmed {
		current.TerminationConfirmed = true
		if current.TerminationConfirmedAt == nil {
			current.TerminationConfirmedAt = before.TerminationConfirmedAt
		}
	}
	if current == before {
		return current, nil
	}
	current.Revision++
	current.UpdatedAt = time.Now().UTC()
	if err := validateRunRecord(current); err != nil {
		return RunRecord{}, err
	}
	if err := writeJSONAtomic(path, current); err != nil {
		return RunRecord{}, wrapExitError(ExitConfig, "write dispatch run evidence", err)
	}
	return current, nil
}

func loadRunRecord(root string, id string) (RunRecord, error) {
	if err := parseUUID(id); err != nil {
		return RunRecord{}, exitError(ExitUsage, fmt.Sprintf("dispatch run ID %q is invalid", id))
	}
	dir := filepathForRun(root, id)
	path := filepath.Join(dir, dispatchRunFile)
	var record RunRecord
	if err := readJSON(path, &record); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// A dangling symlink also returns not-exist when opened. Keep
			// unreadable evidence distinct from a missing record.
			if _, statErr := os.Lstat(path); errors.Is(statErr, fs.ErrNotExist) {
				return RunRecord{}, notFoundExitError(fmt.Sprintf("dispatch run %q was not found", id), errDispatchRunNotFound)
			}
		}
		return RunRecord{}, wrapExitError(ExitConfig, "read dispatch run record", err)
	}
	if record.ID != id {
		return RunRecord{}, exitError(ExitConfig, fmt.Sprintf("dispatch run %q is invalid", id))
	}
	if err := validateRunRecord(record); err != nil {
		return RunRecord{}, err
	}
	return record, nil
}

func validateRunRecord(record RunRecord) error {
	if record.Fork != nil && (!validDispatchName(record.Fork.Handle) || parseUUID(record.Fork.InvocationID) != nil || record.Fork.SessionID == "" || record.Fork.Checkpoint == "") {
		return exitError(ExitConfig, "invalid dispatch fork origin")
	}
	validState := map[string]bool{dispatchStateReserved: true, dispatchStatePending: true, dispatchStateStarting: true, dispatchStateRunning: true, dispatchStateCompleted: true, dispatchStateFailed: true, dispatchStateCancelled: true, dispatchStateInterrupted: true}
	validRecovery := map[string]bool{recoveryRetrySafe: true, recoveryResumeRequired: true, recoveryAcceptanceUnknown: true, recoveryNotResumable: true}
	if !validState[record.State] || !validRecovery[record.RecoveryState] {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has invalid execution/recovery state %q/%q", record.ID, record.State, record.RecoveryState))
	}
	if record.State == dispatchStateReserved && record.ReservationExpiresAt == nil {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q is reserved without an expiry", record.ID))
	}
	if !terminalDispatchState(record.State) && record.CompletedAt != nil {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q is nonterminal with a completion timestamp", record.ID))
	}
	if terminalDispatchState(record.State) && record.CompletedAt == nil {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q is terminal without a completion timestamp", record.ID))
	}
	if !terminalDispatchState(record.State) && record.TerminalExitCode != 0 {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q is nonterminal with terminal exit code %d", record.ID, record.TerminalExitCode))
	}
	if record.State == dispatchStateCompleted && record.TerminalExitCode != 0 {
		return exitError(ExitConfig, fmt.Sprintf("completed dispatch run %q has terminal exit code %d", record.ID, record.TerminalExitCode))
	}
	if record.TerminalExitCode < 0 || record.TerminalExitCode > 255 {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has invalid terminal exit code %d", record.ID, record.TerminalExitCode))
	}
	if record.State == dispatchStateCompleted && record.RecoveryState != recoveryResumeRequired && record.RecoveryState != recoveryNotResumable {
		return exitError(ExitConfig, fmt.Sprintf("completed dispatch run %q has invalid recovery state %q", record.ID, record.RecoveryState))
	}
	if record.RecoveryState == recoveryNotResumable && !record.NotResumable {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q reports not_resumable without provider evidence", record.ID))
	}
	if record.LaunchProtocol != "" && record.LaunchProtocol != launchProtocolIntentBeforeStart {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has unknown launch protocol %q", record.ID, record.LaunchProtocol))
	}
	if record.TerminationConfirmed && record.TerminationConfirmedAt == nil {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q is termination-confirmed without a confirmation timestamp", record.ID))
	}
	if !record.TerminationConfirmed && record.TerminationConfirmedAt != nil {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has a confirmation timestamp without termination confirmation", record.ID))
	}
	if record.TerminationConfirmed && !record.LaunchFenced {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q is termination-confirmed without a launch fence", record.ID))
	}
	if record.FailureKind != "" {
		if strings.TrimSpace(record.FailureKind) != record.FailureKind {
			return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has invalid failure kind %q", record.ID, record.FailureKind))
		}
		if record.State != dispatchStateFailed && record.State != dispatchStateInterrupted {
			return exitError(ExitConfig, fmt.Sprintf("dispatch run %q in state %q cannot record failure kind %q", record.ID, record.State, record.FailureKind))
		}
	}
	if record.Sandbox != "" && record.Sandbox != SandboxIsolated {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has invalid sandbox %q", record.ID, record.Sandbox))
	}
	if record.IsolatedHomeID != "" {
		if parseUUID(record.IsolatedHomeID) != nil || record.Sandbox != SandboxIsolated {
			return exitError(ExitConfig, fmt.Sprintf("dispatch run %q has invalid isolated_home_id", record.ID))
		}
	}
	if (record.IsolatedContainerID != "" || record.IsolatedDaemonID != "" || record.IsolatedCreateIntent) && record.Sandbox != SandboxIsolated {
		return exitError(ExitConfig, fmt.Sprintf("dispatch run %q records isolated container state without isolated sandbox", record.ID))
	}
	return nil
}

func parseUUID(value string) error {
	if len(value) != 36 {
		return errors.New("invalid UUID length")
	}
	for index, r := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if r != '-' {
				return errors.New("invalid UUID separator")
			}
			continue
		}
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return errors.New("invalid UUID character")
		}
	}
	return nil
}

func writeJSONAtomic(path string, value any) error {
	return publishJSON(path, value, os.Rename)
}

// createJSONExclusive publishes value at path only if path does not exist yet.
// link(2) never replaces an existing name, so concurrent creators of the same
// path lose with false, and readers never observe an empty or partial file,
// even if this process dies mid-write.
func createJSONExclusive(path string, value any) (bool, error) {
	err := publishJSON(path, value, os.Link)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

// publishJSON encodes value as one JSON line and exposes it at path with
// publish.
func publishJSON(path string, value any, publish func(oldpath, newpath string) error) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return publishBytes(path, append(data, '\n'), publish)
}

// publishBytes writes data to a synced private temporary file beside path,
// then exposes it at path with publish.
func publishBytes(path string, data []byte, publish func(oldpath, newpath string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".dispatch-*.tmp")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer func() { _ = os.Remove(temp) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return publish(temp, path)
}

// readJSON decodes exactly one JSON value from persisted dispatch state.
// Unknown fields are ignored because other al versions share these files:
// newer ones add fields, and older ones left since-retired fields behind.
func readJSON(path string, target any) error {
	file, err := fsutil.OpenRegularFile(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	decoder := json.NewDecoder(file)
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("contains multiple JSON values")
		}
		return err
	}
	return nil
}

func listSessions(root string) ([]Session, error) {
	entries, err := os.ReadDir(dispatchStatePath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return []Session{}, nil
	}
	if err != nil {
		return nil, wrapExitError(ExitConfig, "list dispatch sessions", err)
	}
	sessions := make([]Session, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		if !validDispatchName(name) {
			return nil, exitError(ExitConfig, fmt.Sprintf("invalid dispatch state file %q", entry.Name()))
		}
		session, err := loadSession(root, name)
		if errors.Is(err, errDispatchSessionNotFound) {
			// A concurrent retention pass removed it after the listing.
			continue
		}
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].Name < sessions[j].Name })
	return sessions, nil
}

func isProvider(agent string) bool {
	return agent == AgentClaude || agent == AgentCodex || agent == AgentAntigravity || agent == AgentGrok || agent == AgentMuse
}

func processAlive(pid int) (string, error) {
	status, err := observeProcessStatus(pid)
	if status == processStatusZombie {
		return processStatusDead, nil
	}
	return status, err
}

func observeProcessStatus(pid int) (string, error) {
	if pid == 0 {
		return statusUnknown, nil
	}
	live, err := ownedprocess.PIDLive(pid)
	switch {
	case err == nil && live:
		return processStatusAlive, nil
	case err == nil:
		return processStatusZombie, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ESRCH):
		// A missing /proc entry may mean the process is hidden or /proc
		// is unavailable. Confirm that the PID is gone before reconciling.
		killErr := syscall.Kill(pid, 0)
		if errors.Is(killErr, syscall.ESRCH) {
			return processStatusDead, nil
		}
		err = errors.Join(err, killErr)
	}
	return statusUnknown, fmt.Errorf("cannot determine liveness of PID %d: %w", pid, err)
}
