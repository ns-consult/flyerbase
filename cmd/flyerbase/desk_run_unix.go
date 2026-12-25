//go:build unix && !aix && !solaris

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// apart starts an agent in a session of its own. So a Ctrl-C in the terminal goes to this
// command and not to the agent too, nothing that the agent runs waits for a password
// there, and what it runs can be ended with it. That holds for what stays in this session:
// Claude Code gives each command one of its own, and ends them when it ends.
func apart(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// interrupt asks an agent to end what it is doing, as a Ctrl-C would.
func interrupt(cmd *exec.Cmd) { _ = syscall.Kill(cmd.Process.Pid, syscall.SIGINT) }

// terminate asks an agent, and all that it started, to end.
func terminate(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }

// killAll ends an agent and all that it started.
func killAll(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }

// lockFile holds a file for this program until unlock is called or the program ends. It
// returns errTaken if another program holds it.
func lockFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errTaken
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
