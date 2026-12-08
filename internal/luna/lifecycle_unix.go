//go:build darwin || linux

package luna

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
	defer process.Release()
	if err := process.Signal(syscall.Signal(0)); err != nil {
		return errors.Is(err, syscall.EPERM)
	}
	return !processZombie(pid)
}

func lunaArgsMatch(pid int, args []string, configPath string) bool {
	if len(args) < 2 {
		return false
	}
	// A legacy shell launcher can have its interpreter first in argv.
	switch filepath.Base(args[0]) {
	case "sh", "bash", "dash":
		if len(args) < 3 || strings.HasPrefix(args[1], "-") {
			return false
		}
		args = args[1:]
	}
	exe := filepath.Base(args[0])
	if exe != "mcpc-luna" && !strings.HasPrefix(exe, "mcpc-luna-") {
		return false
	}
	args = args[1:]
	if args[0] == "run" {
		args = args[1:]
	} else if !strings.HasPrefix(args[0], "-") {
		return false
	}
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		if flag != "--config" && flag != "-config" {
			continue
		}
		if !inline && i+1 < len(args) {
			value = args[i+1]
		}
		if value == "" {
			return false
		}
		if !filepath.IsAbs(value) {
			cwd, err := processWorkingDirectory(pid)
			if err != nil {
				return false
			}
			value = filepath.Join(cwd, value)
		}
		normalized, err := normalizeConfigPath(value)
		return err == nil && normalized == configPath
	}
	return false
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
	cmd.Env = append(os.Environ(), "MCPC_LUNA_BACKGROUND_CONFIG="+configPath)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Close-on-exec is not used for the child's standard streams; return a
	// small closer that releases both descriptors in the parent after Start.
	return cmd, &multiCloser{files: []*os.File{stdout, stderr}}, nil
}
