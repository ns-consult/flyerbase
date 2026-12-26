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
	"slices"
	"strings"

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
	return exitCode("problems", problemsCmd(args, stdin, stdout, stderr), stderr, errHandInFailed, errNotLockable, errFixRefused)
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
