//go:build darwin || linux

package luna

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/LunaDeerTech/mcpc/internal/terra/assets"
)

func TestPanelInstallerRestoresFailedStartup(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, []byte("preserve me"), 0600); err != nil {
		t.Fatal(err)
	}
	id := "0f389ec0-f80b-4bf5-a500-0eb85bc9905a"
	lock := filepath.Join(dir, "install.lock")
	stage := filepath.Join(dir, ".mcpc-update-"+id)
	for _, d := range []string{lock, stage} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(lock, "owner"), id, 0600)
	old := "#!/bin/sh\ncase \"$1\" in\n status) echo '{\"running\":true,\"pid\":999999,\"version\":\"1.0.0\"}';;\n start|stop) echo \"old $1\" >> \"$TEST_EVENTS\";; esac\n"
	broken := "#!/bin/sh\necho \"new $1\" >> \"$TEST_EVENTS\"\nexit 1\n"
	binary := filepath.Join(dir, "mcpc-luna")
	script := filepath.Join(stage, "install.sh")
	write(binary, old, 0700)
	write(filepath.Join(stage, "mcpc-luna"), broken, 0700)
	write(script, assets.UnixInstaller, 0600)
	events := filepath.Join(dir, "events")
	cmd := exec.Command("/bin/sh", script, "--apply-staged-update", binary, config, id, "1.1.0", "background", "999999")
	cmd.Env = append(os.Environ(), "TEST_EVENTS="+events)
	if err := cmd.Run(); err == nil {
		t.Fatal("unexpected success for unstartable replacement")
	}
	got, err := os.ReadFile(binary)
	if err != nil || string(got) != old {
		t.Fatal("old executable not restored", err)
	}
	calls, _ := os.ReadFile(events)
	if string(calls) != "old stop\nnew start\nold stop\nold start\n" {
		t.Fatalf("lifecycle %q", calls)
	}
	if r := readLunaUpdateFailure(config); r == nil || r.ID != id || !strings.Contains(r.Message, "restored") {
		t.Fatalf("receipt: %#v", r)
	}
	for _, cleared := range []string{stage, lock} {
		if _, err := os.Stat(cleared); !os.IsNotExist(err) {
			t.Fatalf("%s not released: %v", cleared, err)
		}
	}
	got, _ = os.ReadFile(config)
	if string(got) != "preserve me" {
		t.Fatal("edited device config")
	}
}

func TestPanelInstallerRejectsUnownedStage(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "install.sh")
	if err := os.WriteFile(script, []byte(assets.UnixInstaller), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", script, "--apply-staged-update", filepath.Join(dir, "mcpc-luna"), filepath.Join(dir, "config.json"), "a", "1.0", "background", "123")
	if err := cmd.Run(); err == nil {
		t.Fatal("accepted unowned stage")
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatal("unowned directory modified", err)
	}
}

func TestLunaPanelSupervisorIdentity(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "custom config.json")
	ctl, mode, response := "systemctl", "systemd", strconv.Itoa(os.Getpid())
	if runtime.GOOS == "darwin" {
		ctl, mode, response = "launchctl", "launchd", "pid = "+response
	}
	for _, name := range []string{ctl, "systemd-run"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nprintf '%s\\n' \"$TEST_CONTROLLER_PID\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("TEST_CONTROLLER_PID", "different service")
	t.Setenv("MCPC_LUNA_BACKGROUND_CONFIG", "")
	if _, err := lunaInstallerMode(context.Background(), config); err == nil {
		t.Fatal("foreground instance incorrectly eligible")
	}
	t.Setenv("MCPC_LUNA_BACKGROUND_CONFIG", config)
	if got, err := lunaInstallerMode(context.Background(), config); err != nil || got != "background" {
		t.Fatalf("installed background: got %q, %v", got, err)
	}
	t.Setenv("MCPC_LUNA_BACKGROUND_CONFIG", "")
	t.Setenv("TEST_CONTROLLER_PID", response)
	if got, err := lunaInstallerMode(context.Background(), config); err != nil || got != mode {
		t.Fatalf("native service: got %q, %v", got, err)
	}
}
