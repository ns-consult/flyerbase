//go:build unix && !aix && !solaris

package deskcli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// apart starts an agent in a session of its own. So a Ctrl-C in the terminal goes to this
// command and not to the agent too, nothing that the agent runs waits for a password
// there, and what it runs can be ended with it. That holds for what stays in this session:
// Claude Code gives each command one of its own, and ends them when it ends.
func apart(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// interrupt asks an agent to end what it is doing, as a Ctrl-C would.
func interrupt(p *os.Process) { _ = syscall.Kill(p.Pid, syscall.SIGINT) }

// terminate asks an agent, and all that it started, to end.
func terminate(p *os.Process) { _ = syscall.Kill(-p.Pid, syscall.SIGTERM) }

// killAll ends an agent and all that it started.
func killAll(p *os.Process) { _ = syscall.Kill(-p.Pid, syscall.SIGKILL) }

// noWait has a file opened at once also if that is a pipe that nobody writes to.
const noWait = syscall.O_NONBLOCK

// signalsOthers is whether a command can reach a run that somebody else started.
const signalsOthers = true

// interruptOther asks a run to stop, as a Ctrl-C where it runs would.
func interruptOther(pid int) error { return syscall.Kill(pid, syscall.SIGINT) }

// isThere is whether there is a process of this id.
func isThere(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// lockFile holds a file for this program until that is closed or the program ends, and
// for the programs that it gives the file to. It returns errTaken if another one holds it.
func lockFile(path string) (*os.File, error) {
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
	return f, nil
}

// guards starts the guard. It holds this run's locks as long as it lives, so that no other
// run begins here before the agent of this one is gone.
func (r *runner) guards() error {
	cmd := exec.Command(r.self, "desk", guardCommand) //nolint:gosec // this very program
	apart(cmd)
	cmd.ExtraFiles = r.locks
	to, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r.guard = guard{cmd: cmd, to: to}
	return nil
}

// stopsOrphan is what the guard does. in names the agent at work by its process id, one
// line for each and 0 for none, and ends with the run. If there is an agent then, nobody
// else can stop it any more, so this does, just as the run would have.
func stopsOrphan(in io.Reader, sleep func(context.Context, time.Duration) error) error {
	agent := 0
	for s := bufio.NewScanner(in); s.Scan(); {
		id, err := strconv.Atoi(s.Text())
		if err != nil {
			return err
		}
		agent = id
	}
	if agent <= 1 { // the next ones are no agent's, and stand for all processes there are
		return nil
	}
	p, err := os.FindProcess(agent)
	if err != nil {
		return err
	}
	a := &started{cmd: &exec.Cmd{Process: p}, ended: make(chan struct{})}
	go func() {
		// An agent that has ended still counts as there until somebody takes note of that,
		// and in some containers nobody does.
		for since := time.Now(); syscall.Kill(agent, 0) == nil && time.Since(since) < 4*stopWait; {
			time.Sleep(stopWait / 100)
		}
		close(a.ended)
	}()
	a.stop(sleep)
	killAll(p) // whatever it left running
	return nil
}
