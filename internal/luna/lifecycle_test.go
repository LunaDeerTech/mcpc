package luna

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestInstanceLockIsExclusiveAndReleased(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "nested", "config.json")
	first, err := acquireInstance(configPath, "test-1")
	if err != nil {
		t.Fatal(err)
	}
	status, err := os.Stat(first.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && status.Mode().Perm() != 0o600 {
		t.Fatalf("state file permissions: %o", status.Mode().Perm())
	}
	running, err := Status(configPath, "test-1")
	if err != nil {
		t.Fatal(err)
	}
	if !running.Running || running.PID != os.Getpid() || running.Version != "test-1" {
		t.Fatalf("active instance status mismatch: %#v", running)
	}

	if _, err := acquireInstance(configPath, "test-2"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second instance should be rejected, got %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file should be removed on close, got %v", err)
	}

	second, err := acquireInstance(configPath, "test-3")
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLifecyclePathsNormalizeSymlinkedConfig(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real", "config.json")
	if err := os.MkdirAll(filepath.Dir(realPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(realPath, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	realNormalized, realLock, realState, err := lifecyclePaths(realPath)
	if err != nil {
		t.Fatal(err)
	}
	linkNormalized, linkLock, linkState, err := lifecyclePaths(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if realNormalized != linkNormalized || realLock != linkLock || realState != linkState {
		t.Fatalf("symlinked config paths diverged: real=%q/%q/%q link=%q/%q/%q", realNormalized, realLock, realState, linkNormalized, linkLock, linkState)
	}
}

func TestLegacyProcessIsReportedAndStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture")
	}
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	legacy := filepath.Join(dir, "mcpc-luna-legacy")
	if err := os.WriteFile(legacy, []byte("#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile :; do sleep 0.1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	process := exec.Command(legacy, "run", "--config", config)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	}()
	waitFor(t, 2*time.Second, func() bool {
		status, err := Status(config, "test")
		return err == nil && status.Running && status.PID == process.Process.Pid
	})
	if err := Stop(config); err != nil {
		t.Fatal(err)
	}
	_ = process.Wait()
	status, err := Status(config, "test")
	if err != nil {
		t.Fatal(err)
	}
	if status.Running {
		t.Fatalf("legacy process still reported as running: %#v", status)
	}
}

func TestStopLeavesDifferentConfigurationRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture")
	}
	dir := t.TempDir()
	configA := filepath.Join(dir, "a.json")
	configB := filepath.Join(dir, "b.json")
	legacy := filepath.Join(dir, "mcpc-luna-legacy")
	if err := os.WriteFile(legacy, []byte("#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile :; do sleep 0.1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	process := exec.Command(legacy, "run", "--config", configB)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	}()
	if err := Stop(configA); err != nil {
		t.Fatal(err)
	}
	if !processAlive(process.Process.Pid) {
		t.Fatal("stop for another configuration terminated the legacy process")
	}
	if err := process.Process.Signal(os.Kill); err != nil {
		t.Fatal(err)
	}
	_ = process.Wait()
}

func TestStaleStateDoesNotBlockNewInstance(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.json")
	_, _, statePath, err := lifecyclePaths(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeInstanceState(statePath, InstanceState{PID: 999999, Version: "old", ConfigPath: config}); err != nil {
		t.Fatal(err)
	}
	status, err := Status(config, "new")
	if err != nil {
		t.Fatal(err)
	}
	if status.Running {
		t.Fatal("stale state was reported as running")
	}
	instance, err := acquireInstance(config, "new")
	if err != nil {
		t.Fatalf("stale state prevented startup: %v", err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStatusKeepsStateForLiveUnconfirmedPID(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("process identity inspection is Unix-specific")
	}
	config := filepath.Join(t.TempDir(), "config.json")
	process := exec.Command("sleep", "30")
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	waitFor(t, 2*time.Second, func() bool { return processAlive(process.Process.Pid) })
	normalized, _, statePath, err := lifecyclePaths(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeInstanceState(statePath, InstanceState{PID: process.Process.Pid, Version: "old", ConfigPath: normalized, KeepAwake: &protocol.KeepAwakeStatus{Mode: "display", Active: true, Supported: true}}); err != nil {
		t.Fatal(err)
	}
	status, err := Status(config, "new")
	if err != nil {
		t.Fatal(err)
	}
	if status.Running {
		t.Fatalf("unconfirmed process should not be reported as Luna: %#v", status)
	}
	if status.KeepAwake == nil || status.KeepAwake.Active || status.KeepAwake.Reason == "" {
		t.Fatalf("unconfirmed process should not claim an active power assertion: %#v", status.KeepAwake)
	}
	if status.Version != "old" {
		t.Fatalf("live state version was discarded: %#v", status)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file should be retained while PID is alive: %v", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition did not become true before timeout")
}
