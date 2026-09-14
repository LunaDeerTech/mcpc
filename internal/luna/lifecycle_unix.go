//go:build darwin || linux

package luna

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var errLockBusy = errors.New("Luna instance lock is busy")

func tryLock(file *os.File) error {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return errLockBusy
		}
		return err
	}
	return nil
}

func unlock(file *os.File) error {
	if file == nil {
		return nil
	}
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

func signalTerminate(process *os.Process) error { return process.Signal(syscall.SIGTERM) }
func signalKill(process *os.Process) error      { return process.Signal(syscall.SIGKILL) }

func processAlive(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if err := process.Signal(syscall.Signal(0)); err != nil {
		return errors.Is(err, syscall.EPERM)
	}
	// Signal(0) still succeeds for a zombie until its parent reaps it. Treat
	// that state as exited so stop does not wait or escalate forever.
	state, err := exec.Command("ps", "-p", strconvItoa(pid), "-o", "state=").Output()
	if err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "Z") {
		return false
	}
	return true
}

func processCommandLine(pid int) string {
	command := exec.Command("ps", "-p", strconvItoa(pid), "-o", "command=")
	output, err := command.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func processMatches(pid int, configPath string) bool {
	if pid == os.Getpid() {
		return true
	}
	line := processCommandLine(pid)
	return lunaCommandMatches(line, configPath)
}

func lunaCommandMatches(line, configPath string) bool {
	if line == "" || !strings.Contains(line, "mcpc-luna") || !hasConfigArgument(line, configPath) {
		return false
	}
	return strings.Contains(line, " run ") || strings.Contains(line, "mcpc-luna --config")
}

func hasConfigArgument(line, configPath string) bool {
	pair := "--config " + configPath
	equal := "--config=" + configPath
	if index := strings.Index(line, pair); index >= 0 {
		next := index + len(pair)
		if next == len(line) || line[next] == ' ' {
			return true
		}
	}
	if index := strings.Index(line, equal); index >= 0 {
		next := index + len(equal)
		if next == len(line) || line[next] == ' ' {
			return true
		}
	}
	// ps may print a symlinked spelling of the path that was passed to the
	// process (for example /var versus /private/var on macOS). Compare parsed
	// argument values after applying the same normalization used by the lock.
	fields := strings.Fields(line)
	for index, field := range fields {
		candidate := ""
		switch {
		case field == "--config" && index+1 < len(fields):
			candidate = fields[index+1]
		case strings.HasPrefix(field, "--config="):
			candidate = strings.TrimPrefix(field, "--config=")
		}
		if candidate == "" {
			continue
		}
		if normalized, err := normalizeConfigPath(candidate); err == nil && normalized == configPath {
			return true
		}
	}
	return false
}

func legacyProcessIDs(configPath string) []int {
	normalized, err := normalizeConfigPath(configPath)
	if err != nil {
		return nil
	}
	output, err := exec.Command("ps", "-axo", "pid=,uid=,command=").Output()
	if err != nil {
		return nil
	}
	uid := strconv.Itoa(os.Getuid())
	var pids []int
	for _, raw := range strings.Split(string(output), "\n") {
		fields := strings.Fields(raw)
		if len(fields) < 3 || fields[1] != uid {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		line := strings.Join(fields[2:], " ")
		if lunaCommandMatches(line, normalized) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func strconvItoa(value int) string {
	// Keeping this helper here avoids importing strconv in every platform file.
	return fmt.Sprintf("%d", value)
}

func detachedRunCommand(executable, configPath string) (*exec.Cmd, logCloser, error) {
	logPath := filepath.Join(filepath.Dir(configPath), "luna.log")
	errPath := filepath.Join(filepath.Dir(configPath), "luna.err")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return nil, nil, err
	}
	stdout, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	stderr, err := os.OpenFile(errPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = stdout.Close()
		return nil, nil, err
	}
	cmd := exec.Command(executable, "run", "--config", configPath)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Close-on-exec is not used for the child's standard streams; return a
	// small closer that releases both descriptors in the parent after Start.
	return cmd, &multiCloser{files: []*os.File{stdout, stderr}}, nil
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
