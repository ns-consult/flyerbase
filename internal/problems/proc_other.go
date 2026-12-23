//go:build !unix

package problems

import "os/exec"

// inGroup does nothing here: without process groups a timeout stops go
// test, and the test binaries it started may outlive it.
func inGroup(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}
