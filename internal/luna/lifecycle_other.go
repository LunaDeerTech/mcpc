//go:build !darwin && !linux && !windows

package luna

import (
	"errors"
	"os"
	"os/exec"
)

var errLockBusy = errors.New("Luna instance lock is busy")

func tryLock(_ *os.File) error { return nil }
func unlock(_ *os.File) error  { return nil }

func signalTerminate(process *os.Process) error { return process.Kill() }
func signalKill(process *os.Process) error      { return process.Kill() }
func processAlive(pid int) bool {
	process, err := os.FindProcess(pid)
	return err == nil && process != nil
}
func processMatches(pid int, _ string) bool { return processAlive(pid) }
func legacyProcessIDs(_ string) []int       { return nil }

func detachedRunCommand(executable, configPath string) (*exec.Cmd, logCloser, error) {
	return nil, nil, errors.New("detached Luna processes are unsupported on this platform")
}
