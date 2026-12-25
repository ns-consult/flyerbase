//go:build !unix || aix || solaris

package main

import "os/exec"

// Without sessions and process groups, a Ctrl-C reaches the agent, too, and what it
// started may outlive it.

func apart(*exec.Cmd) {}

func interrupt(*exec.Cmd) {}

func terminate(*exec.Cmd) {}

func killAll(cmd *exec.Cmd) { _ = cmd.Process.Kill() }

// lockFile can't tell here whether another program is at work.
func lockFile(string) (unlock func(), err error) { return func() {}, nil }
