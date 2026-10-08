//go:build windows

package keepawake

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	windowsESContinuous      uint32 = 0x80000000
	windowsESSystemRequired  uint32 = 0x00000001
	windowsESDisplayRequired uint32 = 0x00000002
)

var windowsSetThreadExecutionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")

func acquire(mode Mode) (io.Closer, error) {
	return acquireWindows(mode, setWindowsExecutionState)
}

func setWindowsExecutionState(flags uint32) error {
	previous, _, err := windowsSetThreadExecutionState.Call(uintptr(flags))
	if previous != 0 {
		return nil
	}
	if err == nil || errors.Is(err, syscall.Errno(0)) {
		return errors.New("SetThreadExecutionState failed")
	}
	return fmt.Errorf("SetThreadExecutionState: %w", err)
}

type windowsAssertion struct {
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	err      error // Written before done closes; subsequent Close calls share it.
}

func (assertion *windowsAssertion) Close() error {
	assertion.stopOnce.Do(func() { close(assertion.stop) })
	<-assertion.done
	return assertion.err
}

// Execution state belongs to an OS thread, not to the process. Keep that
// thread reserved until Close, and clear the assertion on the same thread.
// The assertion affects automatic idle sleep only: it neither dismisses a
// screensaver nor overrides a user's explicit sleep, lock, or lid action.
func acquireWindows(mode Mode, setState func(uint32) error) (io.Closer, error) {
	flags := windowsESContinuous | windowsESSystemRequired
	switch mode {
	case System:
	case Display:
		flags |= windowsESDisplayRequired
	default:
		return nil, fmt.Errorf("unsupported Windows keep-awake mode %q", mode)
	}
	assertion := &windowsAssertion{stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan error)
	go func() {
		runtime.LockOSThread()
		// A failed clear must not return this thread to Go's pool with an
		// assertion still attached. Returning while locked retires the thread;
		// Go terminates ordinary threads but parks the initial process thread.
		// Report the failure so the caller can surface it. Process exit always
		// releases any assertion that the failed clear might have left behind.
		cleared := false
		defer func() {
			if cleared {
				runtime.UnlockOSThread()
			}
			close(assertion.done)
		}()
		clear := func() error {
			err := setState(windowsESContinuous)
			cleared = err == nil
			if err != nil {
				return fmt.Errorf("release Windows keep-awake assertion: %w", err)
			}
			return nil
		}
		if err := setState(flags); err != nil {
			ready <- errors.Join(fmt.Errorf("acquire Windows keep-awake assertion: %w", err), clear())
			return
		}
		ready <- nil
		<-assertion.stop
		assertion.err = clear()
	}()
	if err := <-ready; err != nil {
		<-assertion.done
		return nil, err
	}
	return assertion, nil
}
