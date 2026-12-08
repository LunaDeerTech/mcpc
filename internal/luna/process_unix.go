//go:build darwin || linux

package luna

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

func commandShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	return shell
}

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	shell := commandShell()
	cmd := exec.CommandContext(ctx, shell, "-lc", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func startShellCommand(cmd *exec.Cmd) (func(), error) {
	return func() {}, cmd.Start()
}
