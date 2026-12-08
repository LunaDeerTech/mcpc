//go:build windows

package luna

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Use the real Windows kernel with a query-only handle. The same access
// denied error is actionable for a live process and harmless after exit.
func TestWindowsTerminationDistinguishesLiveAndExited(t *testing.T) {
	cmd := exec.Command(windowsTestExecutable(t), "wait")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := terminateWindowsProcess(h); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("terminate live child without termination rights: %v", err)
	}
	if exited, err := waitWindowsProcess(h, 0); err != nil || exited {
		t.Fatalf("query-only stop terminated child: %t %v", exited, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := terminateWindowsProcess(h); err != nil {
		t.Fatalf("already exited child: %v", err)
	}
}

// An old or inaccessible state must not leave an installed watchdog paused
// after a failed stop. An operator's pre-existing pause belongs to them.
func TestWindowsStopUnconfirmedLockPreservesWatch(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.json")
	owner, err := acquireInstance(config, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := os.Remove(owner.statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config+".watch.ps1", nil, 0600); err != nil {
		t.Fatal(err)
	}
	marker := config + ".watch-paused"
	if err := Stop(config); !errors.Is(err, errLockBusy) {
		t.Fatalf("unconfirmed owner: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed stop left a pause: %v", err)
	}
	if err := os.WriteFile(marker, []byte("operator"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Stop(config); !errors.Is(err, errLockBusy) {
		t.Fatalf("paused unconfirmed owner: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "operator" {
		t.Fatalf("existing pause changed: %q %v", data, err)
	}
}

func TestWindowsExpectedPIDAndLegacyProcess(t *testing.T) {
	exe := windowsTestExecutable(t)
	config := filepath.Join(t.TempDir(), "config.json")
	other := filepath.Join(t.TempDir(), "config.json")
	cmd := exec.Command(exe, "run", "--config", config)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	waitFor(t, 5*time.Second, func() bool {
		state, err := readInstanceState(config + ".state.json")
		return err == nil && state.PID == cmd.Process.Pid
	})
	if err := os.WriteFile(config+".watch.ps1", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := StopPID(config, os.Getpid()); err == nil {
		t.Fatal("unexpected PID accepted")
	}
	if _, err := os.Stat(config + ".watch-paused"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected PID paused watchdog: %v", err)
	}
	if err := writeInstanceState(other+".state.json", InstanceState{PID: cmd.Process.Pid, ConfigPath: config}); err != nil {
		t.Fatal(err)
	}
	normalized, err := normalizeConfigPath(other)
	if err != nil {
		t.Fatal(err)
	}
	if status, err := Status(other, ""); err != nil || status.Running || status.ConfigPath != normalized {
		t.Fatalf("trusted stale state: %#v %v", status, err)
	}
	if err := Stop(other); err != nil {
		t.Fatal(err)
	}
	if !processAlive(cmd.Process.Pid) {
		t.Fatal("stale state terminated another configuration")
	}
	if err := os.Remove(config + ".state.json"); err != nil {
		t.Fatal(err)
	}
	if err := StopPID(config, cmd.Process.Pid); err != nil {
		t.Fatalf("stop legacy without state: %v", err)
	}
	if processAlive(cmd.Process.Pid) {
		t.Fatal("legacy process still running")
	}
}

func TestWindowsAmbiguousConfigDoesNotIdentifyInstance(t *testing.T) {
	config, err := normalizeConfigPath("relative.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"mcpc-luna.exe", "run", "--config="},
		{"mcpc-luna.exe", "run", "--config", config, "--config="},
		{"mcpc-luna.exe", "run", "--config", config, "-config", config + ".other"},
	} {
		line := windows.ComposeCommandLine(args)
		if lunaCommandMatches(line, config, true) || lunaCommandMatches(line, config, false) {
			t.Fatalf("ambiguous configuration accepted: %v", args)
		}
	}
}

func TestWindowsRelativeForegroundConfigStatusOnly(t *testing.T) {
	exe := windowsTestExecutable(t)
	dir := t.TempDir()
	t.Chdir(dir)
	config := filepath.Join(dir, "relative.json")
	cmd := exec.Command(exe, "run", "--config", "relative.json")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	waitFor(t, 5*time.Second, func() bool {
		state, err := readInstanceState(config + ".state.json")
		return err == nil && state.PID == cmd.Process.Pid
	})
	status, err := Status(config, "")
	if err != nil || !status.Running || status.PID != cmd.Process.Pid {
		t.Fatalf("relative foreground config was not reported: %#v %v", status, err)
	}
	if err := StopPID(config, cmd.Process.Pid); err == nil || !processAlive(cmd.Process.Pid) {
		t.Fatalf("relative argument allowed termination: %v", err)
	}
}
