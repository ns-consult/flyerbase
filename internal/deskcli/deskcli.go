// Package deskcli has the two commands for shared problems (docs/problems.md): flyerbase
// desk works on them, and flyerbase problems checks what they consist of. They are a
// package of their own so that a change to any other command isn't held up by their tests,
// which take minutes in a check.
package deskcli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/version"
)

// Desk is flyerbase desk. It says on stderr what went wrong, and returns what to exit with:
// 3 if the desk refused or nobody has answered a question yet, and 1 for any other error.
func Desk(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return exitCode("desk", newDeskCLI(stdin, stdout, stderr).run(args), stderr, errDeskRefused, errNoAnswer)
}

// Problems is flyerbase problems. It says on stderr what went wrong, and returns what to exit
// with: 3 if a hand-in or a spec didn't pass, and 1 for any other error.
func Problems(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return problemsCode(problemsCmd(args, stdin, stdout, stderr), stderr, net.Listen)
}

// problemsCode is exitCode for flyerbase problems. Where something didn't pass, it says too
// what else may keep a test from passing here.
func problemsCode(err error, stderr io.Writer, listen listener) int {
	code := exitCode("problems", err, stderr, errHandInFailed, errNotLockable, errFixRefused)
	if code == 3 {
		if err := reachesItself(listen); err != nil {
			_, _ = fmt.Fprintf(stderr, noLoopback, err)
		}
	}
	return code
}

// noLoopback is for whoever runs a check where no program can connect to another one beside
// it, as in the sandboxes in which some agents run their commands.
const noLoopback = `Nothing here can connect to 127.0.0.1 (%v). A test that starts a server of
its own fails here for that alone, whatever the change is. The desk's checker lets it connect.
`

// listener is net.Listen.
type listener func(network, address string) (net.Listener, error)

// reachesItself returns what keeps a program from connecting to another one on this machine.
func reachesItself(listen listener) error {
	l, err := listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	c, err := net.DialTimeout("tcp", l.Addr().String(), 5*time.Second)
	if err != nil {
		return err
	}
	return c.Close()
}

// exitCode says what went wrong with a command, and what to exit with then: 3 for the
// answers that are a no, which a script can tell from any other error.
func exitCode(command string, err error, stderr io.Writer, noes ...error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) { // which was asked for, and is there
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "flyerbase %s: %v\n", command, err)
	if notKnown(err) {
		_, _ = fmt.Fprintf(stderr, "If that isn't a mistake, this flyerbase (%s) is too old to know it. Get the newest one: %s\n", version.String(), install)
	}
	if slices.ContainsFunc(noes, func(no error) bool { return errors.Is(err, no) }) {
		return 3
	}
	return 1
}

// install gets the newest flyerbase.
const install = "go install github.com/ns-consult/flyerbase/cmd/flyerbase@latest"

// notKnown says whether something went wrong since this program doesn't know a field of a
// file, what runs a task's tests, a command or a flag. A machine can be at work for weeks with
// the program that it began with, while the problem's files and what the desk says go on, and
// an agent there would look for the mistake in the file. The desk is newer than most programs
// that ask it: what that doesn't know is a mistake.
func notKnown(err error) bool {
	said := err.Error()
	return !errors.Is(err, errDeskRefused) &&
		(strings.Contains(said, "json: unknown field ") || strings.HasSuffix(said, ": only go is supported") ||
			strings.HasPrefix(said, "unknown command ") || strings.HasPrefix(said, "flag provided but not defined: "))
}
