//go:build darwin

package keepawake

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestDarwinCaffeinateAssertionsReleaseAndReap(t *testing.T) {
	for _, mode := range []Mode{System, Display} {
		t.Run(string(mode), func(t *testing.T) {
			closer, err := acquire(mode)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closer.Close() })
			assertion := closer.(*caffeinateAssertion)
			flags := "-i"
			if mode == Display {
				flags = "-di"
			}
			want := []string{"/usr/bin/caffeinate", flags, "-w", strconv.Itoa(os.Getpid())}
			if !reflect.DeepEqual(assertion.command.Args, want) {
				t.Fatalf("command args: %v; want %v", assertion.command.Args, want)
			}
			select {
			case <-assertion.Done():
				t.Fatal("assertion did not survive startup")
			default:
			}
			if err := assertion.Err(); err != nil {
				t.Fatalf("running helper error: %v", err)
			}
			// Concurrent cleanup paths must issue only one kill/wait and agree on
			// its result. Process.Signal then verifies Wait really reaped the child.
			var workers sync.WaitGroup
			for range 4 {
				workers.Go(func() {
					if err := closer.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			workers.Wait()
			if err := assertion.Err(); err != nil {
				t.Fatalf("intentional Close reported as failure: %v", err)
			}
			select {
			case <-assertion.done:
			default:
				t.Fatal("Close returned without reaping the helper")
			}
			if err := assertion.command.Process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
				t.Fatalf("helper is still live: %v", err)
			}
		})
	}
}

func TestDarwinCaffeinateFollowsParentLifetime(t *testing.T) {
	// A short-lived stand-in for Luna lets us verify -w behavior without killing
	// this test process. No machine-wide power setting is modified.
	parent := exec.Command("/bin/sleep", "30")
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	parentReaped := false
	t.Cleanup(func() {
		if !parentReaped {
			_ = parent.Process.Kill()
			_ = parent.Wait()
		}
	})
	command, err := caffeinateCommand(System, parent.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	assertion, err := startCaffeinate(command)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = assertion.Close() })
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = parent.Wait()
	parentReaped = true
	select {
	case <-assertion.done:
		if assertion.waitErr != nil {
			t.Fatalf("caffeinate failed after watched PID exited: %v", assertion.waitErr)
		}
		if err := assertion.Err(); err == nil {
			t.Fatal("monitor did not report unexpected helper exit")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caffeinate outlived its watched parent")
	}
}

func TestDarwinCaffeinateStartupFailure(t *testing.T) {
	// The process wrapper must preserve a useful failure diagnostic instead of
	// reporting a running assertion when the helper immediately exits.
	command := exec.Command("/bin/sh", "-c", "echo assertion-unavailable >&2; exit 12")
	assertion, err := startCaffeinate(command)
	if assertion != nil {
		_ = assertion.Close()
		t.Fatal("unexpected assertion after startup failure")
	}
	if err == nil || !strings.Contains(err.Error(), "assertion-unavailable") || !strings.Contains(err.Error(), "startup") {
		t.Fatalf("missing startup diagnostic: %v", err)
	}
	if command.ProcessState == nil {
		t.Fatal("failed helper was not reaped")
	}
}
