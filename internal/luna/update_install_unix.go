//go:build darwin || linux

package luna

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func lunaInstallerMode(ctx context.Context, config string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	mode := "background"
	pid := strconv.Itoa(os.Getpid())
	uid := strconv.Itoa(os.Getuid())
	if runtime.GOOS == "linux" {
		out, _ := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property=MainPID", "--value", "mcpc-luna.service").Output()
		if strings.TrimSpace(string(out)) == pid {
			mode = "systemd"
		} else if cgroup, _ := os.ReadFile("/proc/self/cgroup"); strings.Contains(string(cgroup), "/mcpc-luna.service") {
			return "", fmt.Errorf("cannot confirm the systemd user service identity; use the manual update command")
		}
	} else {
		out, _ := exec.CommandContext(ctx, "launchctl", "print", "gui/"+uid+"/com.lunadeertech.mcpc-luna").Output()
		for _, line := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(line) == "pid = "+pid {
				mode = "launchd"
				break
			}
		}
	}
	if mode == "background" && os.Getenv("MCPC_LUNA_BACKGROUND_CONFIG") != config {
		return "", fmt.Errorf("panel update requires the installed Luna service or managed background process; use the manual update command for foreground or custom services")
	}
	if mode == "systemd" {
		if _, err := exec.LookPath("systemd-run"); err != nil {
			return "", fmt.Errorf("systemd-run is required for panel updates")
		}
	}
	return mode, nil
}

func startLunaInstaller(ctx context.Context, script, binary, config, mode string, req protocol.LunaUpdateRequest) error {
	pid := strconv.Itoa(os.Getpid())
	args := []string{script, "--apply-staged-update", binary, config, req.ID, req.Version, mode, pid}
	logPath := filepath.Join(filepath.Dir(config), "luna-update.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	switch mode {
	case "systemd":
		// A service stop kills its entire cgroup. Start a separate transient
		// user unit before the installer stops mcpc-luna.service.
		cmd := exec.CommandContext(ctx, "systemd-run", append([]string{"--user", "--collect", "--quiet", "--unit=mcpc-update-" + req.ID, "--", "/bin/sh"}, args...)...)
		cmd.Stdout, cmd.Stderr = f, f
		return cmd.Run()
	case "launchd":
		cmd := exec.CommandContext(ctx, "launchctl", append([]string{"submit", "-l", "tech.lunadeer.mcpc.update." + req.ID, "--", "/bin/sh"}, args...)...)
		cmd.Stdout, cmd.Stderr = f, f
		return cmd.Run()
	default:
		cmd := exec.Command("/bin/sh", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Stdout, cmd.Stderr = f, f
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
}
