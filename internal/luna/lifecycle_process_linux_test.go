//go:build linux

package luna

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLinuxStatusWithoutProcpsPreservesArgumentBoundaries(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "player one.json")
	launcher := filepath.Join(dir, "mcpc-luna")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nwhile :; do /bin/sleep 0.1; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cmd := exec.Command(launcher, "run", "--config", config)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	status, err := Status(config, "test")
	if err != nil || !status.Running || status.PID != cmd.Process.Pid {
		t.Fatalf("status without ps = %+v, %v", status, err)
	}
	if processMatches(cmd.Process.Pid, filepath.Join(dir, "player")) {
		t.Fatal("a prefix of a config argument matched a different device")
	}
}
