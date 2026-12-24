//go:build !unix

package weakspots

import "os/exec"

// inGroup does nothing here: without process groups, what a test started may
// outlive it.
func inGroup(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}
