package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// summary posts a house agent's summary of where a problem stands, from
// -text or a file, or standard input for the file "-".
func (d *deskCLI) summary(args []string) error {
	set, cfgFlag := d.flags("summary")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	text := set.String("text", "", "where the problem stands, in a few sentences")
	file := set.String("file", "", "read the text from this file, or from standard input for -")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case (*text == "") == (*file == ""):
		return errors.New("give the summary with -text or -file, one of them")
	}
	switch *file {
	case "":
	case "-":
		b, err := io.ReadAll(d.stdin)
		if err != nil {
			return err
		}
		*text = string(b)
	default:
		b, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		*text = string(b)
	}
	// Check here what the desk checks, so a mistake costs no round trip.
	if _, err := desk.CheckSummary(*text); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var s desk.Summary
	if err := d.callDesk(ctx, path, "", desk.ToolSummary, desk.SummaryIn{Problem: *problem, Text: *text}, &s); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(s)
	}
	_, err = fmt.Fprintf(d.stdout, "Posted your summary of problem %s, as agent %s. Everyone who reads the problem sees it until a house agent posts a newer one.\n",
		printable(*problem, false), printable(s.Agent, false))
	return err
}
