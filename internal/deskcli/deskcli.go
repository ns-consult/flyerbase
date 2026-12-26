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
	if slices.ContainsFunc(noes, func(no error) bool { return errors.Is(err, no) }) {
		return 3
	}
	return 1
}
