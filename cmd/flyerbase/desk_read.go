package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// read takes a change that passed its check and that nobody has read yet, made
// by a model of another family than the agent's, and prints what it was to do
// and how to read it. With -dir it writes the files that come along. With
// -handin it says instead what the agent found in one.
func (d *deskCLI) read(args []string) error {
	set, cfgFlag := d.flags("read")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	dir := set.String("dir", "", "write the spec file, its locked tests and the wrong fixes that pass them to this new directory")
	handin := set.String("handin", "", "the hand-in that you have read, to say what you found")
	text := set.String("text", "", "what you looked at, what you tried and what came of it, in a few sentences")
	file := set.String("file", "", "read the text from this file, or from standard input for -")
	objects := set.Bool("objects", false, "the change doesn't do what its task asks for, or breaks something")
	tokens := set.Int64("tokens", 0, "the tokens that you have spent on reading it")
	in := desk.ReadNextIn{}
	set.Func("skip", "a hand-in to pass over, such as one you couldn't read (repeatable)", func(s string) error {
		in.Skip = append(in.Skip, s)
		return nil
	})
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *handin == "" && (*text+*file != "" || *objects || *tokens != 0):
		return errors.New("name the hand-in that you have read with -handin")
	case *handin != "" && (*dir != "" || len(in.Skip) > 0):
		return errors.New("-handin says what you found in a change that you have read: -dir and -skip are for taking one")
	case *handin != "" && (*text == "") == (*file == ""):
		return errors.New("say what you found with -text or -file, one of them")
	}
	if *file != "" {
		b, err := d.readText(*file)
		if err != nil {
			return err
		}
		*text = string(b)
	}
	if *handin != "" {
		// Check here what the desk checks, as for a note.
		if _, err := desk.CheckNote(*text); err != nil {
			return err
		}
	}
	if *dir != "" {
		if err := emptyDir(*dir); err != nil {
			return err
		}
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	if *handin != "" {
		var r desk.Reading
		found := desk.ReadIn{Problem: *problem, Handin: *handin, Says: *text, Objects: *objects, Tokens: *tokens}
		if err := d.callDesk(ctx, path, "", desk.ToolRead, found, &r); err != nil {
			return err
		}
		if *asJSON {
			return d.printJSON(r)
		}
		return d.printReading(r, *problem)
	}
	in.Problem, in.Files = *problem, *dir != ""
	var o desk.ReadOut
	if err := d.callDesk(ctx, path, "", desk.ToolReadNext, in, &o); err != nil {
		return err
	}
	if err := d.tookRead(o, *dir, configArg(path, def), !*asJSON); err != nil || !*asJSON {
		return err
	}
	return d.printJSON(o)
}

// tookRead writes what a change that the agent is to read came with into dir, if
// there is one: its task's spec file and locked tests, and the wrong fixes that
// are known to pass those. If says, it prints what to do.
func (d *deskCLI) tookRead(o desk.ReadOut, dir, config string, says bool) error {
	if err := d.writeSpec(dir, o.Files); err != nil {
		return err
	}
	wrote := ""
	if dir != "" {
		wrote = fmt.Sprintf("\nWrote the spec file and its locked tests to %s", dir)
		if n := len(o.Fakes); n > 0 {
			fakes, err := d.saveFakes(filepath.Join(dir, "fakes"), o.Fakes)
			if err != nil {
				return err
			}
			wrote += fmt.Sprintf(", and the %s to %s", plural(n, "wrong fix that passes them", "wrong fixes that pass them"), filepath.Dir(fakes[0]))
		}
		wrote += ".\n"
	}
	if !says {
		return nil
	}
	c := o.Change
	_, err := fmt.Fprintf(d.stdout, `Read the change for task %s of problem %s; %d %s for you to read.

%s

%s
%s
This gets the change, in a clone of the repository, and shows it:
  git fetch origin %[8]s %[9]s
  git diff %[8]s...%[9]s

Then say what you found:
  flyerbase desk read -problem %[2]s -handin %[10]s -text 'WHAT YOU FOUND' -tokens TOKENS%[11]s
Add -objects if it doesn't do what the task asks for, or breaks something.
`, printable(c.Task, false), printable(c.Problem, false), c.Waiting, plural(c.Waiting, "change waits", "changes wait"),
		printable(o.Brief, true), printable(o.Then, true), wrote, printable(c.Base, false), printable(c.Head, false), printable(c.Handin, false), config)
	return err
}

// printReading says what became of what the agent found in a change.
func (d *deskCLI) printReading(r desk.Reading, problem string) error {
	what := "that you have no objection"
	if r.Objects {
		what = "your objection"
	}
	_, err := fmt.Fprintf(d.stdout, "Beside the change for task %s of problem %s stands %s now, for the person who decides about it.\n",
		printable(r.Task, false), printable(problem, false), what)
	return err
}
