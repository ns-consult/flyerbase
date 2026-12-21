package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/ns-consult/flyerbase/docs/schemas"
)

const schemaUsage = `usage: flyerbase schema diff [flags] <old-dir> <new-dir>

Compares two event schema directories laid out like docs/schemas (the base
branch's and this change's). Inside v1 a schema may only gain optional
properties and change its documentation; anything else is breaking.
With -old-goldens and -new-goldens it also replays the base's golden events:
each must still exist unchanged and validate against the new schemas.
Exits 1 on a breaking change or a failed golden.

Flags: -old-goldens DIR -new-goldens DIR`

var errBreaking = errors.New("breaking schema changes")

func schemaCmd(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "diff" {
		fmt.Fprintln(os.Stderr, schemaUsage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("schema diff", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, schemaUsage) }
	oldGoldens := fs.String("old-goldens", "", "golden events of the base")
	newGoldens := fs.String("new-goldens", "", "golden events of this change")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return errors.New("want <old-dir> <new-dir>")
	}
	if (*oldGoldens == "") != (*newGoldens == "") {
		return errors.New("-old-goldens and -new-goldens go together")
	}
	oldFS, newFS := os.DirFS(fs.Arg(0)), os.DirFS(fs.Arg(1))
	changes, err := schemas.Diff(oldFS, newFS)
	if err != nil {
		return err
	}
	for _, c := range changes {
		_, _ = fmt.Fprintln(stdout, c)
	}
	failed := schemas.Breaking(changes)
	if *oldGoldens != "" {
		set, err := schemas.Load(newFS)
		if err != nil {
			return err
		}
		errs := schemas.CheckGoldens(set, os.DirFS(*oldGoldens), os.DirFS(*newGoldens))
		for _, e := range errs {
			_, _ = fmt.Fprintln(stdout, "GOLDEN", e)
		}
		failed = failed || len(errs) > 0
	}
	if failed {
		return errBreaking
	}
	_, _ = fmt.Fprintf(stdout, "%d changes, none breaking\n", len(changes))
	return nil
}
