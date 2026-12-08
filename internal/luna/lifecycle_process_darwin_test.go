//go:build darwin

package luna

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestDarwinProcessArgsStopsAtArgc(t *testing.T) {
	data := binary.NativeEndian.AppendUint32(nil, 4)
	data = append(data, "/some/bin/mcpc-luna\x00\x00\x00mcpc-luna\x00run\x00\x00path with spaces\x00SECRET=example\x00"...)
	if got := darwinProcessArgs(data); !slices.Equal(got, []string{"mcpc-luna", "run", "", "path with spaces"}) {
		t.Fatalf("unexpected process arguments %q", got)
	}
	if got := darwinProcessArgs(data[:30]); got != nil {
		t.Fatal("truncated arguments accepted")
	}
}

func TestDarwinStatusMatchesSymlinkWithSpaces(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(alias, "player one.json")
	if err := os.WriteFile(config, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(dir, "mcpc-luna-legacy")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nwhile :; do /bin/sleep 0.1; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	proc := exec.Command(launcher, "run", "--config", config)
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Process.Kill(); _ = proc.Wait() }()
	status, err := Status(filepath.Join(dir, "player one.json"), "test")
	if err != nil || !status.Running || status.PID != proc.Process.Pid {
		t.Fatalf("status for alias with spaces = %+v %v", status, err)
	}
	wrong, err := normalizeConfigPath(filepath.Join(dir, "player"))
	if err != nil {
		t.Fatal(err)
	}
	if processMatches(proc.Process.Pid, wrong) {
		t.Fatal("matched a prefix of the real config argument")
	}
}
