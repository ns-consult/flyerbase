//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// shell is a command that can be ended with all that it starts.
func shell(command string) *exec.Cmd {
	cmd := exec.Command("/bin/sh", "-c", command) //nolint:gosec // the developer's own command
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func askToEnd(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }

func end(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
