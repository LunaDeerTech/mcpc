//go:build windows

package keepawake

import (
	"errors"
	"runtime"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsExecutionStateSmoke(t *testing.T) {
	for _, mode := range []Mode{System, Display} {
		t.Run(string(mode), func(t *testing.T) {
			assertion, err := acquire(mode)
			if err != nil {
				t.Fatalf("acquire native execution state: %v", err)
			}
			if err := assertion.Close(); err != nil {
				t.Fatalf("release native execution state: %v", err)
			}
		})
	}
}

func TestWindowsAssertionUsesSameDedicatedThread(t *testing.T) {
	for _, test := range []struct {
		mode  Mode
		flags uint32
	}{
		{System, windowsESContinuous | windowsESSystemRequired},
		{Display, windowsESContinuous | windowsESSystemRequired | windowsESDisplayRequired},
	} {
		t.Run(string(test.mode), func(t *testing.T) {
			// Reserving the caller's thread also proves that the worker does
			// not install an assertion on a thread owned by its caller.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			callerThread := windows.GetCurrentThreadId()
			var states, threads []uint32
			assertion, err := acquireWindows(test.mode, func(flags uint32) error {
				states = append(states, flags)
				threads = append(threads, windows.GetCurrentThreadId())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := assertion.Close(); err != nil {
				t.Fatal(err)
			}
			if err := assertion.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if len(states) != 2 || states[0] != test.flags || states[1] != windowsESContinuous {
				t.Fatalf("unexpected execution-state transitions: %#v", states)
			}
			if threads[0] != threads[1] || threads[0] == callerThread {
				t.Fatalf("assertion threads %v, caller thread %d", threads, callerThread)
			}
		})
	}
}

func TestWindowsConcurrentCloseWaitsForRelease(t *testing.T) {
	releasing, allowRelease := make(chan struct{}), make(chan struct{})
	assertion, err := acquireWindows(System, func(flags uint32) error {
		if flags == windowsESContinuous {
			close(releasing)
			<-allowRelease
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var callers sync.WaitGroup
	results := make(chan error, 8)
	for range cap(results) {
		callers.Add(1)
		go func() {
			defer callers.Done()
			results <- assertion.Close()
		}()
	}
	<-releasing
	select {
	case err := <-results:
		close(allowRelease)
		callers.Wait()
		t.Fatalf("Close returned before the assertion was released: %v", err)
	default:
	}
	close(allowRelease)
	callers.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsAcquireFailureClearsExecutionState(t *testing.T) {
	failure := errors.New("injected acquisition failure")
	var states, threads []uint32
	assertion, err := acquireWindows(Display, func(flags uint32) error {
		states = append(states, flags)
		threads = append(threads, windows.GetCurrentThreadId())
		if flags != windowsESContinuous {
			return failure
		}
		return nil
	})
	if assertion != nil || !errors.Is(err, failure) {
		t.Fatalf("acquire = %v, %v; expected injected failure", assertion, err)
	}
	if len(states) != 2 || states[1] != windowsESContinuous || threads[0] != threads[1] {
		t.Fatalf("failed acquisition did not clear on the same thread: states=%v threads=%v", states, threads)
	}
}

func TestWindowsClearFailureIsReported(t *testing.T) {
	for _, acquisitionFails := range []bool{false, true} {
		name := "close"
		if acquisitionFails {
			name = "acquire"
		}
		t.Run(name, func(t *testing.T) {
			acquireFailure, clearFailure := errors.New("acquisition failure"), errors.New("clear failure")
			var calls int
			assertion, err := acquireWindows(System, func(flags uint32) error {
				calls++
				if flags == windowsESContinuous {
					return clearFailure
				}
				if acquisitionFails {
					return acquireFailure
				}
				return nil
			})
			if !acquisitionFails {
				if err != nil {
					t.Fatal(err)
				}
				err = assertion.Close()
				if repeated := assertion.Close(); !errors.Is(repeated, clearFailure) {
					t.Fatalf("second Close lost cleanup error: %v", repeated)
				}
			} else if assertion != nil || !errors.Is(err, acquireFailure) {
				t.Fatalf("expected acquisition failure, got %v, %v", assertion, err)
			}
			if !errors.Is(err, clearFailure) || calls != 2 {
				t.Fatalf("cleanup failure=%v calls=%d", err, calls)
			}
		})
	}
}
