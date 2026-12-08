//go:build !windows

package luna

import (
	"errors"
	"fmt"
	"os"
	"time"
)

func stopRunningInstance(status InstanceStatus) error {
	if !status.Running {
		return nil
	}
	process, err := os.FindProcess(status.PID)
	if err != nil {
		return err
	}
	defer process.Release()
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
