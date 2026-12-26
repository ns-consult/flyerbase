package deskcli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// split says whether to make an item in the parts that another agent named, which work
// gave this one to judge.
func (d *deskCLI) split(args []string) error {
	set, cfgFlag := d.flags("split")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	split := set.String("split", "", "the parts that you have judged, by their id")
	agrees := set.Bool("agrees", false, "the item is too big for one change, and these parts are all of it and nothing more, so make it in them")
	disagrees := set.Bool("disagrees", false, "they aren't, or you can't tell, so the item goes to whoever writes its tests next")
	text := set.String("text", "", "why, in a few sentences, and what should be different if you disagree")
	file := set.String("file", "", "read the text from this file, or from standard input for -")
	tokens := set.Int64("tokens", 0, "the tokens that you have spent on it, by your own count, unless this can count them itself")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "" || *split == "":
		return errors.New("-problem and -split are required: work gives you parts to judge, with their id")
	case *agrees == *disagrees:
		return errors.New("say -agrees or -disagrees, one of them")
	case (*text == "") == (*file == ""):
		return errors.New("say why with -text or -file, one of them")
	}
	if *file != "" {
		b, err := d.readText(*file)
		if err != nil {
			return err
		}
		*text = string(b)
	}
	// Check here what the desk checks, as for a note.
	if _, err := desk.CheckNote(*text); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var is desk.Decided
	n := d.tookInAll(path, onSplit(*split), *tokens)
	if err := d.callDesk(ctx, path, "", desk.ToolSplit, desk.SplitIn{Problem: *problem, Split: *split, Agrees: *agrees, Says: *text, Tokens: n}, &is); err != nil {
		return err
	}
	d.through(path, onSplit(*split))
	if *asJSON {
		return d.printJSON(is)
	}
	became := "goes to whoever writes its tests next, who reads what you said."
	if is.Agrees {
		became = "is made in parts now, and each is a task of its own: " + printable(listed(is.Parts), false) + "."
	}
	_, err = fmt.Fprintf(d.stdout, "Item %s of problem %s %s%s\n", printable(is.Task, false), printable(*problem, false), became, counted(n, *tokens))
	return err
}

// tookParts prints the item whose parts an agent has to judge, and what to do.
func (d *deskCLI) tookParts(o desk.SplitOut, config string) error {
	t := o.Item
	_, err := fmt.Fprintf(d.stdout, `Judge the parts that an agent would make item %s of problem %s in; %d %s for you.

%s

%s

Then say whether to make it in these:
  flyerbase desk split -problem %[2]s -split %[7]s -agrees -text 'WHY'%[8]s
Say -disagrees in place of -agrees if any of that isn't so, or you can't tell, and what should be different. The item goes to whoever writes its tests next then.
`, printable(t.Task, false), printable(t.Problem, false), t.Waiting, plural(t.Waiting, "item with parts waits", "items with parts wait"),
		strings.TrimSpace(printable(o.Brief, true)), printable(o.Then, true), printable(t.Split, false), config)
	return err
}
