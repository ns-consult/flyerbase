//go:build unix

package problems

import (
	"os/exec"
	"syscall"
)

// inGroup starts the command in its own process group, so that a timeout
// stops the test binaries go test started as well as go test itself.
func inGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// killGroup stops anything the command left running in its group, such as
// a process a test started and didn't wait for.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
