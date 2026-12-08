//go:build windows

package luna

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"golang.org/x/sys/windows"
)

// The copied test executable behaves like Luna for lifecycle integration tests.
func init() {
	if os.Getenv("MCPC_WINDOWS_TEST_HELPER") != "1" || len(os.Args) < 2 {
		return
	}
	switch os.Args[1] {
	case "run":
		if len(os.Args) != 4 {
			os.Exit(2)
		}
		instance, err := acquireInstance(os.Args[3], "windows-test")
		if err != nil {
			os.Exit(3)
		}
		defer instance.Close()
		time.Sleep(time.Minute)
		os.Exit(0)
	case "tree":
		child := exec.Command(os.Args[0], "wait")
		if err := child.Start(); err != nil {
			os.Exit(4)
		}
		if err := os.WriteFile("child.pid", []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			os.Exit(5)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	case "wait":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

func windowsTestExecutable(t *testing.T) string {
	t.Helper()
	t.Setenv("MCPC_WINDOWS_TEST_HELPER", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "mcpc-luna-test.exe")
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWindowsStartStatusStop(t *testing.T) {
	executable := windowsTestExecutable(t)
	config := filepath.Join(t.TempDir(), "directory with spaces", "config.json")
	pid, err := Start(config, "windows-test", executable)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Stop(config) })
	status, err := Status(config, "other-version")
	if err != nil || !status.Running || status.PID != pid || status.Version != "windows-test" {
		t.Fatalf("status: %#v, %v", status, err)
	}
	if _, err := Start(config, "windows-test", executable); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("duplicate start: %v", err)
	}
	if err := Stop(filepath.Join(t.TempDir(), "other.json")); err != nil {
		t.Fatal(err)
	}
	if !processAlive(pid) {
		t.Fatal("stop for another configuration killed Luna")
	}
	if err := Stop(config); err != nil {
		t.Fatal(err)
	}
	status, err = Status(config, "windows-test")
	if err != nil || status.Running {
		t.Fatalf("stopped status: %#v, %v", status, err)
	}
}

func TestWindowsCommandIdentity(t *testing.T) {
	config := filepath.Join(t.TempDir(), "with spaces", "config.json")
	normalized, err := normalizeConfigPath(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--config", "-config"} {
		line := windows.ComposeCommandLine([]string{`C:\Program Files\MCPC\mcpc-luna.exe`, "run", flag, config})
		if !lunaCommandMatches(line, normalized, true) {
			t.Fatalf("did not match %q", line)
		}
		line = windows.ComposeCommandLine([]string{"mcpc-luna.exe", "run", flag + "=" + config})
		if !lunaCommandMatches(line, normalized, true) {
			t.Fatalf("did not match %q", line)
		}
	}
	for _, args := range [][]string{
		{"unrelated.exe", "run", "--config", config},
		{"mcpc-luna.exe", "stop", "--config", config},
		{"mcpc-luna.exe", "run", "--config", config + ".other"},
	} {
		if lunaCommandMatches(windows.ComposeCommandLine(args), normalized, true) {
			t.Fatalf("unexpected match: %v", args)
		}
	}
}

func TestWindowsRelativePaths(t *testing.T) {
	for _, path := range []string{`C:\outside`, `C:outside`, `\\server\share\outside`, `..\outside`, `/outside`, `\outside`, `NUL`} {
		if _, err := cleanRelative(path); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
	if path, err := cleanRelative("nested/file.txt"); err != nil || path != `nested\file.txt` {
		t.Fatalf("relative path: %q, %v", path, err)
	}
}

func TestWindowsCommandShellAndProcessTree(t *testing.T) {
	executable := windowsTestExecutable(t)
	root := t.TempDir()
	runtime := NewRuntime()
	defer runtime.Close()
	result, err := runtime.runCommand(context.Background(), root, protocol.RunCommandRequest{Command: `echo "hello world"`, Timeout: 5})
	if err != nil || result.ExitCode != 0 || result.Stdout != "\"hello world\"\r\n" {
		t.Fatalf("quoted shell command: %#v, %v", result, err)
	}
	process, err := runtime.startProcess("project", "mount", root, protocol.StartProcessRequest{Command: fmt.Sprintf(`"%s" tree`, executable)})
	if err != nil {
		t.Fatal(err)
	}
	var childPID int
	waitFor(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(filepath.Join(root, "child.pid"))
		if err != nil {
			return false
		}
		childPID, err = strconv.Atoi(string(data))
		return err == nil && processAlive(childPID)
	})
	if _, err := runtime.stopProcess("project", "mount", process.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return !processAlive(childPID) })
}

func TestWindowsTimeoutKillsDescendants(t *testing.T) {
	executable := windowsTestExecutable(t)
	root := t.TempDir()
	r := NewRuntime()
	defer r.Close()
	_, err := r.runCommand(context.Background(), root, protocol.RunCommandRequest{Command: fmt.Sprintf(`"%s" tree`, executable), Timeout: 2})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return !processAlive(pid) })
}

func TestWindowsCopyRejectsSamePathWithDifferentCase(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime()
	defer r.Close()
	if _, err := r.copyPath(t.Context(), root, protocol.MoveCopyRequest{Source: "source.txt", Target: "SOURCE.TXT"}); err == nil {
		t.Fatal("copy onto same Windows file was accepted")
	}
	data, err := os.ReadFile(filepath.Join(root, "source.txt"))
	if err != nil || string(data) != "keep me" {
		t.Fatalf("source was modified: %q, %v", data, err)
	}
}

func TestWindowsEnvironmentOverridesIgnoreCase(t *testing.T) {
	t.Setenv("Mcpc_Test_Value", "inherited")
	r := NewRuntime()
	defer r.Close()
	result, err := r.runCommand(context.Background(), t.TempDir(), protocol.RunCommandRequest{Command: "echo %MCPC_TEST_VALUE%", Env: map[string]string{"MCPC_TEST_VALUE": "override"}, Timeout: 5})
	if err != nil || result.Stdout != "override\r\n" {
		t.Fatalf("environment override: %#v, %v", result, err)
	}
	env := setEnv([]string{"port=old"}, "PORT", "new")
	if len(env) != 1 || env[0] != "PORT=new" {
		t.Fatalf("port override: %v", env)
	}
}
