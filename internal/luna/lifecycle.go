package luna

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

var ErrAlreadyRunning = errors.New("a Luna instance is already running for this configuration")

const lifecycleStartupTimeout = 10 * time.Second

// InstanceState is the small, human-readable status record written while a
// Luna process owns its configuration lock. It deliberately contains no
// credentials.
type InstanceState struct {
	PID        int                       `json:"pid"`
	Version    string                    `json:"version"`
	ConfigPath string                    `json:"config_path"`
	StartedAt  time.Time                 `json:"started_at"`
	KeepAwake  *protocol.KeepAwakeStatus `json:"keep_awake,omitempty"`
}

type InstanceStatus struct {
	InstanceState
	Running   bool   `json:"running"`
	LockPath  string `json:"lock_path"`
	StatePath string `json:"state_path"`
}

type instance struct {
	mu        sync.Mutex
	lockFile  *os.File
	statePath string
	state     InstanceState
	closed    bool
}

type logCloser interface{ Close() error }

func normalizeConfigPath(configPath string) (string, error) {
	if strings.TrimSpace(configPath) == "" {
		configPath = DefaultConfigPath()
	}
	absolute, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	absolute = filepath.Clean(absolute)
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return filepath.Clean(resolved), nil
	}
	// The config file may not exist for a command such as `start` before the
	// first enrollment. Resolve an existing parent so equivalent symlinked
	// paths still share one lock.
	parent := filepath.Dir(absolute)
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(resolved, filepath.Base(absolute)), nil
	}
	return absolute, nil
}

func lifecyclePaths(configPath string) (normalized, lockPath, statePath string, err error) {
	normalized, err = normalizeConfigPath(configPath)
	if err != nil {
		return "", "", "", err
	}
	return normalized, normalized + ".lock", normalized + ".state.json", nil
}

func acquireInstance(configPath, version string) (*instance, error) {
	normalized, lockPath, statePath, err := lifecyclePaths(configPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create Luna state directory: %w", err)
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Luna instance lock: %w", err)
	}
	if err := tryLock(file); err != nil {
		_ = file.Close()
		if errors.Is(err, errLockBusy) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("lock Luna configuration: %w", err)
	}
	state := InstanceState{PID: os.Getpid(), Version: version, ConfigPath: normalized, StartedAt: time.Now().UTC()}
	if err := writeInstanceState(statePath, state); err != nil {
		_ = unlock(file)
		_ = file.Close()
		return nil, err
	}
	return &instance{lockFile: file, statePath: statePath, state: state}, nil
}

func writeInstanceState(path string, state InstanceState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write Luna state: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("protect Luna state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit Luna state: %w", err)
	}
	return nil
}

func (i *instance) setKeepAwake(status protocol.KeepAwakeStatus) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return errors.New("Luna instance is closed")
	}
	next := i.state
	next.KeepAwake = &status
	if err := writeInstanceState(i.statePath, next); err != nil {
		return err
	}
	i.state = next
	return nil
}

func (i *instance) Close() error {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil
	}
	i.closed = true
	if state, err := readInstanceState(i.statePath); err == nil && state.PID == i.state.PID {
		_ = os.Remove(i.statePath)
	}
	unlockErr := unlock(i.lockFile)
	closeErr := i.lockFile.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

func readInstanceState(path string) (InstanceState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return InstanceState{}, err
	}
	var state InstanceState
	if err := json.Unmarshal(data, &state); err != nil {
		return InstanceState{}, err
	}
	return state, nil
}

func Status(configPath, currentVersion string) (InstanceStatus, error) {
	normalized, lockPath, statePath, err := lifecyclePaths(configPath)
	if err != nil {
		return InstanceStatus{}, err
	}
	status := InstanceStatus{InstanceState: InstanceState{ConfigPath: normalized, Version: currentVersion}, LockPath: lockPath, StatePath: statePath}
	state, err := readInstanceState(statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if legacy := legacyProcessIDs(normalized); len(legacy) > 0 {
				status.Running = true
				status.PID = legacy[0]
				status.Version = ""
			}
			return status, nil
		}
		return status, fmt.Errorf("read Luna state: %w", err)
	}
	status.InstanceState = state
	status.LockPath, status.StatePath = lockPath, statePath
	if state.PID > 0 && processAlive(state.PID) {
		if processMatches(state.PID, normalized) {
			status.Running = true
			return status, nil
		}
		// Keep a state record while the PID is still alive. Process command-line
		// inspection can briefly fail while a service is starting, and removing
		// the record here would turn the same instance into an unversioned legacy
		// process on the next status check. A live but unconfirmed PID is not
		// reported as running, so callers can retry without trusting an unrelated
		// process.
		if status.KeepAwake != nil {
			power := *status.KeepAwake
			power.Active = false
			power.Reason = "Luna process identity could not be confirmed"
			status.KeepAwake = &power
		}
		return status, nil
	}
	// A process can disappear without running its cleanup path. Do not leave a
	// stale status record that would confuse the installer or a human operator.
	_ = os.Remove(statePath)
	status.InstanceState = InstanceState{ConfigPath: normalized, Version: currentVersion}
	if legacy := legacyProcessIDs(normalized); len(legacy) > 0 {
		status.Running = true
		status.PID = legacy[0]
		status.Version = ""
	}
	return status, nil
}

func stopInstance(configPath string) error {
	status, err := Status(configPath, "")
	if err != nil {
		return err
	}
	if !status.Running {
		return nil
	}
	process, err := os.FindProcess(status.PID)
	if err != nil {
		return err
	}
	defer process.Release()
	if status.PID == os.Getpid() {
		return errors.New("cannot stop the current Luna process from itself")
	}
	if !processMatches(status.PID, status.ConfigPath) {
		return fmt.Errorf("Luna process %d no longer matches its configuration", status.PID)
	}
	if err := signalTerminate(process); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop Luna process %d: %w", status.PID, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(status.PID) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Recheck the command line immediately before escalation so a reused PID
	// can never receive a signal intended for Luna.
	if !processMatches(status.PID, status.ConfigPath) {
		return fmt.Errorf("Luna process %d did not stop and no longer matches its configuration", status.PID)
	}
	if err := signalKill(process); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("force-stop Luna process %d: %w", status.PID, err)
	}
	for time.Now().Before(deadline.Add(2 * time.Second)) {
		if !processAlive(status.PID) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("Luna process %d did not exit after termination", status.PID)
}

// Stop asks the configured Luna process to exit and escalates only after the
// same PID and configuration have been revalidated.
func Stop(configPath string) error {
	if err := setLoginWatchPaused(configPath, true); err != nil {
		return err
	}
	return stopInstance(configPath)
}

// An explicit stop pauses the Windows installation watchdog until a user
// explicitly starts Luna again. An unexpected process exit leaves no marker.
func setLoginWatchPaused(configPath string, paused bool) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	config, err := normalizeConfigPath(configPath)
	if err != nil {
		return err
	}
	if _, err := os.Stat(config + ".watch.ps1"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	marker := config + ".watch-paused"
	if paused {
		return os.WriteFile(marker, nil, 0600)
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func Start(configPath, version, executable string) (int, error) {
	if strings.TrimSpace(executable) == "" {
		return 0, errors.New("Luna executable path is required")
	}
	status, err := Status(configPath, version)
	if err != nil {
		return 0, err
	}
	if status.Running {
		return 0, ErrAlreadyRunning
	}
	configPath = status.ConfigPath
	if legacy := legacyProcessIDs(configPath); len(legacy) > 0 {
		return 0, fmt.Errorf("%w (existing process %d uses this configuration)", ErrAlreadyRunning, legacy[0])
	}
	cmd, logs, err := detachedRunCommand(executable, configPath)
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		_ = logs.Close()
		return 0, fmt.Errorf("start Luna process: %w", err)
	}
	pid := cmd.Process.Pid
	_ = logs.Close()
	_ = cmd.Process.Release()
	// Run writes its state before making a network connection, so a short
	// bounded wait gives callers a useful error for malformed binaries/configs
	// without waiting for Terra to become reachable.
	deadline := time.Now().Add(lifecycleStartupTimeout)
	for time.Now().Before(deadline) {
		status, err = Status(configPath, version)
		if err == nil && status.Running && status.PID == pid {
			if state, stateErr := readInstanceState(status.StatePath); stateErr == nil && state.PID == pid {
				return status.PID, setLoginWatchPaused(configPath, false)
			}
		}
		if err == nil && status.Running && status.PID != pid {
			// Another concurrent start won the configuration lock. Wait for
			// our child to observe ErrAlreadyRunning, then report the same
			// deterministic error to this caller.
			if !processAlive(pid) {
				return 0, ErrAlreadyRunning
			}
		}
		if !processAlive(pid) {
			if latest, latestErr := Status(configPath, version); latestErr == nil && latest.Running && latest.PID != pid {
				return 0, ErrAlreadyRunning
			}
			return 0, fmt.Errorf("Luna process exited during startup; see %s", stateLogPath(configPath))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status.Running && status.PID == pid {
		if state, stateErr := readInstanceState(status.StatePath); stateErr == nil && state.PID == pid {
			return status.PID, setLoginWatchPaused(configPath, false)
		}
	}
	if status.Running && status.PID != pid {
		return 0, ErrAlreadyRunning
	}
	return 0, fmt.Errorf("Luna process did not report running state; see %s", stateLogPath(configPath))
}

func stateLogPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "luna.err")
}

type multiCloser struct{ files []*os.File }

func (m *multiCloser) Close() error {
	var first error
	for _, file := range m.files {
		if err := file.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
