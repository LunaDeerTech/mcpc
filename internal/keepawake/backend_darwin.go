//go:build darwin

package keepawake

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const caffeinateStartupGrace = 150 * time.Millisecond

// caffeinate uses per-process IOKit assertions; it does not change pmset
// preferences. Watching Luna's PID also releases them if Luna is killed without
// getting an opportunity to call Close.
func acquire(mode Mode) (io.Closer, error) {
	command, err := caffeinateCommand(mode, os.Getpid())
	if err != nil {
		return nil, err
	}
	return startCaffeinate(command)
}

func caffeinateCommand(mode Mode, parentPID int) (*exec.Cmd, error) {
	flags := "-i"
	switch mode {
	case System:
	case Display:
		flags = "-di"
	default:
		return nil, fmt.Errorf("unsupported keep-awake mode %q", mode)
	}
	return exec.Command("/usr/bin/caffeinate", flags, "-w", strconv.Itoa(parentPID)), nil
}

type caffeinateAssertion struct {
	command  *exec.Cmd
	done     chan struct{}
	stderr   limitedDiagnostic
	waitErr  error // Written by the sole waiter before done is closed.
	once     sync.Once
	stopping atomic.Bool
	closeErr error
}

// Diagnostics are only read after Wait completes. Returning the original write
// length lets the process finish normally even when stderr has been truncated.
type limitedDiagnostic struct{ strings.Builder }

func (d *limitedDiagnostic) Write(p []byte) (int, error) {
	length := len(p)
	if remaining := 4096 - d.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = d.Builder.Write(p)
	}
	return length, nil
}

func startCaffeinate(command *exec.Cmd) (*caffeinateAssertion, error) {
	a := &caffeinateAssertion{command: command, done: make(chan struct{})}
	command.Stderr = &a.stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start macOS keep-awake assertion: %w", err)
	}
	go func() {
		a.waitErr = command.Wait()
		close(a.done)
	}()

	// caffeinate has no readiness protocol. Catch immediate launch/assertion
	// failures without waiting indefinitely for a command that should stay alive.
	timer := time.NewTimer(caffeinateStartupGrace)
	defer timer.Stop()
	select {
	case <-a.done:
		return nil, a.exitError("macOS keep-awake helper exited during startup")
	case <-timer.C:
	}
	select {
	case <-a.done:
		return nil, a.exitError("macOS keep-awake helper exited during startup")
	default:
		return a, nil
	}
}

func (a *caffeinateAssertion) exitError(message string) error {
	if detail := strings.TrimSpace(a.stderr.String()); detail != "" {
		message += ": " + detail
	}
	if a.waitErr != nil {
		return fmt.Errorf("%s: %w", message, a.waitErr)
	}
	return errors.New(message)
}

// Done closes once the helper has exited and has been reaped. Err is safe to
// call at any time; it returns nil while running or after an intentional Close,
// and a diagnostic for every unexpected exit (including a zero exit status).
func (a *caffeinateAssertion) Done() <-chan struct{} { return a.done }

func (a *caffeinateAssertion) Err() error {
	select {
	case <-a.done:
		if !a.stopping.Load() {
			return a.exitError("macOS keep-awake helper exited unexpectedly")
		}
	default:
	}
	return nil
}

func (a *caffeinateAssertion) Close() error {
	a.once.Do(func() {
		select {
		case <-a.done:
			a.closeErr = a.Err()
			return
		default:
		}

		a.stopping.Store(true)

		// Killing only the helper drops its process-owned assertions immediately.
		// A single Wait goroutine always reaps it, including after early failures.
		err := a.command.Process.Kill()
		if errors.Is(err, os.ErrProcessDone) {
			err = nil
		}
		if err != nil {
			a.closeErr = fmt.Errorf("stop macOS keep-awake helper: %w", err)
		}
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-a.done:
		case <-timer.C:
			a.closeErr = errors.Join(a.closeErr, errors.New("timed out waiting for macOS keep-awake helper to exit"))
		}
	})
	return a.closeErr
}
