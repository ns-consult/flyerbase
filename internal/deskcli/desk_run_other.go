//go:build !unix || aix || solaris

package deskcli

import (
	"context"
	"io"
	"os"
	"os/exec"
	"time"
)

// Without sessions and process groups, a Ctrl-C reaches the agent, too, and what it
// started may outlive it.

func apart(*exec.Cmd) {}

func interrupt(*os.Process) {}

func terminate(*os.Process) {}

func killAll(p *os.Process) { _ = p.Kill() }

const noWait = 0

const signalsOthers = false

func interruptOther(int) error { return nil }

func isThere(int) bool { return false }

// lockFile can't tell here whether another program is at work.
func lockFile(string) (*os.File, error) { return nil, nil }

// guards starts none, since nothing here ends an agent with all that it started.
func (r *runner) guards() error { return nil }

func stopsOrphan(io.Reader, func(context.Context, time.Duration) error) error { return nil }
