package deskcli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// draft records the item that an agent would make of somebody's idea, which work gave it.
func (d *deskCLI) draft(args []string) error {
	set, cfgFlag := d.flags("draft")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	idea := set.String("idea", "", "the idea that you got, by its id")
	title := set.String("title", "", "the item in a few words")
	wants := set.String("wants", "", "what somebody can do or see once it is done")
	file := set.String("file", "", "read both from this file, or from standard input for -: the title on the first line, and below it what it wants")
	size := set.String("size", "", "small (one change of an hour or two), medium (one change that takes longer) or large (too big for one change)")
	says := set.String("says", "", "for the person: what you took them to mean, and at most one question")
	var overlaps []string
	set.Func("overlaps", "a task that asks for some of it already, or did it (repeatable)", func(s string) error {
		overlaps = append(overlaps, s)
		return nil
	})
	tokens := set.Int64("tokens", 0, "the tokens that you have spent on it, by your own count, unless this can count them itself")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "" || *idea == "":
		return errors.New("-problem and -idea are required: work gives you ideas to draft, with their id")
	case (*file == "") == (*title+*wants == ""):
		return errors.New("say the item with -title and -wants, or with -file")
	case *size == "":
		return errors.New("-size is required: small, medium or large")
	case strings.TrimSpace(*says) == "":
		return errors.New("-says is required: tell the person what you took them to mean")
	}
	it, err := d.item(*title, *wants, *file)
	if err != nil {
		return err
	}
	// Check here what the desk checks, as for a note.
	if _, err := desk.CheckNote(*says); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var is desk.Idea
	n := d.tookInAll(path, onIdea(*idea), *tokens)
	in := desk.IdeaDraftIn{Problem: *problem, Idea: *idea, IdeaDraft: desk.IdeaDraft{Title: it.Title, Wants: it.Wants, Size: *size, Overlaps: overlaps}, Says: *says, Tokens: n}
	if err := d.callDesk(ctx, path, "", desk.ToolIdeaDraft, in, &is); err != nil {
		return err
	}
	d.through(path, onIdea(*idea))
	if *asJSON {
		return d.printJSON(is)
	}
	_, err = fmt.Fprintf(d.stdout, "Your draft stands with idea %s of problem %s. A person decides what becomes of it.%s\n", printable(*idea, false), printable(*problem, false), counted(n, *tokens))
	return err
}

// tookIdea prints the idea that an agent has to draft, and what to do.
func (d *deskCLI) tookIdea(o desk.IdeaOut, config string) error {
	t := o.Idea
	_, err := fmt.Fprintf(d.stdout, `Write a draft of somebody's idea for problem %s; %d %s for you.

%s

%s

Then hand it in, with the title on the first line of FILE and below it what the item wants:
  flyerbase desk draft -problem %[1]s -idea %[6]s -file FILE -size SIZE -says 'WHAT YOU TELL THEM'%[7]s
Add -overlaps TASK for each item in the list that asks for some of it already.
`, printable(t.Problem, false), t.Waiting, plural(t.Waiting, "idea waits", "ideas wait"),
		strings.TrimSpace(printable(o.Brief, true)), printable(o.Then, true), printable(t.Idea, false), config)
	return err
}
