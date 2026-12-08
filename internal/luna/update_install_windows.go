//go:build windows

package luna

import (
	"context"
	"errors"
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
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(config), "luna-update.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
