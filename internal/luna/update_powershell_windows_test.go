//go:build windows

package luna

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"golang.org/x/sys/windows"
)

// Start the real Windows PowerShell 5.1 host from a detached copy of the test
// process, just as the scheduled watchdog starts Luna without an attached console.
func TestWindowsPowerShellPanelHandoff(t *testing.T) {
	const childDir = "MCPC_TEST_WINDOWS_POWERSHELL_HANDOFF_DIR"
	const id = "ed1ff238-c7df-4173-9402-f27e0f41de26"
	if os.Getenv(childDir) == "" {
		root := filepath.Join(t.TempDir(), "panel handoff with spaces")
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, exe, "-test.run=^TestWindowsPowerShellPanelHandoff$", "-test.v")
		child.Env = append(os.Environ(), childDir+"="+root)
		child.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
		if data, err := child.CombinedOutput(); err != nil {
			t.Fatalf("detached Luna launch context: %v, %s", err, data)
		}
		return
	}
	dir := os.Getenv(childDir)
	stage := filepath.Join(dir, ".mcpc-update-"+id)
	lock := filepath.Join(dir, "install.lock")
	for _, path := range []string{stage, lock} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(dir, "config.json")
	binary := filepath.Join(dir, "mcpc-luna.exe")
	script := filepath.Join(stage, "install.ps1")
	// A controlled nonzero exit proves the Go parent received a real PowerShell
	// exit status; it also ensures the process has exited before cleaning the fixture.
	const body = `param($Config, $InstallDir, $PanelUpdate, $PanelVersion, $PanelPID)
[IO.File]::WriteAllText("$Config.started", "$PanelPID|$PanelUpdate|$PanelVersion")
[Console]::Out.WriteLine('native PowerShell stdout')
[Console]::Error.WriteLine('native PowerShell stderr')
exit 37
`
	for path, content := range map[string]string{
		config: `{"luna_id":"fixture","terra_url":"http://127.0.0.1","private_key":"test"}`,
		binary: "installed identity", filepath.Join(stage, "mcpc-luna.exe"): "candidate", script: body, filepath.Join(lock, "owner"): id,
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := protocol.LunaUpdateRequest{ID: id, Version: "0.90.2"}
	if err := startLunaInstaller(t.Context(), script, binary, config, "background", req); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(20 * time.Second)
	for {
		_, err := os.Stat(lock)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(until) {
			t.Fatal("PowerShell did not return and release the update lock")
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, err := os.ReadFile(config + ".started")
	if err != nil || string(data) != strconv.Itoa(os.Getpid())+"|"+id+"|"+req.Version {
		t.Fatalf("staged script arguments: %q %v", data, err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "luna-update.log"))
	if err != nil || !strings.Contains(string(data), "native PowerShell stdout") || !strings.Contains(string(data), "native PowerShell stderr") {
		t.Fatalf("PowerShell redirected log: %q %v", data, err)
	}
	report := readLunaUpdateFailure(config)
	if report == nil || report.ID != id || !strings.Contains(report.Message, "code 37") {
		t.Fatalf("PowerShell exit receipt: %+v", report)
	}
}
