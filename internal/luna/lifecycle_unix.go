//go:build darwin || linux

package luna

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
