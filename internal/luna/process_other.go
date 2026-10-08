//go:build !darwin && !linux && !windows

package luna

import (
	"context"
	"os"
	"os/exec"
)

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "sh"
	}
	return exec.CommandContext(ctx, shell, "-lc", command)
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func startShellCommand(cmd *exec.Cmd) (func(), error) {
	return func() {}, cmd.Start()
}
