//go:build windows

package luna

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"golang.org/x/sys/windows"
)

func windowsPowerShellPath() string {
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
}

func lunaInstallerMode(ctx context.Context, config string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !strings.EqualFold(os.Getenv("MCPC_LUNA_BACKGROUND_CONFIG"), config) {
		return "", errors.New("panel update requires the installed Luna background process; use the manual update command for foreground or custom services")
	}
	if _, err := os.Stat(windowsPowerShellPath()); err != nil {
		return "", errors.New("Windows PowerShell is required for panel updates")
	}
	return "background", nil
}

func startLunaInstaller(ctx context.Context, script, binary, config, mode string, req protocol.LunaUpdateRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ps := windowsPowerShellPath()
	cmd := exec.Command(ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script, "-Config", config, "-InstallDir", filepath.Dir(binary), "-PanelUpdate", req.ID, "-PanelVersion", req.Version, "-PanelPID", strconv.Itoa(os.Getpid()))
	// Windows PowerShell is a console-subsystem executable. Start it with
	// CREATE_NO_WINDOW and ordinary redirected handles, including os/exec's
	// NUL stdin. Do not inherit the scheduled task's console or working directory.
	// On Windows, the current directory cannot be removed while a process is
	// using it. Use the installation root so PowerShell can remove its stage.
	cmd.Dir = filepath.Dir(binary)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(config), "luna-update.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	installed, err := windowsFileIdentity(binary)
	if err != nil {
		return err
	}
	original, err := Load(config, req.Version)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "Starting Windows PowerShell for Luna update %s.\r\n", req.ID); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	log.Printf("started Windows PowerShell installer PID %d for Luna update %s", cmd.Process.Pid, req.ID)
	go func() {
		if err := cmd.Wait(); err != nil && cmd.ProcessState != nil {
			if err := failedWindowsHandoff(binary, config, req, installed, original.Config, cmd.ProcessState.ExitCode()); err != nil {
				log.Printf("could not finalize failed Luna installer %s: %v", req.ID, err)
			}
		}
	}()
	return nil
}

// Stat an open handle so that the Windows file ID is captured now. A path-only
// Stat can defer that lookup until after the installer has swapped the binary.
func windowsFileIdentity(path string) (os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// After replacement the old Luna is gone and cannot reach this handler. If
// PowerShell exited earlier (e.g. script parsing), its own catch/finally may
// never have run. A newer installer always has a different lock owner.
func failedWindowsHandoff(binary, config string, req protocol.LunaUpdateRequest, installed os.FileInfo, original Config, exitCode int) error {
	lock := filepath.Join(filepath.Dir(config), "install.lock")
	owner := filepath.Join(lock, "owner")
	data, err := os.ReadFile(owner)
	if err != nil || string(data) != req.ID {
		return nil
	}
	receipt := readLunaUpdateFailure(config)
	if receipt == nil || receipt.ID != req.ID {
		message := fmt.Sprintf("%s\nPowerShell installer exited with code %d while the original Luna was still running. See luna-update.log.", req.ID, exitCode)
		if err := writeConfigData(config+".update-failure", []byte(message)); err != nil {
			return err
		}
	}
	current, err := windowsFileIdentity(binary)
	if err != nil || !os.SameFile(installed, current) || current.Size() != installed.Size() || !current.ModTime().Equal(installed.ModTime()) {
		return nil
	}
	device, err := Load(config, req.Version)
	if err != nil || original.LunaID != device.Config.LunaID || original.PrivateKey != device.Config.PrivateKey || original.TerraURL != device.Config.TerraURL {
		return nil
	}
	stage := filepath.Join(filepath.Dir(binary), ".mcpc-update-"+req.ID)
	if dir, err := os.Lstat(stage); err != nil || !dir.IsDir() || dir.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	// Only an untouched pre-replacement stage and lock can be discarded.
	// Any other entry, including previous.exe or start-ready, is recovery data.
	staged, err := os.ReadDir(stage)
	if err != nil || len(staged) != 2 {
		return nil
	}
	for _, entry := range staged {
		if !entry.Type().IsRegular() || (entry.Name() != "install.ps1" && entry.Name() != "mcpc-luna.exe") {
			return nil
		}
	}
	locked, err := os.ReadDir(lock)
	if err != nil || len(locked) != 1 || locked[0].Name() != "owner" || !locked[0].Type().IsRegular() {
		return nil
	}
	for _, entry := range staged {
		if err := os.Remove(filepath.Join(stage, entry.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(stage); err != nil {
		return err
	}
	if err := os.Remove(owner); err != nil {
		return err
	}
	return os.Remove(lock)
}
